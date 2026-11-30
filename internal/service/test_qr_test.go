package service

import (
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/google/uuid"
	"github.com/smart-parking/parking-backend/internal/config"
	"github.com/smart-parking/parking-backend/internal/domain"
	"github.com/smart-parking/parking-backend/internal/repository"
	"gorm.io/gorm"
)

func newTestQREnv(t *testing.T) (*repository.RepositoryContainer, QRPaymentService, *DisplayService, *domain.Camera) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open("file:"+uuid.NewString()+"?mode=memory&cache=shared"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&domain.Branch{}, &domain.Camera{}, &domain.Barrier{}, &domain.Client{}, &domain.Tariff{},
		&domain.ParkingSession{}, &domain.Payment{}, &domain.PaymentRequest{}); err != nil {
		t.Fatal(err)
	}
	repos := repository.NewRepositoryContainer(db)
	if err := db.Create(&domain.Tariff{ID: uuid.New(), Name: "Asosiy", IsDefault: true}).Error; err != nil {
		t.Fatal(err)
	}
	cam := &domain.Camera{ID: uuid.New(), Code: "cam-exit", Name: "Chiqish", BranchID: uuid.New(), Direction: domain.DirectionExit}
	if err := db.Create(cam).Error; err != nil {
		t.Fatal(err)
	}
	hub := NewWebSocketHub()
	display := NewDisplayService(hub, nil)
	pay := NewPaymentService(repos, NewBarrierService(repos.Barrier, hub, nil), display, hub)
	cfg := &config.Config{MunisMode: QRModeMock, PaymentQRTTLMinutes: 15, PaymentPollSeconds: 3}
	return repos, NewQRPaymentService(cfg, repos, pay, display), display, cam
}

func TestIssueTestQR(t *testing.T) {
	repos, qr, display, cam := newTestQREnv(t)

	pr, err := qr.IssueTest(cam, 1000, "superadmin")
	if err != nil {
		t.Fatal(err)
	}
	if pr.Amount != 1000 || pr.QRPayload == "" {
		t.Fatalf("unexpected request: %+v", pr)
	}
	st := display.Get(cam)
	if st.State != DisplayPaymentRequired || st.PlateNumber != TestPlate || st.Amount != 1000 || st.QRPayload != pr.QRPayload {
		t.Fatalf("monitor not showing the test QR: %+v", st)
	}

	// Same lane and sum while valid: the same QR again, not a new one.
	again, err := qr.IssueTest(cam, 1000, "superadmin")
	if err != nil || again.ID != pr.ID {
		t.Fatalf("expected the same request again, got %v / %v", again, err)
	}

	// Another sum: the old one is cancelled together with its session.
	other, err := qr.IssueTest(cam, 2000, "superadmin")
	if err != nil || other.ID == pr.ID {
		t.Fatalf("expected a new request, got %v / %v", other, err)
	}
	if old, _ := repos.PaymentRequest.GetByID(pr.ID); old.Status != domain.PaymentRequestCancelled {
		t.Fatalf("old request status %s", old.Status)
	}
	if s, _ := repos.ParkingSession.GetByID(pr.SessionID); s.Status != domain.SessionCancelled {
		t.Fatalf("old session status %s", s.Status)
	}

	// Paying it closes the session and records a QR payment.
	if _, err := qr.MockPay(other.ID); err != nil {
		t.Fatal(err)
	}
	s, _ := repos.ParkingSession.GetByID(other.SessionID)
	if s.Status != domain.SessionCompleted || s.FinalFee != 2000 {
		t.Fatalf("session after payment: %s %.0f", s.Status, s.FinalFee)
	}
	time.Sleep(10 * time.Millisecond)
	if st := display.Get(cam); st.State != DisplayPaid && st.State != DisplayError {
		t.Fatalf("monitor after payment: %s", st.State)
	}
}

func TestIssueTestQRRejectsEntryCamera(t *testing.T) {
	_, qr, _, cam := newTestQREnv(t)
	cam.Direction = domain.DirectionEntry
	if _, err := qr.IssueTest(cam, 1000, "x"); err == nil {
		t.Fatal("entry camera accepted")
	}
}
