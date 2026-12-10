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

// Business rule 2026-12-10: a session the sweep cancelled is not billed. Its
// car is let out free at the exit, and the exit is recorded on that session.
func TestAutoCancelledSessionIsLetOutFreeAtExit(t *testing.T) {
	e := newExitEnv(t)
	e.anpr.cfg.StaleSessionHours = 24
	sessions := NewSessionService(e.repos, e.anpr.tariffSvc, e.barriers, e.anpr.hub, e.display)
	s := e.parked(t, "01D444DD", 50*time.Hour)
	e.parked(t, "01D444DE", time.Hour) // a lookalike parked inside must not get it
	if n, _ := sessions.CancelStale(24 * time.Hour); n != 1 {
		t.Fatalf("cancelled %d, want 1", n)
	}
	res := e.read(t, "01D444DD")
	if !res.BarrierOpened || res.RequiresPayment || res.Session == nil || res.Session.ID != s.ID {
		t.Fatalf("want the cancelled car let out free: %+v", res)
	}
	got, _ := e.repos.ParkingSession.GetByID(s.ID)
	if got.Status != domain.SessionCompleted || got.FinalFee != 0 || got.ExitTime == nil ||
		!strings.Contains(got.Notes, "bepul chiqarildi") {
		t.Fatalf("session: %s %.0f %v %q", got.Status, got.FinalFee, got.ExitTime, got.Notes)
	}
	e.screen(t, DisplayFree, "01D444DD")
}

// The same before the sweep has run: an ACTIVE session older than
// STALE_SESSION_HOURS (01W123MA, 24 h 8 min, was charged 60 000) is free.
// (Production uses 6 h; the tests use 24 h to keep their numbers.)
func TestStaleActiveSessionIsFreeAtExit(t *testing.T) {
	e := newExitEnv(t)
	e.anpr.cfg.StaleSessionHours = 24
	s := e.parked(t, "01W123MA", 24*time.Hour+8*time.Minute)
	res := e.read(t, "01W123MA")
	if !res.BarrierOpened || res.RequiresPayment {
		t.Fatalf("stale session: %+v", res)
	}
	if got, _ := e.repos.ParkingSession.GetByID(s.ID); got.Status != domain.SessionCompleted || got.FinalFee != 0 {
		t.Fatalf("session: %s %.0f", got.Status, got.FinalFee)
	}
	// Under the limit it is a stay and is billed.
	e.parked(t, "01A111AA", 23*time.Hour)
	if res := e.read(t, "01A111AA"); !res.RequiresPayment || res.AmountDue == 0 {
		t.Fatalf("23 h stay: %+v", res)
	}
}

// A QR already shown keeps its amount, even if the session crosses the limit
// while the driver looks at it.
func TestStaleSessionWithShownQRKeepsItsAmount(t *testing.T) {
	e := newExitEnv(t)
	e.anpr.cfg.StaleSessionHours = 24
	s := e.parked(t, "01A111AA", 23*time.Hour+59*time.Minute)
	if res := e.read(t, "01A111AA"); !res.RequiresPayment {
		t.Fatalf("first read: %+v", res)
	}
	e.screen(t, DisplayPaymentRequired, "01A111AA")
	e.db.Model(&domain.ParkingSession{}).Where("id = ?", s.ID).Update("entry_time", time.Now().Add(-25*time.Hour))
	e.anpr.recentEvents = map[string]time.Time{}
	if res := e.read(t, "01A111AA"); !res.RequiresPayment || res.BarrierOpened {
		t.Fatalf("read with the QR up: %+v", res)
	}
}

// Read at the entry with a session left open since the day before: the old
// session is cancelled and a new one starts, so the car is billed from now.
func TestEntryWithStaleSessionStartsANewOne(t *testing.T) {
	e := newEntryEnv(t)
	e.anpr.cfg.StaleSessionHours = 24
	old := e.parked(t, "01W123MA", 25*time.Hour)
	res := e.enter(t, "01W123MA")
	if !res.NewSession || res.Session == nil || res.Session.ID == old.ID || !res.BarrierOpened {
		t.Fatalf("entry: %+v", res)
	}
	got, _ := e.repos.ParkingSession.GetByID(old.ID)
	if got.Status != domain.SessionCancelled || !strings.Contains(got.Notes, "qayta kirdi") {
		t.Fatalf("old session: %s %q", got.Status, got.Notes)
	}
	// A car inside for a few hours read at the entry keeps its session.
	inside := e.parked(t, "01A111AA", 3*time.Hour)
	if res := e.enter(t, "01A111AA"); res.NewSession || res.Session == nil || res.Session.ID != inside.ID {
		t.Fatalf("re-entry of a car inside: %+v", res)
	}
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

// A stale session whose QR expired unpaid: the QR gets its last check, is
// marked EXPIRED and the car is let out free.
func TestStaleSessionWithExpiredQRIsCheckedThenFree(t *testing.T) {
	e := newExitEnv(t)
	e.anpr.cfg.StaleSessionHours = 24
	s := e.parked(t, "01W123MA", 25*time.Hour)
	pr := &domain.PaymentRequest{SessionID: s.ID, BranchID: s.BranchID, PlateNumber: s.PlateNumber, Provider: ProviderMock,
		Amount: 60000, Status: domain.PaymentRequestPending, BillNumber: "T" + s.SessionCode, ExpiresAt: time.Now().Add(-time.Minute)}
	if err := e.repos.PaymentRequest.Create(pr); err != nil {
		t.Fatal(err)
	}
	res := e.read(t, "01W123MA")
	if !res.BarrierOpened || res.RequiresPayment {
		t.Fatalf("stale session with an expired QR: %+v", res)
	}
	if got, _ := e.repos.PaymentRequest.GetByID(pr.ID); got.Status != domain.PaymentRequestExpired {
		t.Fatalf("QR %s, want EXPIRED", got.Status)
	}
}

// At the entry the old session is replaced even if it was read at an exit
// within the hour (the sweep's guard is for a car standing at an exit).
func TestEntryReplacesStaleSessionReadAtExitRecently(t *testing.T) {
	e := newEntryEnv(t)
	e.anpr.cfg.StaleSessionHours = 24
	old := e.parked(t, "01W123MA", 26*time.Hour)
	exit := time.Now().Add(-20 * time.Minute)
	e.db.Model(&domain.ParkingSession{}).Where("id = ?", old.ID).Update("exit_time", &exit)
	res := e.enter(t, "01W123MA")
	if !res.NewSession || res.Session == nil || res.Session.ID == old.ID {
		t.Fatalf("entry: %+v", res)
	}
}

// The panel's recalculation quotes nothing for a session the exit lets out free.
func TestRecalculateStaleSessionIsFree(t *testing.T) {
	e := newExitEnv(t)
	sessions := NewSessionService(e.repos, e.anpr.tariffSvc, e.barriers, e.anpr.hub, nil).(*sessionService)
	sessions.staleAfter.Store(int64(24 * time.Hour))
	stale := e.parked(t, "01W123MA", 25*time.Hour)
	stay := e.parked(t, "01A111AA", 5*time.Hour)
	if got, _ := sessions.RecalculateFee(stale.ID); got.FinalFee != 0 {
		t.Fatalf("stale: %.0f", got.FinalFee)
	}
	if got, _ := sessions.RecalculateFee(stay.ID); got.FinalFee == 0 {
		t.Fatal("5 h stay quoted free")
	}
}

// Production threshold (rule 2026-12-10): 6 hours.
func TestStaleThresholdSixHours(t *testing.T) {
	e := newExitEnv(t)
	e.anpr.cfg.StaleSessionHours = 6
	e.parked(t, "01W123MA", 6*time.Hour+5*time.Minute)
	if res := e.read(t, "01W123MA"); !res.BarrierOpened || res.RequiresPayment {
		t.Fatalf("over 6 h: %+v", res)
	}
	e.parked(t, "01A111AA", 5*time.Hour)
	if res := e.read(t, "01A111AA"); !res.RequiresPayment || res.AmountDue == 0 {
		t.Fatalf("5 h stay: %+v", res)
	}
}
