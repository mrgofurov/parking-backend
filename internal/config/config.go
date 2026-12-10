package config

import (
	"os"
	"strconv"
	"strings"

	"github.com/joho/godotenv"
)

type Config struct {
	Port          string
	DBDriver      string // "postgres" or "sqlite"
	DBSource      string
	JWTSecret     string
	UploadDir     string
	FrontendURL   string
	DefaultBranch string

	// The single SUPERADMIN account, created / kept in sync on every start.
	// .env is its source of truth: changing the password here and restarting
	// changes the login password.
	SuperAdminUsername string
	SuperAdminPassword string
	SuperAdminFullName string

	// ANPR webhook protection (optional). When set, cameras / capture service
	// must send it as ?token=… or X-ANPR-Token header.
	ANPRWebhookToken string

	// Windows device-agent executable the admin panel's "Windows o'rnatuvchi"
	// download is built from (the Docker image builds it here).
	AgentWindowsExe string

	// Exit flow
	ExitGraceMinutes int // a session paid this recently opens the exit barrier without new charge
	// ReopenGuardSeconds: entry — a car already inside read again opens the
	// barrier only if it entered longer ago than this. Exit — it no longer
	// stops anything (2026-12-09: a car whose open did nothing was refused for
	// 90 s): a car let out and read again with the lane free has not left and
	// is let out again, unless the arm is still up (the barrier's open cycle).
	// At the exit it only tells a car driving out (let out this recently) from
	// one arriving while another car's QR is up, and widens the misread-match
	// window (plate_match.go).
	ReopenGuardSeconds int
	// StaleEventSeconds: a capture-service plate read older than this (by its
	// own detection time) is logged and ignored — it neither opens a barrier
	// nor opens/closes a session. On 2026-12-07 reads held up for 14 min by a
	// stuck backend all arrived at once and opened both barriers with nobody
	// there. 0 turns the check off.
	StaleEventSeconds int
	// DisplayPaymentSeconds: the exit monitor leaves the payment screen (QR)
	// for the home screen after this long without payment, but a real car's QR
	// stays at least 15 min (service.unpaidHoldMax). Normally it goes back
	// sooner: capture-service reports when the car has left the camera.
	DisplayPaymentSeconds int
	// DeviceCheckSeconds: how often cameras and barriers are checked for
	// online / offline.
	DeviceCheckSeconds  int
	PaymentQRTTLMinutes int // how long a generated QR stays payable
	// StaleSessionHours: a session still ACTIVE this long after entry is one
	// whose exit was never recorded (misread, let out by hand, a bogus entry
	// read). Business rule 2026-12-10: 6 hours — a sweep cancels it, its car
	// is let out free at the exit, and read at an entry it starts a new
	// session. 0 turns it all off.
	StaleSessionHours int
	// CaptureRetentionDays: camera captures (admin debugging page) are kept
	// this many days with the files they own; 0 keeps them for good.
	CaptureRetentionDays int
	// CaptureDailyLimit: unread-car captures stored per camera per day (a
	// camera that sees parked cars all day must not fill the disk); 0 = no cap.
	CaptureDailyLimit int
	// ExitOpenUnknown: an exit read of a real Uzbek plate with no session is
	// let out free (a closed record is written) instead of the "entry not
	// recorded" screen. Business rule since 2026-12-08: cars must not wait.
	ExitOpenUnknown    bool
	PaymentPollSeconds int // how often pending Munis payments are checked

	// Munis (UzQR). Mode: "live" | "mock" | "off". Empty = live when configured, else off.
	MunisMode        string
	MunisApiURL      string
	MunisApiUsername string
	MunisApiPassword string
	MunisQRApiURL    string
	MunisQRAuthToken string
	MunisOriginalQR  string
	// MunisProxySecret: shared secret for magnitgo-crm's UzQR relay (Munis
	// accepts only that server's IP). Set it when MUNIS_*_URL point at
	// https://api-erp.magnitgo.uz/v1/parking-uzqr; must equal that server's
	// PARKING_UZQR_PROXY_SECRET.
	MunisProxySecret string

	// Click (SHOP API + payment link). Mode: "live" | "mock" | "off".
	// Empty = live when configured, else off.
	ClickMode           string
	ClickServiceID      string
	ClickMerchantID     string
	ClickMerchantUserID string
	ClickSecretKey      string

	// PublicPayURL is the phone payment page the static exit-lane QR sticker
	// opens (e.g. https://parking.example.uz/pay). Click returns the driver to
	// <PublicPayURL>/<camera code> after paying.
	PublicPayURL string

	// DemoPayBaseURL (MUNIS_MODE=mock only, for training): the mock QR on the
	// gate monitor becomes <DemoPayBaseURL>/api/v1/demo-pay/<bill>. Scanning
	// it with a phone on the same network "pays" the bill and the barrier
	// opens. Empty = the old text-only mock QR.
	DemoPayBaseURL string
}

func LoadConfig() *Config {
	_ = godotenv.Load()

	port := getEnv("PORT", "8080")
	dbDriver := getEnv("DB_DRIVER", "sqlite")
	dbSource := getEnv("DB_SOURCE", "parking.db")
	jwtSecret := getEnv("JWT_SECRET", "super-secret-smart-parking-jwt-key-2026")
	uploadDir := getEnv("UPLOAD_DIR", "./uploads")
	frontendURL := getEnv("FRONTEND_URL", "http://localhost:5173")
	defaultBranch := getEnv("DEFAULT_BRANCH", "Markaziy Filial")

	// Ensure upload dir exists
	_ = os.MkdirAll(uploadDir, 0755)

	return &Config{
		Port:          port,
		DBDriver:      dbDriver,
		DBSource:      dbSource,
		JWTSecret:     jwtSecret,
		UploadDir:     uploadDir,
		FrontendURL:   frontendURL,
		DefaultBranch: defaultBranch,

		SuperAdminUsername: strings.TrimSpace(getEnv("SUPERADMIN_USERNAME", "")),
		SuperAdminPassword: getEnv("SUPERADMIN_PASSWORD", ""),
		SuperAdminFullName: getEnv("SUPERADMIN_FULL_NAME", "Super Administrator"),

		ANPRWebhookToken: getEnv("ANPR_WEBHOOK_TOKEN", ""),
		AgentWindowsExe:  getEnv("AGENT_WINDOWS_EXE", "dist/agent/parking-agent.exe"),

		ExitGraceMinutes:      getEnvAsInt("EXIT_GRACE_MINUTES", 15),
		ReopenGuardSeconds:    getEnvAsInt("REOPEN_GUARD_SECONDS", 90),
		StaleEventSeconds:     getEnvAsInt("STALE_EVENT_SECONDS", 60),
		DisplayPaymentSeconds: getEnvAsInt("DISPLAY_PAYMENT_SECONDS", 300),
		DeviceCheckSeconds:    getEnvAsInt("DEVICE_CHECK_SECONDS", 30),
		PaymentQRTTLMinutes:   getEnvAsInt("PAYMENT_QR_TTL_MINUTES", 15),
		PaymentPollSeconds:    getEnvAsInt("PAYMENT_POLL_SECONDS", 3),
		StaleSessionHours:     getEnvAsInt("STALE_SESSION_HOURS", 6),
		CaptureRetentionDays:  getEnvAsInt("CAPTURE_RETENTION_DAYS", 7),
		CaptureDailyLimit:     getEnvAsInt("CAPTURE_DAILY_LIMIT", 500),
		ExitOpenUnknown:       getEnv("EXIT_OPEN_UNKNOWN", "true") != "false",

		MunisMode:        getEnv("MUNIS_MODE", ""),
		MunisApiURL:      getEnv("MUNIS_API_URL", ""),
		MunisApiUsername: getEnv("MUNIS_API_USERNAME", ""),
		MunisApiPassword: getEnv("MUNIS_API_PASSWORD", ""),
		MunisQRApiURL:    getEnv("MUNIS_QR_API_URL", ""),
		MunisQRAuthToken: getEnv("MUNIS_QR_AUTH_TOKEN", ""),
		MunisOriginalQR:  getEnv("MUNIS_ORIGINAL_QR", ""),
		MunisProxySecret: getEnv("MUNIS_PROXY_SECRET", ""),

		ClickMode:           getEnv("CLICK_MODE", ""),
		ClickServiceID:      getEnv("CLICK_SERVICE_ID", ""),
		ClickMerchantID:     getEnv("CLICK_MERCHANT_ID", ""),
		ClickMerchantUserID: getEnv("CLICK_MERCHANT_USER_ID", ""),
		ClickSecretKey:      getEnv("CLICK_SECRET_KEY", ""),

		PublicPayURL:   getEnv("PUBLIC_PAY_URL", ""),
		DemoPayBaseURL: getEnv("DEMO_PAY_BASE_URL", ""),
	}
}

func getEnv(key, defaultVal string) string {
	if val := os.Getenv(key); val != "" {
		return val
	}
	return defaultVal
}

func getEnvAsInt(key string, defaultVal int) int {
	valStr := getEnv(key, "")
	if val, err := strconv.Atoi(valStr); err == nil {
		return val
	}
	return defaultVal
}
