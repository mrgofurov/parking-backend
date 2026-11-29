package repository

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/smart-parking/parking-backend/internal/config"
	"github.com/smart-parking/parking-backend/internal/domain"
	"github.com/smart-parking/parking-backend/internal/pkg/password"
	"gorm.io/gorm"
)

func testCfg(t *testing.T, user, pass string) *config.Config {
	return &config.Config{
		DBDriver:           "sqlite",
		DBSource:           filepath.Join(t.TempDir(), "test.db"),
		DefaultBranch:      "Test",
		SuperAdminUsername: user,
		SuperAdminPassword: pass,
		SuperAdminFullName: "Super",
	}
}

func getUser(t *testing.T, db *gorm.DB, username string) domain.User {
	t.Helper()
	var u domain.User
	if err := db.Where("username = ?", username).First(&u).Error; err != nil {
		t.Fatalf("user %q: %v", username, err)
	}
	return u
}

func TestSeedCreatesOnlySuperAdmin(t *testing.T) {
	cfg := testCfg(t, "root", "s3cret-pass")
	db, err := InitDatabase(cfg)
	if err != nil {
		t.Fatal(err)
	}
	var users []domain.User
	db.Find(&users)
	if len(users) != 1 {
		t.Fatalf("want only the superadmin, got %d users", len(users))
	}
	u := users[0]
	if u.Username != "root" || u.Role != domain.RoleSuperAdmin || !u.Active {
		t.Fatalf("unexpected superadmin: %+v", u)
	}
	if !password.CheckPassword("s3cret-pass", u.Password) {
		t.Fatal("superadmin password does not match .env")
	}
}

func TestSeedWithoutEnvCreatesNoUsers(t *testing.T) {
	db, err := InitDatabase(testCfg(t, "", ""))
	if err != nil {
		t.Fatal(err)
	}
	var n int64
	db.Model(&domain.User{}).Count(&n)
	if n != 0 {
		t.Fatalf("want no users without SUPERADMIN_* env, got %d", n)
	}
}

func TestSeedSyncsExistingDatabase(t *testing.T) {
	cfg := testCfg(t, "root", "first-pass")
	db, err := InitDatabase(cfg)
	if err != nil {
		t.Fatal(err)
	}
	add := func(username, pass string, role domain.UserRole) {
		h, _ := password.HashPassword(pass)
		db.Create(&domain.User{ID: uuid.New(), Username: username, Password: h, Role: role,
			Active: true, CreatedAt: time.Now(), UpdatedAt: time.Now()})
	}
	add("admin", "admin123", domain.RoleAdmin)           // legacy default, untouched password
	add("operator", "changed-pass", domain.RoleOperator) // legacy default, password changed
	add("old-root", "x-pass-123", domain.RoleSuperAdmin) // previous superadmin
	db.Model(&domain.User{}).Where("username = ?", "root").Update("active", false)

	// Restart with a new .env password.
	cfg.SuperAdminPassword = "second-pass"
	if _, err := InitDatabase(cfg); err != nil {
		t.Fatal(err)
	}

	root := getUser(t, db, "root")
	if !root.Active || root.Role != domain.RoleSuperAdmin || !password.CheckPassword("second-pass", root.Password) {
		t.Fatalf("superadmin not synced with .env: %+v", root)
	}
	if getUser(t, db, "admin").Active {
		t.Fatal("admin/admin123 should have been disabled")
	}
	if !getUser(t, db, "operator").Active {
		t.Fatal("operator with a changed password must stay active")
	}
	if r := getUser(t, db, "old-root").Role; r != domain.RoleAdmin {
		t.Fatalf("old superadmin should be demoted to ADMIN, got %s", r)
	}
}
