package service

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/smart-parking/parking-backend/internal/domain"
)

func sessionsOf(plates ...string) []domain.ParkingSession {
	out := make([]domain.ParkingSession, len(plates))
	for i, p := range plates {
		out[i] = domain.ParkingSession{ID: uuid.New(), PlateNumber: p}
	}
	return out
}

// Pairs seen at the branch on 2026-12-08 (exit read → entry read).
func TestBestPlateMatchFieldMisreads(t *testing.T) {
	inside := sessionsOf("01L730OC", "01Z238TB", "01A018BD", "10I449JC", "01K667VC", "70T018PA", "01B888QB")
	cases := []struct{ read, want string }{
		{"01L730QC", "01L730OC"}, // O/Q
		{"30Z238TB", "01Z238TB"}, // region misread
		{"Z238TB", "01Z238TB"},   // region dropped
		{"10T018PA", "70T018PA"}, // region misread
		{"01K667YC", "01K667VC"}, // one letter
		{"AC18BD", ""},           // region dropped AND a letter wrong: too far
		{"01U449JC", ""},         // region AND a letter wrong: too far
		{"01X555XX", ""},         // nothing like it inside
		{"K667", ""},             // too short to go on
		{"O1L730QC", "01L730OC"}, // lookalike letter in the region
	}
	for _, c := range cases {
		got := ""
		if m := bestPlateMatch(c.read, inside); m != nil {
			got = m.PlateNumber
		}
		if got != c.want {
			t.Errorf("%s: got %q, want %q", c.read, got, c.want)
		}
	}
}

// Two cars inside that the read could equally be: guessing would charge the
// wrong one.
func TestBestPlateMatchAmbiguousIsRejected(t *testing.T) {
	if m := bestPlateMatch("01A123BC", sessionsOf("01A123BD", "01A123BE")); m != nil {
		t.Fatalf("ambiguous read matched %s", m.PlateNumber)
	}
	// Second candidate only one step farther than the best: still too close.
	if m := bestPlateMatch("01A123BC", sessionsOf("01A123BO", "01A124BE")); m != nil {
		t.Fatalf("near-ambiguous read matched %s", m.PlateNumber)
	}
	// Lookalike-equal to two plates (B/8): neither is taken.
	if m := bestPlateMatch("01A123BC", sessionsOf("01A1238C", "01A12BBC")); m != nil {
		t.Fatalf("lookalike-ambiguous read matched %s", m.PlateNumber)
	}
}

// The car's exit read was misread: its session is found, the fee is charged
// to it and the read is noted on the session.
func TestExitMisreadFindsTheSession(t *testing.T) {
	e := newExitEnv(t)
	s := e.parked(t, "01Z238TB", 5*time.Minute) // free time
	e.parked(t, "01A111AA", time.Hour)

	res := e.read(t, "30Z238TB")
	if !res.BarrierOpened || res.Session == nil || res.Session.ID != s.ID {
		t.Fatalf("misread exit should let 01Z238TB out: %+v", res)
	}
	got, _ := e.repos.ParkingSession.GetByID(s.ID)
	if got.Status != domain.SessionCompleted {
		t.Fatalf("session %s, want COMPLETED", got.Status)
	}
	if want := "[Chiqishda 30Z238TB deb o'qildi]"; !strings.Contains(got.Notes, want) {
		t.Fatalf("notes %q lack %q", got.Notes, want)
	}
	e.screen(t, DisplayFree, "01Z238TB")
}

// A misread of a car that must pay gets that car's own QR.
func TestExitMisreadPayingCarGetsItsQR(t *testing.T) {
	e := newExitEnv(t)
	s := e.parked(t, "01L730OC", 2*time.Hour)
	res := e.read(t, "01L730QC")
	if !res.RequiresPayment || res.Session == nil || res.Session.ID != s.ID {
		t.Fatalf("want a payment for 01L730OC: %+v", res)
	}
	st := e.screen(t, DisplayPaymentRequired, "01L730OC")
	e.mockPay(t, st)
	e.screen(t, DisplayPaid, "01L730OC")
}

// A plate with a session of its own is never "corrected" to another one, and
// a paid car driving out is not matched to someone else's open session.
func TestExitExactAndRecentlyPaidAreNotCorrected(t *testing.T) {
	e := newExitEnv(t)
	e.parked(t, "01A111AA", 2*time.Hour)
	b := e.parked(t, "01A111AB", 5*time.Minute)
	if res := e.read(t, "01A111AB"); res.Session == nil || res.Session.ID != b.ID || !res.BarrierOpened {
		t.Fatalf("exact read: %+v", res)
	}
	// B is closed now; its next read (past the reopen guard, inside the grace)
	// must not turn into A, which is still parked and owes money.
	e.anpr.cfg.ReopenGuardSeconds = 0
	e.read(t, "01A111AB")
	if a, _ := e.repos.ParkingSession.FindActiveByPlate("01A111AA"); a == nil || a.ExitTime != nil {
		t.Fatalf("A's session was touched by B's read: %+v", a)
	}
}

// No session at all and nothing close: "entry not recorded", as before.
func TestExitUnknownPlateStillNoSession(t *testing.T) {
	e := newExitEnv(t)
	e.parked(t, "01A111AA", time.Hour)
	if res := e.read(t, "40X999ZZ"); res.Session != nil || res.BarrierOpened {
		t.Fatalf("unknown plate: %+v", res)
	}
	e.screen(t, DisplayNoSession, "40X999ZZ")
}

// A paid car read again while driving out, as a lookalike of a car parked
// inside: it stays its own (closed) plate — the parked car's session is not
// touched and the barrier is not opened again.
func TestExitPaidCarMisreadIsNotMatchedToParkedLookalike(t *testing.T) {
	e := newExitEnv(t)
	a := e.parked(t, "01L730OC", 2*time.Hour)
	c := e.parked(t, "01L730DX", 3*time.Minute) // free: a wrong match would open the barrier
	e.read(t, "01L730OC")
	st := e.screen(t, DisplayPaymentRequired, "01L730OC")
	e.mockPay(t, st)
	e.screen(t, DisplayPaid, "01L730OC")
	if got, _ := e.repos.ParkingSession.GetByID(a.ID); got.Status != domain.SessionCompleted {
		t.Fatalf("A %s", got.Status)
	}

	e.anpr.recentEvents = map[string]time.Time{}
	if m := bestPlateMatch("01L730QX", sessionsOf("01L730DX"), "01L730OC"); m != nil {
		t.Fatalf("matched %s next to a paid lookalike", m.PlateNumber)
	}
	res := e.read(t, "01L730QC")
	if res.BarrierOpened {
		t.Fatalf("barrier reopened: %+v", res)
	}
	if got, _ := e.repos.ParkingSession.GetByID(c.ID); got.Status != domain.SessionActive || got.ExitTime != nil {
		t.Fatalf("parked C was touched: %s %v", got.Status, got.ExitTime)
	}
}

// The car standing at its QR is re-read with one character wrong: it is the
// same car — its QR stays and the read is not queued behind itself.
func TestExitMisreadOfBlockingCarKeepsItsQR(t *testing.T) {
	e := newExitEnv(t)
	e.parked(t, "01A111AA", 2*time.Hour)
	e.read(t, "01A111AA")
	st := e.screen(t, DisplayPaymentRequired, "01A111AA")

	e.anpr.recentEvents = map[string]time.Time{}
	if res := e.read(t, "01A111AQ"); res.Queued || res.Ignored || res.Session == nil || res.Session.PlateNumber != "01A111AA" {
		t.Fatalf("misread of the car in front: %+v", res)
	}
	got := e.screen(t, DisplayPaymentRequired, "01A111AA")
	if got.PaymentRequestID == nil || *got.PaymentRequestID != *st.PaymentRequestID {
		t.Fatal("the car's QR changed")
	}
}
