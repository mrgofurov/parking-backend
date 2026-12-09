package service

import (
	"testing"
	"time"

	"github.com/smart-parking/parking-backend/internal/domain"
)

// openCycle restarts the lane barrier's open cycle with length d (as if the
// arm had just gone up).
func (e *exitEnv) openCycle(t *testing.T, d time.Duration) {
	t.Helper()
	bs := e.barriers.(*barrierService)
	bs.timersLock.Lock()
	bs.openCycle = d
	bs.cycleStarts[e.barrier.ID] = time.Now()
	bs.cycleEnds[e.barrier.ID] = time.Now().Add(d)
	bs.timersLock.Unlock()
}

// endOpenCycle: the arm is down again.
func (e *exitEnv) endOpenCycle() {
	bs := e.barriers.(*barrierService)
	bs.timersLock.Lock()
	delete(bs.cycleEnds, e.barrier.ID)
	bs.timersLock.Unlock()
}

func (e *exitEnv) resend(t *testing.T, plate string) *ANPRProcessResult {
	t.Helper()
	now := time.Now()
	res, err := e.anpr.ProcessEvent(&ANPREventRequest{PlateNumber: plate, CameraID: e.cam.Code, Confidence: 95,
		Resend: true, Timestamp: &now})
	if err != nil {
		t.Fatalf("resend %s: %v", plate, err)
	}
	return res
}

func (e *exitEnv) closed(t *testing.T, plate string) bool {
	t.Helper()
	s, err := e.repos.ParkingSession.FindActiveByPlate(plate)
	return err != nil || s == nil
}

// The open cycle starts when the arm goes up; an open inside it does not
// stretch it (the arm is already up and comes down behind the first car).
func TestBarrierOpenCycle(t *testing.T) {
	e := newExitEnv(t)
	bs := e.barriers.(*barrierService)
	bs.openCycle = 200 * time.Millisecond
	if _, left := e.barriers.OpenCycle(e.barrier.ID); left != 0 {
		t.Fatalf("closed barrier has a cycle: %v", left)
	}
	if err := e.barriers.OpenBarrier(e.barrier.ID, "a"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(120 * time.Millisecond)
	if err := e.barriers.OpenBarrier(e.barrier.ID, "b"); err != nil {
		t.Fatal(err)
	}
	if _, left := e.barriers.OpenCycle(e.barrier.ID); left <= 0 || left > 90*time.Millisecond {
		t.Fatalf("second open moved the cycle: %v left", left)
	}
	time.Sleep(100 * time.Millisecond)
	if _, left := e.barriers.OpenCycle(e.barrier.ID); left != 0 {
		t.Fatalf("cycle still running: %v", left)
	}
}

// 2026-12-09: A paid its QR and the barrier opened for it; B (free) waited
// behind. B's turn must come only after the arm's open cycle, or its open does
// nothing and the arm comes down in front of it.
func TestExitQueuedCarWaitsForTheOpenCycle(t *testing.T) {
	e := newExitEnv(t)
	e.barriers.(*barrierService).openCycle = 400 * time.Millisecond
	e.parked(t, "10V692AB", 3*time.Hour)
	e.parked(t, "01W614ED", 10*time.Minute) // free
	e.read(t, "10V692AB")
	st := e.screen(t, DisplayPaymentRequired, "10V692AB")
	if res := e.read(t, "01W614ED"); !res.Queued {
		t.Fatalf("B not queued: %+v", res)
	}
	paidAt := time.Now()
	e.mockPay(t, st)
	e.screen(t, DisplayPaid, "10V692AB")

	time.Sleep(150 * time.Millisecond) // past queueNextWait, inside the cycle
	if e.closed(t, "01W614ED") {
		t.Fatal("B taken while the arm was still up for A")
	}
	e.screen(t, DisplayFree, "01W614ED")
	if waited := time.Since(paidAt); waited < 400*time.Millisecond {
		t.Fatalf("B let out %v after A's open", waited)
	}
	if _, left := e.barriers.OpenCycle(e.barrier.ID); left <= 0 {
		t.Fatal("B's open started no cycle of its own")
	}
}

// The rest of the incident: B's open did nothing anyway (the arm came down),
// B is read again with the lane free — it has not left, open again.
func TestExitCarReadAgainAfterItsOpenIsLetOutAgain(t *testing.T) {
	e := newExitEnv(t)
	e.parked(t, "01W614ED", 10*time.Minute)
	if res := e.read(t, "01W614ED"); !res.BarrierOpened {
		t.Fatalf("first read: %+v", res)
	}
	e.screen(t, DisplayFree, "01W614ED")
	e.endOpenCycle()

	e.anpr.recentEvents = map[string]time.Time{} // past the 12 s debounce
	res := e.read(t, "01W614ED")
	if !res.BarrierOpened || res.Ignored {
		t.Fatalf("stuck car read again: %+v", res)
	}
	e.screen(t, DisplayPaid, "01W614ED")
}

// Read again with other cars queued meanwhile (nothing holds the lane): the
// stuck car goes first and gets no second turn from the queue.
func TestExitCarReadAgainGoesBeforeQueuedCars(t *testing.T) {
	e := newExitEnv(t)
	e.anpr.queueNextWait = time.Hour // the drain does not run in this test
	e.parked(t, "01W614ED", 10*time.Minute)
	e.parked(t, "01F011LA", 2*time.Hour)
	e.read(t, "01W614ED")
	e.endOpenCycle()
	// The car behind was queued (as after a lost open, before the lane was free).
	e.anpr.queueMu.Lock()
	el := e.anpr.exitLanes[e.cam.ID]
	el.queue = append(el.queue, queuedExit{plate: "01F011LA", readAt: time.Now(), hadActive: true},
		queuedExit{plate: "01W614ED", readAt: time.Now()})
	e.anpr.queueMu.Unlock()
	e.display.Set(e.cam, DisplayState{State: DisplayIdle})

	e.anpr.recentEvents = map[string]time.Time{}
	res := e.read(t, "01W614ED")
	if res.Queued || !res.BarrierOpened {
		t.Fatalf("stuck car not let out first: %+v", res)
	}
	e.anpr.queueMu.Lock()
	q := append([]queuedExit(nil), el.queue...)
	e.anpr.queueMu.Unlock()
	if len(q) != 1 || q[0].plate != "01F011LA" {
		t.Fatalf("queue after: %+v", q)
	}
}

// A car let out moments ago and read again while another car's QR is up is
// the car driving out in front of it: never reopened, never queued.
func TestExitCarReadAgainBehindAnotherQRIsIgnored(t *testing.T) {
	e := newExitEnv(t)
	e.parked(t, "01W614ED", 10*time.Minute)
	e.parked(t, "01F011LA", 2*time.Hour)
	e.read(t, "01W614ED")
	e.endOpenCycle()
	e.read(t, "01F011LA")
	e.screen(t, DisplayPaymentRequired, "01F011LA")

	e.anpr.recentEvents = map[string]time.Time{}
	if res := e.resend(t, "01W614ED"); res.Queued || res.BarrierOpened || !res.Ignored {
		t.Fatalf("read behind another QR: %+v", res)
	}
	e.stays(t, DisplayPaymentRequired, "01F011LA")
	if e.closed(t, "01F011LA") {
		t.Fatal("QR car let out")
	}
}

// capture-service resends a car still standing at the barrier: no debounce,
// no open-cycle skip — the barrier is opened again.
func TestExitResendSkipsDebounceAndCycle(t *testing.T) {
	e := newExitEnv(t)
	e.parked(t, "01W614ED", 10*time.Minute)
	e.read(t, "01W614ED")
	e.openCycle(t, time.Minute)
	if res := e.read(t, "01W614ED"); res.BarrierOpened {
		t.Fatalf("plain repeat inside the debounce opened: %+v", res)
	}
	res := e.resend(t, "01W614ED")
	if !res.BarrierOpened || res.Ignored {
		t.Fatalf("resend: %+v", res)
	}
	if got := e.barrierStatus(t); got != domain.BarrierOpen {
		t.Fatalf("barrier %s", got)
	}
}

// A car paid at the cashier earlier drives up while the arm is up for another
// car: its open now would do nothing, so it waits for the arm to come down and
// is let out then (code review 2026-12-09).
func TestExitCashierPaidCarDuringAnotherCarsCycleWaits(t *testing.T) {
	e := newExitEnv(t)
	z := e.parked(t, "01Z111ZZ", 2*time.Hour)
	if _, err := e.pay.CompleteSessionPayment(z.ID, CompletePaymentInput{Amount: 10000, Method: domain.PaymentCash, OperatorName: "op"}); err != nil {
		t.Fatal(err)
	}
	// Paid minutes ago.
	e.db.Model(&domain.ParkingSession{}).Where("id = ?", z.ID).Update("updated_at", time.Now().Add(-5*time.Minute))
	e.openCycle(t, 300*time.Millisecond) // the arm is up for another car
	res := e.read(t, "01Z111ZZ")
	if !res.Queued || res.BarrierOpened {
		t.Fatalf("read during another car's cycle: %+v", res)
	}
	e.screen(t, DisplayPaid, "01Z111ZZ")
	if _, left := e.barriers.OpenCycle(e.barrier.ID); left <= 0 {
		t.Fatal("not opened after the cycle")
	}
}

// A NO_SESSION screen holds the lane and cars already wait: a let-out car read
// again does not jump ahead of them (as before the change).
func TestExitLetOutCarWaitsBehindNoSessionScreen(t *testing.T) {
	e := newExitEnv(t)
	e.anpr.queueNextWait = time.Hour
	e.parked(t, "01W614ED", 10*time.Minute)
	e.read(t, "01W614ED")
	e.endOpenCycle()
	e.display.Set(e.cam, DisplayState{State: DisplayNoSession, PlateNumber: "X123"})
	e.anpr.queueMu.Lock()
	el := e.anpr.exitLanes[e.cam.ID]
	el.queue = append(el.queue, queuedExit{plate: "01F011LA", readAt: time.Now(), hadActive: true})
	e.anpr.queueMu.Unlock()
	e.anpr.recentEvents = map[string]time.Time{}
	if res := e.read(t, "01W614ED"); !res.Queued || res.BarrierOpened {
		t.Fatalf("let out past a NO_SESSION screen: %+v", res)
	}
}

// A resend replayed late (the agent's offline queue) is dropped.
func TestExitLateResendIsIgnored(t *testing.T) {
	e := newExitEnv(t)
	e.parked(t, "01W614ED", 10*time.Minute)
	e.read(t, "01W614ED")
	e.endOpenCycle()
	old := time.Now().Add(-30 * time.Second)
	res, err := e.anpr.ProcessEvent(&ANPREventRequest{PlateNumber: "01W614ED", CameraID: e.cam.Code, Confidence: 95,
		Resend: true, Timestamp: &old})
	if err != nil {
		t.Fatal(err)
	}
	if res.BarrierOpened || !res.Ignored {
		t.Fatalf("late resend: %+v", res)
	}
}

// A car paid at the cashier before it drove up, whose queued turn failed on
// the database: the retry lets it out (it was not let out meanwhile).
func TestExitRetryTurnOfCarPaidBeforeItWasQueued(t *testing.T) {
	e := newExitEnv(t)
	z := e.parked(t, "01Z111ZZ", 2*time.Hour)
	if _, err := e.pay.CompleteSessionPayment(z.ID, CompletePaymentInput{Amount: 10000, Method: domain.PaymentCash, OperatorName: "op"}); err != nil {
		t.Fatal(err)
	}
	e.endOpenCycle()
	cam, _ := e.repos.Camera.GetByID(e.cam.ID)
	branch, _ := e.repos.Branch.GetByID(cam.BranchID)
	id := cam.ID
	lane := laneCtx{cam: cam, camID: &id, barrierID: cam.BarrierID, branch: branch, direction: domain.DirectionExit,
		retryTurn: true, queuedAt: time.Now()}
	res, err := e.anpr.handleExit("01Z111ZZ", lane, nil, "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if !res.BarrierOpened {
		t.Fatalf("retry of a car paid before it was queued: %+v", res)
	}
}
