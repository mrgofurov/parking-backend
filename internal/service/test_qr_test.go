package service

import (
	"fmt"
	"net/http"
	"net/http/httptest"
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

// fakeMunis answers like Munis behind the relay: QR generation, login, and a
// payment lookup that reports the bills in paid as paid.
func fakeMunis(t *testing.T, paid map[string]float64) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/qr/generate":
			_, _ = w.Write([]byte(`{"success":true,"qr":"00020101021226LIVEQR"}`))
		case "/service/auth/token":
			_, _ = w.Write([]byte(`{"accessToken":"tok","expiresIn":3600}`))
		case "/1.0.0/api/payments":
			bill := r.URL.Query().Get("bill_number")
			if sum, ok := paid[bill]; ok {
				_, _ = fmt.Fprintf(w, `{"code":0,"msg":"ok","response_body":{"bill_number":%q,"amount_value":%.1f,"payment_id":77}}`, bill, sum*100)
				return
			}
			_, _ = w.Write([]byte(`{"code":2,"msg":"not found","response_body":{}}`))
		default:
			http.NotFound(w, r)
		}
	}))
}

func newLiveEnv(t *testing.T, srvURL string, withLogin bool) (*repository.RepositoryContainer, *qrPaymentService, *DisplayService, *domain.Camera) {
	t.Helper()
	repos, _, display, cam := newTestQREnv(t)
	hub := NewWebSocketHub()
	pay := NewPaymentService(repos, NewBarrierService(repos.Barrier, hub, nil), display, hub)
	cfg := &config.Config{MunisMode: QRModeLive, MunisQRApiURL: srvURL, MunisQRAuthToken: "x", MunisApiURL: srvURL,
		PaymentQRTTLMinutes: 15, PaymentPollSeconds: 3}
	if withLogin {
		cfg.MunisApiUsername, cfg.MunisApiPassword = "u", "p"
	}
	return repos, NewQRPaymentService(cfg, repos, pay, display).(*qrPaymentService), display, cam
}

func TestLiveQRWithoutLoginRecordsWhy(t *testing.T) {
	srv := fakeMunis(t, map[string]float64{})
	defer srv.Close()
	repos, qr, _, cam := newLiveEnv(t, srv.URL, false)
	if qr.CanVerify() {
		t.Fatal("CanVerify without login")
	}
	pr, err := qr.IssueTest(cam, 1000, "su")
	if err != nil {
		t.Fatal(err)
	}
	qr.pollOnce()
	got, _ := repos.PaymentRequest.GetByID(pr.ID)
	if got.LastError != errVerifyNotConfigured {
		t.Fatalf("last_error = %q", got.LastError)
	}
}

func TestLiveQRPaidIsDetectedAndScreenShowsSuccess(t *testing.T) {
	paid := map[string]float64{}
	srv := fakeMunis(t, paid)
	defer srv.Close()
	repos, qr, display, cam := newLiveEnv(t, srv.URL, true)

	pr, err := qr.IssueTest(cam, 1000, "su")
	if err != nil {
		t.Fatal(err)
	}
	qr.pollOnce()
	if got, _ := repos.PaymentRequest.GetByID(pr.ID); got.Status != domain.PaymentRequestPending {
		t.Fatalf("paid before paying: %s", got.Status)
	}

	paid[pr.BillNumber] = 1000
	qr.pollOnce()
	got, _ := repos.PaymentRequest.GetByID(pr.ID)
	if got.Status != domain.PaymentRequestPaid || got.ExternalPaymentID != "MUNIS:77" {
		t.Fatalf("after payment: %s %s (%s)", got.Status, got.ExternalPaymentID, got.LastError)
	}
	// No barrier is configured in this test, so the screen reports that; with
	// one it is PAID. Either way the QR is gone.
	if st := display.Get(cam); st.QRPayload != "" || (st.State != DisplayPaid && st.State != DisplayError) {
		t.Fatalf("monitor still on QR: %+v", st)
	}
}

func TestManualCheckSettlesExpiredPaidQR(t *testing.T) {
	paid := map[string]float64{}
	srv := fakeMunis(t, paid)
	defer srv.Close()
	repos, qr, _, cam := newLiveEnv(t, srv.URL, true)

	pr, err := qr.IssueTest(cam, 1000, "su")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repos.PaymentRequest.MarkStatus(pr.ID, domain.PaymentRequestPending, domain.PaymentRequestExpired); err != nil {
		t.Fatal(err)
	}
	paid[pr.BillNumber] = 1000

	qr.pollOnce() // the background poll leaves expired requests alone
	if got, _ := repos.PaymentRequest.GetByID(pr.ID); got.Status != domain.PaymentRequestExpired {
		t.Fatalf("poll touched an expired request: %s", got.Status)
	}
	got, err := qr.Check(pr.ID)
	if err != nil || got.Status != domain.PaymentRequestPaid {
		t.Fatalf("manual check: %v %v", got, err)
	}
	if s, _ := repos.ParkingSession.GetByID(pr.SessionID); s.Status != domain.SessionCompleted {
		t.Fatalf("session %s", s.Status)
	}
}
