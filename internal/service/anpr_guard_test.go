package service

import (
	"github.com/google/uuid"
	"github.com/smart-parking/parking-backend/internal/domain"
	"testing"
	"time"

	"github.com/smart-parking/parking-backend/internal/config"
)

func TestReopenGuard(t *testing.T) {
	s := &anprService{cfg: &config.Config{ReopenGuardSeconds: 90}}
	just := time.Now().Add(-20 * time.Second)
	old := time.Now().Add(-5 * time.Minute)
	if !s.withinReopenGuard(&just) {
		t.Fatal("car seen 20 s after passing must not reopen the barrier")
	}
	if s.withinReopenGuard(&old) {
		t.Fatal("5 min later it is a new arrival")
	}
	if s.withinReopenGuard(nil) {
		t.Fatal("no time, no guard")
	}
	s.cfg.ReopenGuardSeconds = 0
	if s.withinReopenGuard(&just) {
		t.Fatal("guard off")
	}
}

func TestDemoPayOnlyInMockMode(t *testing.T) {
	s := &qrPaymentService{mode: QRModeLive}
	if _, err := s.DemoPay("ANY"); err == nil {
		t.Fatal("demo pay must be refused outside mock mode")
	}
}

func TestDisplayClearWaitingOnlyClearsWaitingScreens(t *testing.T) {
	d := NewDisplayService(nil, nil)
	cam := &domain.Camera{ID: uuid.New(), Code: "cam-exit"}

	d.Set(cam, DisplayState{State: DisplayPaymentRequired, PlateNumber: "01L032DB"})
	if !d.ClearWaiting(cam) || d.Get(cam).State != DisplayIdle {
		t.Fatal("payment screen must go home when the car leaves")
	}

	d.Set(cam, DisplayState{State: DisplayPaid, PlateNumber: "01L032DB"})
	if d.ClearWaiting(cam) || d.Get(cam).State != DisplayPaid {
		t.Fatal("a PAID screen is left to its own short timer")
	}
}

func TestPaymentScreenTimeout(t *testing.T) {
	d := NewDisplayService(nil, nil)
	d.SetPaymentTimeout(2 * time.Minute)
	if d.idleAfter(DisplayPaymentRequired) != 2*time.Minute {
		t.Fatal("payment timeout not applied")
	}
	if d.idleAfter(DisplayPaid) != 5*time.Second || d.idleAfter(DisplayWelcome) != 15*time.Second {
		t.Fatal("other states keep their timers")
	}
}

// The "entry not recorded" screen must not hold the lane for long: the cars
// behind wait while it is up.
func TestNoSessionScreenIsShort(t *testing.T) {
	d := NewDisplayService(nil, nil)
	if got := d.idleAfter(DisplayNoSession); got <= 0 || got > 10*time.Second {
		t.Fatalf("NO_SESSION stays %v, want at most 10s", got)
	}
}
