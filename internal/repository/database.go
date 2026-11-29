package repository

import (
	"errors"
	"log"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/google/uuid"
	"github.com/smart-parking/parking-backend/internal/config"
	"github.com/smart-parking/parking-backend/internal/domain"
	"github.com/smart-parking/parking-backend/internal/pkg/password"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func InitDatabase(cfg *config.Config) (*gorm.DB, error) {
	var dialector gorm.Dialector

	if cfg.DBDriver == "postgres" {
		dialector = postgres.Open(cfg.DBSource)
	} else {
		dialector = sqlite.Open(cfg.DBSource)
	}

	db, err := gorm.Open(dialector, &gorm.Config{
		Logger: logger.Default.LogMode(logger.Warn),
	})
	if err != nil {
		return nil, err
	}

	// Auto Migrate models
	err = db.AutoMigrate(
		&domain.User{},
		&domain.Branch{},
		&domain.Camera{},
		&domain.Barrier{},
		&domain.Agent{},
		&domain.Client{},
		&domain.Tariff{},
		&domain.ParkingSession{},
		&domain.Payment{},
		&domain.PaymentRequest{},
		&domain.ClickTransaction{},
		&domain.AuditLog{},
	)
	if err != nil {
		return nil, err
	}

	// Seed default data
	seedDefaultData(db, cfg)
	backfillDeviceDefaults(db)

	return db, nil
}

// backfillDeviceDefaults upgrades rows created before cameras had a code /
// source and barriers had a control type.
func backfillDeviceDefaults(db *gorm.DB) {
	// Cameras: give the first entry / exit camera the codes the capture service uses.
	for _, d := range []struct {
		dir  domain.DirectionType
		code string
	}{{domain.DirectionEntry, "cam-entry"}, {domain.DirectionExit, "cam-exit"}} {
		var taken int64
		db.Model(&domain.Camera{}).Where("code = ?", d.code).Count(&taken)
		if taken > 0 {
			continue
		}
		var cam domain.Camera
		if err := db.Where("direction = ? AND (code IS NULL OR code = '')", d.dir).Order("created_at asc").First(&cam).Error; err == nil {
			db.Model(&domain.Camera{}).Where("id = ?", cam.ID).Update("code", d.code)
			log.Printf("[Database] Camera %q code=%s\n", cam.Name, d.code)
		}
	}
	db.Model(&domain.Camera{}).Where("source IS NULL OR source = ''").Update("source", domain.CameraSourceHikvision)

	// Barriers: the demo seed pointed at non-existent relays — switch those to
	// software mode so the simulator works until real hardware is configured.
	db.Model(&domain.Barrier{}).
		Where("relay_url IN ?", []string{"http://192.168.1.201/relay/open", "http://192.168.1.202/relay/open"}).
		Updates(map[string]interface{}{"control_type": domain.BarrierControlNone, "relay_url": ""})
	db.Model(&domain.Barrier{}).Where("control_type IS NULL OR control_type = ''").Update("control_type", domain.BarrierControlHTTPRelay)
	db.Model(&domain.Barrier{}).Where("output_id IS NULL OR output_id = 0").Update("output_id", 1)
}

func seedDefaultData(db *gorm.DB, cfg *config.Config) {
	// 1. Branch
	var branchCount int64
	db.Model(&domain.Branch{}).Count(&branchCount)
	var branch domain.Branch
	if branchCount == 0 {
		branch = domain.Branch{
			ID:             uuid.New(),
			Name:           cfg.DefaultBranch,
			Address:        "Toshkent shahri, Amir Temur shox ko'chasi 15-uy",
			TotalSpaces:    120,
			OccupiedSpaces: 0,
			CreatedAt:      time.Now(),
			UpdatedAt:      time.Now(),
		}
		db.Create(&branch)
		log.Println("[Database] Seeded default branch:", branch.Name)
	} else {
		db.First(&branch)
	}

	// 2. Default Tariff
	var tariffCount int64
	db.Model(&domain.Tariff{}).Count(&tariffCount)
	if tariffCount == 0 {
		tariff := domain.Tariff{
			ID:            uuid.New(),
			Name:          "Standart Tarif (15 daq bepul)",
			BranchID:      &branch.ID,
			FreeMinutes:   15,
			HourlyPrice:   5000,  // 5000 UZS/hour
			DailyMaxPrice: 60000, // 60000 UZS max per day
			IsDefault:     true,
			CreatedAt:     time.Now(),
			UpdatedAt:     time.Now(),
		}
		db.Create(&tariff)
		log.Println("[Database] Seeded default tariff:", tariff.Name)
	}

	// 3. Users: no hardcoded logins. The SUPERADMIN comes from .env; everyone
	// else is created from the admin panel.
	disableLegacyDefaultUsers(db, cfg)
	ensureSuperAdmin(db, cfg, &branch)

	// 4. Default Cameras (Entry & Exit)
	var cameraCount int64
	db.Model(&domain.Camera{}).Count(&cameraCount)
	if cameraCount == 0 {
		camEntry := domain.Camera{
			ID:            uuid.New(),
			Name:          "Kirish ANPR Kamera (Yo'lak 1)",
			BranchID:      branch.ID,
			Direction:     domain.DirectionEntry,
			Code:          "cam-entry",
			Source:        domain.CameraSourceHikvision,
			IPAddress:     "192.168.1.101",
			Status:        domain.CameraStatusOnline,
			LastHeartbeat: time.Now(),
			CreatedAt:     time.Now(),
			UpdatedAt:     time.Now(),
		}
		camExit := domain.Camera{
			ID:            uuid.New(),
			Name:          "Chiqish ANPR Kamera (Yo'lak 2)",
			BranchID:      branch.ID,
			Direction:     domain.DirectionExit,
			Code:          "cam-exit",
			Source:        domain.CameraSourceHikvision,
			IPAddress:     "192.168.1.102",
			Status:        domain.CameraStatusOnline,
			LastHeartbeat: time.Now(),
			CreatedAt:     time.Now(),
			UpdatedAt:     time.Now(),
		}
		db.Create(&camEntry)
		db.Create(&camExit)
		log.Println("[Database] Seeded default cameras")
	}

	// 5. Default Barriers (Entry & Exit)
	var barrierCount int64
	db.Model(&domain.Barrier{}).Count(&barrierCount)
	if barrierCount == 0 {
		bEntry := domain.Barrier{
			ID:           uuid.New(),
			Name:         "Kirish Shlagbaumi (Yo'lak 1)",
			BranchID:     branch.ID,
			Direction:    domain.DirectionEntry,
			Status:       domain.BarrierClosed,
			ControlType:  domain.BarrierControlNone,
			RelayURL:     "",
			AutoCloseSec: 10,
			CreatedAt:    time.Now(),
			UpdatedAt:    time.Now(),
		}
		bExit := domain.Barrier{
			ID:           uuid.New(),
			Name:         "Chiqish Shlagbaumi (Yo'lak 2)",
			BranchID:     branch.ID,
			Direction:    domain.DirectionExit,
			Status:       domain.BarrierClosed,
			ControlType:  domain.BarrierControlNone,
			RelayURL:     "",
			AutoCloseSec: 10,
			CreatedAt:    time.Now(),
			UpdatedAt:    time.Now(),
		}
		db.Create(&bEntry)
		db.Create(&bExit)
		log.Println("[Database] Seeded default barriers")
	}

	// 6. Demo VIP Clients with discounts
	var clientCount int64
	db.Model(&domain.Client{}).Count(&clientCount)
	if clientCount == 0 {
		clients := []domain.Client{
			{
				ID:           uuid.New(),
				FullName:     "Aziz Rahimov (Direktor)",
				Phone:        "+998901234567",
				PlateNumber:  "01A777AA",
				DiscountType: domain.DiscountFree100, // 100% free VIP
				Notes:        "Rahbariyat avtomobili, doimiy bepul",
				Active:       true,
				CreatedAt:    time.Now(),
				UpdatedAt:    time.Now(),
			},
			{
				ID:           uuid.New(),
				FullName:     "Jamshid Karimov (Mijoz)",
				Phone:        "+998939876543",
				PlateNumber:  "01B123BB",
				DiscountType: domain.DiscountFree1H, // 1 hour free discount
				Notes:        "1 soat bepul chegirma biriktirilgan",
				Active:       true,
				CreatedAt:    time.Now(),
				UpdatedAt:    time.Now(),
			},
			{
				ID:           uuid.New(),
				FullName:     "Sardor Aliyev (Xodim)",
				Phone:        "+998971112233",
				PlateNumber:  "01C999CC",
				DiscountType: domain.DiscountFree3H, // 3 hours free discount
				Notes:        "3 soat bepul chegirma biriktirilgan",
				Active:       true,
				CreatedAt:    time.Now(),
				UpdatedAt:    time.Now(),
			},
		}
		for _, c := range clients {
			db.Create(&c)
		}
		log.Println("[Database] Seeded demo VIP clients with discounts")
	}
}

// legacyDefaultUsers are the logins older builds seeded into every empty
// database. Their passwords are public (README, login page), so any of them
// still using the original password is switched off on start.
var legacyDefaultUsers = []struct{ username, password string }{
	{"admin", "admin123"},
	{"operator", "operator123"},
}

func disableLegacyDefaultUsers(db *gorm.DB, cfg *config.Config) {
	for _, d := range legacyDefaultUsers {
		if d.username == cfg.SuperAdminUsername {
			continue // ensureSuperAdmin takes this account over
		}
		var u domain.User
		if err := db.Where("username = ? AND active = ?", d.username, true).First(&u).Error; err != nil {
			continue
		}
		if !password.CheckPassword(d.password, u.Password) {
			continue // password was changed: a real account now
		}
		if err := db.Model(&u).Updates(map[string]interface{}{"active": false, "updated_at": time.Now()}).Error; err != nil {
			log.Printf("[Database] Could not disable default user %q: %v", d.username, err)
			continue
		}
		log.Printf("[Database] Disabled default user %q (still had its public default password)", d.username)
	}
}

// ensureSuperAdmin creates the SUPERADMIN account from .env, or brings an
// existing one back in line with .env (role, active, password). Any other
// SUPERADMIN (left over after SUPERADMIN_USERNAME was renamed) becomes ADMIN.
func ensureSuperAdmin(db *gorm.DB, cfg *config.Config, branch *domain.Branch) {
	username, pass := cfg.SuperAdminUsername, cfg.SuperAdminPassword
	if username == "" || pass == "" {
		var admins int64
		db.Model(&domain.User{}).
			Where("role IN ? AND active = ?", []domain.UserRole{domain.RoleSuperAdmin, domain.RoleAdmin}, true).
			Count(&admins)
		if admins == 0 {
			log.Println("[Database] WARNING: SUPERADMIN_USERNAME / SUPERADMIN_PASSWORD are not set in .env " +
				"and there is no active admin: nobody can log in to the admin panel")
		}
		return
	}
	if len(pass) < 8 {
		log.Println("[Database] WARNING: SUPERADMIN_PASSWORD is shorter than 8 characters")
	}

	var u domain.User
	err := db.Where("username = ?", username).First(&u).Error
	switch {
	case errors.Is(err, gorm.ErrRecordNotFound):
		hashed, herr := password.HashPassword(pass)
		if herr != nil {
			log.Printf("[Database] Could not hash SUPERADMIN_PASSWORD: %v", herr)
			return
		}
		u = domain.User{
			ID:        uuid.New(),
			Username:  username,
			Password:  hashed,
			FullName:  cfg.SuperAdminFullName,
			Role:      domain.RoleSuperAdmin,
			Active:    true,
			CreatedAt: time.Now(),
			UpdatedAt: time.Now(),
		}
		if branch != nil && branch.ID != uuid.Nil {
			u.BranchID = &branch.ID
		}
		if err := db.Create(&u).Error; err != nil {
			log.Printf("[Database] Could not create superadmin %q: %v", username, err)
			return
		}
		log.Printf("[Database] Created superadmin %q from .env", username)
	case err != nil:
		log.Printf("[Database] Could not load superadmin %q: %v", username, err)
		return
	default:
		changed := false
		if u.Role != domain.RoleSuperAdmin {
			u.Role, changed = domain.RoleSuperAdmin, true
		}
		if !u.Active {
			u.Active, changed = true, true
		}
		if !password.CheckPassword(pass, u.Password) {
			hashed, herr := password.HashPassword(pass)
			if herr != nil {
				log.Printf("[Database] Could not hash SUPERADMIN_PASSWORD: %v", herr)
				return
			}
			u.Password, changed = hashed, true
		}
		if u.FullName == "" {
			u.FullName, changed = cfg.SuperAdminFullName, true
		}
		if changed {
			u.UpdatedAt = time.Now()
			if err := db.Save(&u).Error; err != nil {
				log.Printf("[Database] Could not update superadmin %q: %v", username, err)
				return
			}
			log.Printf("[Database] Superadmin %q synced with .env", username)
		}
	}

	res := db.Model(&domain.User{}).
		Where("role = ? AND username <> ?", domain.RoleSuperAdmin, username).
		Updates(map[string]interface{}{"role": domain.RoleAdmin, "updated_at": time.Now()})
	if res.RowsAffected > 0 {
		log.Printf("[Database] %d former superadmin(s) demoted to ADMIN", res.RowsAffected)
	}
}
