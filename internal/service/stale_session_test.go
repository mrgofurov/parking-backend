package service

import (
	"strings"
	"testing"
	"time"

	"github.com/smart-parking/parking-backend/internal/domain"
)

func TestCancelStaleSessions(t *testing.T) {
	e := newExitEnv(t)
	sessions := NewSessionService(e.repos, e.anpr.tariffSvc, e.barriers, e.anpr.hub, e.display)

	old := e.parked(t, "CAMERA01", 30*time.Hour)
	fresh := e.parked(t, "01A111AA", 23*time.Hour)
	// Over 24 h, but standing at the exit with its QR right now.
	atExit := e.parked(t, "01B222BB", 26*time.Hour)
	if res := e.read(t, "01B222BB"); !res.RequiresPayment {
		t.Fatalf("B: %+v", res)
	}
	e.screen(t, DisplayPaymentRequired, "01B222BB")

	n, err := sessions.CancelStale(24 * time.Hour)
	if err != nil || n != 1 {
		t.Fatalf("cancelled %d (%v), want 1", n, err)
	}
	got, _ := e.repos.ParkingSession.GetByID(old.ID)
	if got.Status != domain.SessionCancelled || !strings.Contains(got.Notes, "Avtomatik bekor qilindi") {
		t.Fatalf("old session: %s %q", got.Status, got.Notes)
	}
	for _, s := range []*domain.ParkingSession{fresh, atExit} {
		if g, _ := e.repos.ParkingSession.GetByID(s.ID); g.Status != domain.SessionActive {
			t.Fatalf("%s: %s, want ACTIVE", s.PlateNumber, g.Status)
		}
	}
	// Off when 0.
	if n, _ := sessions.CancelStale(0); n != 0 {
		t.Fatalf("CancelStale(0) cancelled %d", n)
	}
}

// A session with a PENDING QR, even an expired one, is left alone: the poll
// loop gives the QR a last Munis check first, and money paid at the last
// second must still find an open session.
func TestCancelStaleKeepsSessionWithPendingQR(t *testing.T) {
	e := newExitEnv(t)
	sessions := NewSessionService(e.repos, e.anpr.tariffSvc, e.barriers, e.anpr.hub, nil)
	s := e.parked(t, "01C333CC", 40*time.Hour)
	exit := time.Now().Add(-3 * time.Hour)
	s.ExitTime = &exit
	if err := e.repos.ParkingSession.Update(s); err != nil {
		t.Fatal(err)
	}
	pr := &domain.PaymentRequest{SessionID: s.ID, Amount: 5000, Status: domain.PaymentRequestPending,
		BillNumber: "T" + s.SessionCode, ExpiresAt: time.Now().Add(-2 * time.Hour)}
	if err := e.repos.PaymentRequest.Create(pr); err != nil {
		t.Fatal(err)
	}
	if n, err := sessions.CancelStale(24 * time.Hour); err != nil || n != 0 {
		t.Fatalf("cancelled %d (%v), want 0", n, err)
	}
	if got, _ := e.repos.PaymentRequest.GetByID(pr.ID); got.Status != domain.PaymentRequestPending {
		t.Fatalf("QR %s, want PENDING", got.Status)
	}
	// The QR expired by the poll loop: the next sweep takes the session.
	if _, err := e.repos.PaymentRequest.MarkStatus(pr.ID, domain.PaymentRequestPending, domain.PaymentRequestExpired); err != nil {
		t.Fatal(err)
	}
	if n, _ := sessions.CancelStale(24 * time.Hour); n != 1 {
		t.Fatalf("cancelled %d, want 1", n)
	}
}

// A real long stay (weekend) whose session the sweep cancelled: at the exit
// the session is reopened and the whole stay billed — not "entry not recorded".
func TestAutoCancelledSessionIsRevivedAtExit(t *testing.T) {
	e := newExitEnv(t)
	sessions := NewSessionService(e.repos, e.anpr.tariffSvc, e.barriers, e.anpr.hub, e.display)
	s := e.parked(t, "01D444DD", 50*time.Hour)
	e.parked(t, "01D444DE", time.Hour) // a lookalike parked inside must not get it
	if n, _ := sessions.CancelStale(24 * time.Hour); n != 1 {
		t.Fatalf("cancelled %d, want 1", n)
	}
	res := e.read(t, "01D444DD")
	if !res.RequiresPayment || res.Session == nil || res.Session.ID != s.ID {
		t.Fatalf("want the revived session billed: %+v", res)
	}
	if res.AmountDue != 50000 { // the whole stay, capped at the tariff's daily maximum
		t.Fatalf("amount %.0f, want 50000", res.AmountDue)
	}
	got, _ := e.repos.ParkingSession.GetByID(s.ID)
	if got.Status != domain.SessionActive || got.AutoCancelledAt != nil || !strings.Contains(got.Notes, "qayta tiklandi") {
		t.Fatalf("revived session: %s %v %q", got.Status, got.AutoCancelledAt, got.Notes)
	}
	e.screen(t, DisplayPaymentRequired, "01D444DD")
}

// A cancelled session is not revived once the car has a newer session (it left
// unrecorded and came back).
func TestAutoCancelledSessionNotRevivedAfterNewEntry(t *testing.T) {
	e := newExitEnv(t)
	sessions := NewSessionService(e.repos, e.anpr.tariffSvc, e.barriers, e.anpr.hub, nil)
	old := e.parked(t, "01E555EE", 50*time.Hour)
	if n, _ := sessions.CancelStale(24 * time.Hour); n != 1 {
		t.Fatalf("cancelled %d", n)
	}
	fresh := e.parked(t, "01E555EE", 5*time.Minute)
	res := e.read(t, "01E555EE")
	if res.Session == nil || res.Session.ID != fresh.ID || !res.BarrierOpened {
		t.Fatalf("want the new session let out free: %+v", res)
	}
	if got, _ := e.repos.ParkingSession.GetByID(old.ID); got.Status != domain.SessionCancelled {
		t.Fatalf("old session %s, want CANCELLED", got.Status)
	}
}
