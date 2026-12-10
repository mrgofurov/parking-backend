package service

import (
	"strings"
	"testing"
	"time"

	"github.com/smart-parking/parking-backend/internal/domain"
)

func newOpenUnknownEnv(t *testing.T) *exitEnv {
	t.Helper()
	e := newExitEnv(t)
	e.anpr.cfg.ExitOpenUnknown = true
	return e
}

// A car with no recorded entry is let out free and a closed record is left
// for the operator (the session the user cancelled by hand, 01B790MB,
// 2026-12-08).
func TestExitUnknownPlateIsLetOutFree(t *testing.T) {
	e := newOpenUnknownEnv(t)
	res := e.read(t, "01B790MB")
	if !res.BarrierOpened || res.RequiresPayment || res.Session == nil {
		t.Fatalf("want the barrier open: %+v", res)
	}
	got, _ := e.repos.ParkingSession.GetByID(res.Session.ID)
	if got.Status != domain.SessionCompleted || got.FinalFee != 0 || !strings.Contains(got.Notes, "Kirish qayd etilmagan") {
		t.Fatalf("record: %s %.0f %q", got.Status, got.FinalFee, got.Notes)
	}
	e.screen(t, DisplayFree, "01B790MB")

	// Seen again while the arm is still up for it: the read is of the car
	// passing under it, nothing to open.
	e.anpr.recentEvents = map[string]time.Time{}
	e.openCycle(t, time.Minute)
	if res := e.read(t, "01B790MB"); res.BarrierOpened || !res.Ignored {
		t.Fatalf("second read: %+v", res)
	}
	// Seen again once the arm is down: it has not left — open again.
	e.endOpenCycle()
	e.anpr.recentEvents = map[string]time.Time{}
	if res := e.read(t, "01B790MB"); !res.BarrierOpened || res.Ignored {
		t.Fatalf("read after the arm came down: %+v", res)
	}
}

// Not a plate (the camera's own "Camera 01" text) or a fragment: no free
// open, the operator is asked as before.
func TestExitUnknownNonPlateStillAsksOperator(t *testing.T) {
	e := newOpenUnknownEnv(t)
	for _, p := range []string{"CAMERA01", "1K6572", "AC18BD"} {
		e.anpr.recentEvents = map[string]time.Time{}
		if res := e.read(t, p); res.BarrierOpened {
			t.Fatalf("%s opened the barrier: %+v", p, res)
		}
		e.screen(t, DisplayNoSession, p)
	}
}

// A car with an open session still pays: the free open is only for cars the
// system knows nothing about.
func TestExitOpenUnknownKeepsBillingKnownCars(t *testing.T) {
	e := newOpenUnknownEnv(t)
	e.parked(t, "01A111AA", 2*time.Hour)
	if res := e.read(t, "01A111AA"); !res.RequiresPayment || res.BarrierOpened {
		t.Fatalf("known car: %+v", res)
	}
	// Its one-character misread is its own session, not a free exit.
	e.anpr.recentEvents = map[string]time.Time{}
	if res := e.read(t, "01A111AQ"); res.BarrierOpened || res.Session == nil || res.Session.PlateNumber != "01A111AA" {
		t.Fatalf("misread of the paying car: %+v", res)
	}
}

// An unknown car behind a car looking at its QR waits its turn: the barrier
// must not open while the unpaid car stands at it.
func TestExitUnknownCarWaitsBehindUnpaidCar(t *testing.T) {
	e := newOpenUnknownEnv(t)
	e.parked(t, "01A111AA", 2*time.Hour)
	e.read(t, "01A111AA")
	st := e.screen(t, DisplayPaymentRequired, "01A111AA")

	if res := e.read(t, "01C555XX"); !res.Queued || res.BarrierOpened {
		t.Fatalf("unknown car behind: %+v", res)
	}
	e.stays(t, DisplayPaymentRequired, "01A111AA")
	e.mockPay(t, st)
	e.screen(t, DisplayPaid, "01A111AA")
	e.screen(t, DisplayFree, "01C555XX")
}

func TestIsUzbekPlate(t *testing.T) {
	for p, want := range map[string]bool{
		"01B790MB": true, "01556JNA": true, "01H012727": true, "70T018PA": true,
		"D123456": true, "X094238": true, "CMD0001": true, "UN1234": true, "01M025845": true, "01123AA": true,
		"A123456": false, "UN12": false, "011234AB": false, "01123ABCD": false,
		"CAMERA01": false, "AC18BD": false, "1K6572": false, "K667": false, "01A12BC": false,
	} {
		if got := isUzbekPlate(p); got != want {
			t.Errorf("%s: %v, want %v", p, got, want)
		}
	}
}
