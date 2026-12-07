package service

import (
	"testing"
	"time"

	"github.com/smart-parking/parking-backend/internal/domain"
)

func (e *exitEnv) readAt(t *testing.T, plate, source string, at time.Time) *ANPRProcessResult {
	t.Helper()
	res, err := e.anpr.ProcessEvent(&ANPREventRequest{PlateNumber: plate, CameraID: e.cam.Code, Confidence: 95,
		Timestamp: &at, Source: source})
	if err != nil {
		t.Fatalf("read %s: %v", plate, err)
	}
	return res
}

// A capture-service read delivered 14 min late (2026-12-07: a stuck backend
// released its backlog at once) must not open the barrier or close the
// session: the car is long gone.
func TestStaleCaptureReadIsIgnored(t *testing.T) {
	e := newExitEnv(t)
	e.anpr.cfg.StaleEventSeconds = 60
	s := e.parked(t, "01Y262AD", 5*time.Minute) // free minutes: a fresh read would open

	res := e.readAt(t, "01Y262AD", "capture-service", time.Now().Add(-14*time.Minute))
	if !res.Ignored || res.BarrierOpened {
		t.Fatalf("stale read: ignored=%v opened=%v (%s)", res.Ignored, res.BarrierOpened, res.Message)
	}
	if st := e.barrierStatus(t); st != domain.BarrierClosed {
		t.Fatalf("barrier %s after a stale read", st)
	}
	now, _ := e.repos.ParkingSession.GetByID(s.ID)
	if now.Status != domain.SessionActive {
		t.Fatalf("session %s after a stale read", now.Status)
	}

	// The same car read just now is let out as usual.
	res = e.readAt(t, "01Y262AD", "capture-service", time.Now().Add(-2*time.Second))
	if res.Ignored || !res.BarrierOpened {
		t.Fatalf("fresh read: ignored=%v opened=%v (%s)", res.Ignored, res.BarrierOpened, res.Message)
	}
}

// Camera clocks are not trusted, and 0 turns the check off.
func TestStaleCheckOnlyForCaptureService(t *testing.T) {
	e := newExitEnv(t)
	e.anpr.cfg.StaleEventSeconds = 60
	e.parked(t, "01A111AA", 5*time.Minute)
	if res := e.readAt(t, "01A111AA", "hikvision", time.Now().Add(-time.Hour)); res.Ignored || !res.BarrierOpened {
		t.Fatalf("hikvision read with an old camera clock: ignored=%v opened=%v (%s)", res.Ignored, res.BarrierOpened, res.Message)
	}

	e2 := newExitEnv(t) // StaleEventSeconds 0
	e2.parked(t, "01B222BB", 5*time.Minute)
	if res := e2.readAt(t, "01B222BB", "capture-service", time.Now().Add(-time.Hour)); res.Ignored || !res.BarrierOpened {
		t.Fatalf("check off: ignored=%v opened=%v (%s)", res.Ignored, res.BarrierOpened, res.Message)
	}
}

// A read that arrives fresh but waits on the exit lane lock (another request
// stuck holding it, as on 2026-12-07) is too late once it gets the lane.
func TestReadThatWaitedOnTheLaneIsIgnored(t *testing.T) {
	e := newExitEnv(t)
	e.anpr.cfg.StaleEventSeconds = 1
	e.parked(t, "01Y262AD", 5*time.Minute)

	el := e.anpr.exitLaneFor(e.cam.ID)
	el.mu.Lock()
	done := make(chan *ANPRProcessResult)
	go func() {
		at := time.Now()
		res, err := e.anpr.ProcessEvent(&ANPREventRequest{PlateNumber: "01Y262AD", CameraID: e.cam.Code,
			Confidence: 95, Timestamp: &at, Source: "hikvision"}) // camera clock not used: the wait counts
		if err != nil {
			t.Error(err)
		}
		done <- res
	}()
	time.Sleep(1300 * time.Millisecond)
	el.mu.Unlock()

	res := <-done
	if res == nil || !res.Ignored || res.BarrierOpened {
		t.Fatalf("read after waiting on the lane: %+v", res)
	}
	if st := e.barrierStatus(t); st != domain.BarrierClosed {
		t.Fatalf("barrier %s", st)
	}
}
