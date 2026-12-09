package service

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/google/uuid"
	"github.com/smart-parking/parking-backend/internal/config"
	"github.com/smart-parking/parking-backend/internal/domain"
	"github.com/smart-parking/parking-backend/internal/repository"
	"gorm.io/gorm"
)

type exitEnv struct {
	db       *gorm.DB
	repos    *repository.RepositoryContainer
	anpr     *anprService
	qr       QRPaymentService
	pay      PaymentService
	display  *DisplayService
	cam      *domain.Camera
	barrier  *domain.Barrier
	barriers BarrierService
}

// newExitEnv: one branch with an exit lane (camera + software barrier),
// UzQR in mock mode, tariff 15 free minutes then 5 000 UZS / hour.
func newExitEnv(t *testing.T) *exitEnv {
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
	branch := &domain.Branch{ID: uuid.New(), Name: "Test", TotalSpaces: 10}
	tariff := &domain.Tariff{ID: uuid.New(), Name: "Asosiy", IsDefault: true, FreeMinutes: 15, HourlyPrice: 5000, DailyMaxPrice: 50000}
	barrier := &domain.Barrier{ID: uuid.New(), Name: "Chiqish", BranchID: branch.ID, Direction: domain.DirectionExit,
		ControlType: domain.BarrierControlNone, Status: domain.BarrierClosed}
	cam := &domain.Camera{ID: uuid.New(), Code: "cam-exit", Name: "Chiqish", BranchID: branch.ID,
		Direction: domain.DirectionExit, BarrierID: &barrier.ID}
	for _, v := range []interface{}{branch, tariff, barrier, cam} {
		if err := db.Create(v).Error; err != nil {
			t.Fatal(err)
		}
	}

	cfg := &config.Config{MunisMode: QRModeMock, PaymentQRTTLMinutes: 15, PaymentPollSeconds: 3,
		ExitGraceMinutes: 15, ReopenGuardSeconds: 90}
	hub := NewWebSocketHub()
	display := NewDisplayService(hub, nil)
	barrierSvc := NewBarrierService(repos.Barrier, hub, nil)
	// The arm's open cycle: short, so queued cars follow quickly.
	barrierSvc.(*barrierService).openCycle = 20 * time.Millisecond
	pay := NewPaymentService(repos, barrierSvc, display, hub)
	qr := NewQRPaymentService(cfg, repos, pay, display)
	anpr := NewANPRService(cfg, repos, NewTariffService(repos.Tariff), barrierSvc, qr, display, hub).(*anprService)
	anpr.queueNextWait = 30 * time.Millisecond
	barrierSvc.SetOperatorOpenListener(anpr.BarrierOpenedByOperator)
	return &exitEnv{db: db, repos: repos, anpr: anpr, qr: qr, pay: pay, display: display, cam: cam, barrier: barrier, barriers: barrierSvc}
}

// parked creates an active session that entered `ago` before now.
func (e *exitEnv) parked(t *testing.T, plate string, ago time.Duration) *domain.ParkingSession {
	t.Helper()
	tariff, _ := e.repos.Tariff.GetDefault()
	s := &domain.ParkingSession{ID: uuid.New(), SessionCode: generateSessionCode(), BranchID: e.cam.BranchID,
		PlateNumber: plate, EntryTime: time.Now().Add(-ago), TariffID: tariff.ID, Status: domain.SessionActive,
		CreatedAt: time.Now(), UpdatedAt: time.Now()}
	if err := e.repos.ParkingSession.Create(s); err != nil {
		t.Fatal(err)
	}
	return s
}

func (e *exitEnv) read(t *testing.T, plate string) *ANPRProcessResult {
	t.Helper()
	res, err := e.anpr.ProcessEvent(&ANPREventRequest{PlateNumber: plate, CameraID: e.cam.Code, Confidence: 95})
	if err != nil {
		t.Fatalf("read %s: %v", plate, err)
	}
	return res
}

// screen waits until the monitor shows state for plate (a payment screen: with
// its QR, which comes a moment later).
func (e *exitEnv) screen(t *testing.T, state, plate string) DisplayState {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		st := e.display.Get(e.cam)
		if st.State == state && st.PlateNumber == plate && (state != DisplayPaymentRequired || st.PaymentRequestID != nil) {
			return st
		}
		if time.Now().After(deadline) {
			t.Fatalf("monitor: want %s %s, got %s %s (%s)", state, plate, st.State, st.PlateNumber, st.Message)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// stays checks the monitor keeps showing state for plate for a while.
func (e *exitEnv) stays(t *testing.T, state, plate string) {
	t.Helper()
	time.Sleep(120 * time.Millisecond)
	if st := e.display.Get(e.cam); st.State != state || st.PlateNumber != plate {
		t.Fatalf("monitor changed: want %s %s, got %s %s", state, plate, st.State, st.PlateNumber)
	}
}

func (e *exitEnv) mockPay(t *testing.T, st DisplayState) {
	t.Helper()
	if st.PaymentRequestID == nil {
		t.Fatal("no QR on the monitor")
	}
	if _, err := e.qr.MockPay(*st.PaymentRequestID); err != nil {
		t.Fatal(err)
	}
}

// The main sequence: A must pay; B (must pay) and C (free) are read behind it.
// Each car gets its own screen in order and nobody loses the QR in front.
func TestExitQueueCarsBehindWaitTheirTurn(t *testing.T) {
	e := newExitEnv(t)
	e.parked(t, "01A111AA", 2*time.Hour)
	e.parked(t, "01B222BB", 3*time.Hour)
	c := e.parked(t, "01C333CC", 5*time.Minute)

	if res := e.read(t, "01A111AA"); !res.RequiresPayment {
		t.Fatalf("A: %+v", res)
	}
	stA := e.screen(t, DisplayPaymentRequired, "01A111AA")

	if res := e.read(t, "01B222BB"); !res.Queued {
		t.Fatalf("B should be queued: %+v", res)
	}
	if res := e.read(t, "01C333CC"); !res.Queued {
		t.Fatalf("C should be queued: %+v", res)
	}
	e.stays(t, DisplayPaymentRequired, "01A111AA")
	if s, _ := e.repos.ParkingSession.FindActiveByPlate("01B222BB"); s.ExitTime != nil {
		t.Fatal("a queued car's session must not be touched")
	}

	// A re-read while it stands there: handled as usual, same QR.
	e.anpr.recentEvents = map[string]time.Time{}
	if res := e.read(t, "01A111AA"); res.Queued || res.PaymentRequest == nil || res.PaymentRequest.ID != *stA.PaymentRequestID {
		t.Fatalf("A re-read: %+v", res)
	}

	e.mockPay(t, stA)
	e.screen(t, DisplayPaid, "01A111AA")
	stB := e.screen(t, DisplayPaymentRequired, "01B222BB")
	if stB.Amount <= 0 || stB.QRPayload == "" {
		t.Fatalf("B screen: %+v", stB)
	}
	e.stays(t, DisplayPaymentRequired, "01B222BB")

	e.mockPay(t, stB)
	e.screen(t, DisplayPaid, "01B222BB")
	e.screen(t, DisplayFree, "01C333CC")
	if s, _ := e.repos.ParkingSession.GetByID(c.ID); s.Status != domain.SessionCompleted {
		t.Fatalf("C session %s", s.Status)
	}
}

// A free car in front never blocks: the next read replaces its screen.
func TestExitQueueFreeCarDoesNotBlock(t *testing.T) {
	e := newExitEnv(t)
	e.parked(t, "01C333CC", 5*time.Minute)
	e.parked(t, "01A111AA", 2*time.Hour)

	e.read(t, "01C333CC")
	e.screen(t, DisplayFree, "01C333CC")
	if res := e.read(t, "01A111AA"); res.Queued {
		t.Fatalf("A queued behind a free car: %+v", res)
	}
	e.screen(t, DisplayPaymentRequired, "01A111AA")
}

// NO_SESSION is often a misread: the correct read of the car is not queued.
func TestExitQueueUnknownPlateDoesNotBlock(t *testing.T) {
	e := newExitEnv(t)
	e.parked(t, "01A111AA", 2*time.Hour)

	// A misread too far off to be matched to A's session (plate_match.go).
	e.read(t, "01A111XY")
	e.screen(t, DisplayNoSession, "01A111XY")
	if res := e.read(t, "01A111AA"); res.Queued {
		t.Fatalf("queued behind a misread: %+v", res)
	}
	e.screen(t, DisplayPaymentRequired, "01A111AA")
}

// Operator opens the exit barrier from the panel: the car in front counts as
// gone and the queued car gets its screen.
func TestExitQueueManualOpenMovesOn(t *testing.T) {
	e := newExitEnv(t)
	e.parked(t, "01A111AA", 2*time.Hour)
	e.parked(t, "01B222BB", 2*time.Hour)

	e.read(t, "01A111AA")
	e.screen(t, DisplayPaymentRequired, "01A111AA")
	e.read(t, "01B222BB")

	if err := e.barriers.OpenByOperator(e.barrier.ID, "test"); err != nil {
		t.Fatal(err)
	}
	e.screen(t, DisplayPaymentRequired, "01B222BB")
}

// A manual open of another branch's exit barrier leaves this lane alone.
func TestExitQueueManualOpenOtherBranchIgnored(t *testing.T) {
	e := newExitEnv(t)
	e.parked(t, "01A111AA", 2*time.Hour)
	other := &domain.Barrier{ID: uuid.New(), Name: "Boshqa", BranchID: uuid.New(), Direction: domain.DirectionExit,
		ControlType: domain.BarrierControlNone, Status: domain.BarrierClosed}
	if err := e.repos.Barrier.Create(other); err != nil {
		t.Fatal(err)
	}
	e.read(t, "01A111AA")
	e.screen(t, DisplayPaymentRequired, "01A111AA")
	if err := e.barriers.OpenByOperator(other.ID, "test"); err != nil {
		t.Fatal(err)
	}
	e.stays(t, DisplayPaymentRequired, "01A111AA")
}

// The cashier takes money from B (queued) while A's QR is up: the payment is
// recorded, but the barrier stays closed and A keeps its screen — otherwise A
// would drive out unpaid. B is let out when its turn comes.
func TestExitQueuePaymentWhileAnotherCarBlocksHoldsBarrier(t *testing.T) {
	e := newExitEnv(t)
	e.parked(t, "01A111AA", 2*time.Hour)
	b := e.parked(t, "01B222BB", 2*time.Hour)

	e.read(t, "01A111AA")
	stA := e.screen(t, DisplayPaymentRequired, "01A111AA")
	e.read(t, "01B222BB") // queued

	if _, err := e.pay.CompleteSessionPayment(b.ID, CompletePaymentInput{Amount: 10000, Method: domain.PaymentCash, OperatorName: "op"}); err != nil {
		t.Fatal(err)
	}
	if s, _ := e.repos.ParkingSession.GetByID(b.ID); s.Status != domain.SessionCompleted {
		t.Fatalf("B session %s", s.Status)
	}
	if br, _ := e.repos.Barrier.GetByID(e.barrier.ID); br.Status == domain.BarrierOpen {
		t.Fatal("barrier opened while A (unpaid) stands at it")
	}
	e.stays(t, DisplayPaymentRequired, "01A111AA")

	// A pays: A goes, then B (already paid) is let out without a new charge.
	e.mockPay(t, stA)
	e.screen(t, DisplayPaid, "01A111AA")
	e.screen(t, DisplayPaid, "01B222BB")
}

// A drain that found the queue empty must not strand a car queued right after.
func TestExitQueueReadOnFreeLaneWithQueueIsDrained(t *testing.T) {
	e := newExitEnv(t)
	e.parked(t, "01A111AA", 2*time.Hour)
	e.parked(t, "01B222BB", 2*time.Hour)
	// The state a lost wakeup leaves: lane free, a car waiting, no timer.
	el := e.anpr.exitLaneFor(e.cam.ID)
	el.queue = []queuedExit{{plate: "01A111AA", readAt: time.Now()}}

	if res := e.read(t, "01B222BB"); !res.Queued {
		t.Fatalf("B jumped the queue: %+v", res)
	}
	e.screen(t, DisplayPaymentRequired, "01A111AA")
}

// NO_SESSION does not queue live reads, but a queued car waits until it ends:
// an unknown car may stand at the barrier.
func TestExitQueueNoSessionHoldsDrain(t *testing.T) {
	e := newExitEnv(t)
	e.parked(t, "01C333CC", 5*time.Minute)
	el := e.anpr.exitLaneFor(e.cam.ID)
	el.queue = []queuedExit{{plate: "01C333CC", readAt: time.Now()}}
	e.display.Set(e.cam, DisplayState{State: DisplayNoSession, PlateNumber: "77X777XX"})

	e.anpr.scheduleDrain(e.cam.ID, 0)
	e.stays(t, DisplayNoSession, "77X777XX")

	e.display.Set(e.cam, DisplayState{State: DisplayIdle}) // its timeout
	e.screen(t, DisplayFree, "01C333CC")
}

// The expired-QR reissue must not land on another car's screen (that driver
// would pay this car's bill).
func TestReissueDoesNotTouchAnotherCarsScreen(t *testing.T) {
	e := newExitEnv(t)
	e.parked(t, "01A111AA", 2*time.Hour)
	e.parked(t, "01B222BB", 2*time.Hour)

	e.read(t, "01A111AA")
	stA := e.screen(t, DisplayPaymentRequired, "01A111AA")
	oldA, _ := e.repos.PaymentRequest.GetByID(*stA.PaymentRequestID)

	// Meanwhile A was let through and B got the screen.
	if err := e.barriers.OpenByOperator(e.barrier.ID, "test"); err != nil {
		t.Fatal(err)
	}
	e.read(t, "01B222BB")
	stB := e.screen(t, DisplayPaymentRequired, "01B222BB")

	e.qr.(*qrPaymentService).reissueIfDisplayed(oldA)
	now := e.display.Get(e.cam)
	if now.PlateNumber != "01B222BB" || *now.PaymentRequestID != *stB.PaymentRequestID || now.Amount != stB.Amount {
		t.Fatalf("B's screen changed: %+v", now)
	}
}

func TestTestQRRefusedWhileCarWaits(t *testing.T) {
	e := newExitEnv(t)
	e.parked(t, "01A111AA", 2*time.Hour)
	e.read(t, "01A111AA")
	e.screen(t, DisplayPaymentRequired, "01A111AA")
	if _, err := e.qr.IssueTest(e.cam, 1000, "superadmin"); err == nil {
		t.Fatal("test QR replaced a waiting car's QR")
	}
}

// Lane clear: nothing in view, so the queued cars are gone too.
func TestExitQueueLaneClearDropsQueue(t *testing.T) {
	e := newExitEnv(t)
	e.parked(t, "01A111AA", 2*time.Hour)
	e.parked(t, "01B222BB", 2*time.Hour)

	e.read(t, "01A111AA")
	e.screen(t, DisplayPaymentRequired, "01A111AA")
	e.read(t, "01B222BB")
	if _, err := e.anpr.LaneClear(e.cam.Code); err != nil {
		t.Fatal(err)
	}
	e.stays(t, DisplayIdle, "")
}

// The SUPERADMIN test QR never holds up real cars.
func TestExitQueueTestQRDoesNotBlock(t *testing.T) {
	e := newExitEnv(t)
	e.parked(t, "01A111AA", 2*time.Hour)
	if _, err := e.qr.IssueTest(e.cam, 1000, "superadmin"); err != nil {
		t.Fatal(err)
	}
	e.screen(t, DisplayPaymentRequired, TestPlate)
	if res := e.read(t, "01A111AA"); res.Queued {
		t.Fatalf("queued behind the test QR: %+v", res)
	}
	e.screen(t, DisplayPaymentRequired, "01A111AA")
}

func TestPaidAndFreeScreensAreShort(t *testing.T) {
	d := NewDisplayService(nil, nil)
	for _, st := range []string{DisplayPaid, DisplayFree} {
		if got := d.idleAfter(st); got <= 0 || got > 5*time.Second {
			t.Fatalf("%s stays %v, want at most 5s", st, got)
		}
	}
}

// A paid car seen again while driving out (the next car's QR already up) must
// not be queued: its turn would reopen the barrier for the car in front.
func TestExitQueuePaidCarSeenAgainIsNotQueued(t *testing.T) {
	e := newExitEnv(t)
	e.parked(t, "01A111AA", 2*time.Hour)
	e.parked(t, "01B222BB", 2*time.Hour)

	e.read(t, "01A111AA")
	stA := e.screen(t, DisplayPaymentRequired, "01A111AA")
	e.read(t, "01B222BB")
	e.mockPay(t, stA)
	stB := e.screen(t, DisplayPaymentRequired, "01B222BB")

	e.anpr.recentEvents = map[string]time.Time{} // past the 12 s debounce
	if res := e.read(t, "01A111AA"); res.Queued || !res.Ignored {
		t.Fatalf("A seen again: %+v", res)
	}
	e.mockPay(t, stB)
	e.screen(t, DisplayPaid, "01B222BB")
	e.stays(t, DisplayPaid, "01B222BB")
}

// Car in front misread (NO_SESSION), the car behind got the QR, the cashier
// takes money from the front car (barrier held), the operator opens the
// barrier by hand: the paid car leaves, the QR of the car behind stays.
func TestExitQueueManualOpenAfterHeldPaymentKeepsQR(t *testing.T) {
	e := newExitEnv(t)
	b := e.parked(t, "01B222BB", 2*time.Hour)
	e.parked(t, "01A111AA", 2*time.Hour)

	e.read(t, "01B222XY") // misread of B, too far off to be matched to it
	e.screen(t, DisplayNoSession, "01B222XY")
	e.read(t, "01A111AA")
	e.screen(t, DisplayPaymentRequired, "01A111AA")

	if _, err := e.pay.CompleteSessionPayment(b.ID, CompletePaymentInput{Amount: 10000, Method: domain.PaymentCash, OperatorName: "op"}); err != nil {
		t.Fatal(err)
	}
	if err := e.barriers.OpenByOperator(e.barrier.ID, "test"); err != nil {
		t.Fatal(err)
	}
	e.stays(t, DisplayPaymentRequired, "01A111AA")

	// A later manual open (A let through) works as usual again.
	if err := e.barriers.OpenByOperator(e.barrier.ID, "test"); err != nil {
		t.Fatal(err)
	}
	e.screen(t, DisplayIdle, "")
}

// The queue head handled by its own live read: the car behind it follows.
func TestExitQueueHeadReadLiveNextFollows(t *testing.T) {
	e := newExitEnv(t)
	e.parked(t, "01C333CC", 5*time.Minute)
	e.parked(t, "01B222BB", 2*time.Hour)
	el := e.anpr.exitLaneFor(e.cam.ID)
	el.queue = []queuedExit{
		{plate: "01C333CC", readAt: time.Now(), hadActive: true},
		{plate: "01B222BB", readAt: time.Now(), hadActive: true},
	}

	if res := e.read(t, "01C333CC"); res.Queued {
		t.Fatalf("head read live was queued: %+v", res)
	}
	e.screen(t, DisplayFree, "01C333CC")
	e.screen(t, DisplayPaymentRequired, "01B222BB")
}

// B pays at the cashier while A's QR is up (barrier held), then drives up
// within the reopen guard: B is queued, not ignored, and let out after A.
func TestExitQueueHeldPaymentCarLetOutAfterFrontCar(t *testing.T) {
	e := newExitEnv(t)
	e.parked(t, "01A111AA", 2*time.Hour)
	b := e.parked(t, "01B222BB", 2*time.Hour)

	e.read(t, "01A111AA")
	stA := e.screen(t, DisplayPaymentRequired, "01A111AA")
	if _, err := e.pay.CompleteSessionPayment(b.ID, CompletePaymentInput{Amount: 10000, Method: domain.PaymentCash, OperatorName: "op"}); err != nil {
		t.Fatal(err)
	}
	if res := e.read(t, "01B222BB"); !res.Queued {
		t.Fatalf("paid B was not queued: %+v", res)
	}
	e.mockPay(t, stA)
	e.screen(t, DisplayPaid, "01A111AA")
	e.screen(t, DisplayPaid, "01B222BB")
	if br, _ := e.repos.Barrier.GetByID(e.barrier.ID); br.Status != domain.BarrierOpen {
		t.Fatalf("barrier %s after B's turn", br.Status)
	}
}

// Same car, lane already free when it arrives: let out, not "just left".
func TestHeldPaymentCarOnFreeLaneIsLetOut(t *testing.T) {
	e := newExitEnv(t)
	e.parked(t, "01A111AA", 2*time.Hour)
	b := e.parked(t, "01B222BB", 2*time.Hour)

	e.read(t, "01A111AA")
	e.screen(t, DisplayPaymentRequired, "01A111AA")
	if _, err := e.pay.CompleteSessionPayment(b.ID, CompletePaymentInput{Amount: 10000, Method: domain.PaymentCash, OperatorName: "op"}); err != nil {
		t.Fatal(err)
	}
	e.display.Set(e.cam, DisplayState{State: DisplayIdle}) // A's screen timed out, A gone
	if res := e.read(t, "01B222BB"); res.Ignored || !res.BarrierOpened {
		t.Fatalf("held-payment car on a free lane: %+v", res)
	}
	e.screen(t, DisplayPaid, "01B222BB")
}

// A's QR screen ended while A still stood at the barrier and B's QR took over
// the monitor. A pays its QR: A is let out, B gets its own QR back and the
// barrier is not opened a second time for B.
func TestExitQueueFrontCarPaysAfterItsScreenEnded(t *testing.T) {
	end := map[string]func(*exitEnv){
		"timeout": func(e *exitEnv) { e.display.Set(e.cam, DisplayState{State: DisplayIdle}) },
		"lane clear": func(e *exitEnv) {
			if _, err := e.anpr.LaneClear(e.cam.Code); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, endScreen := range end {
		for _, reread := range []bool{false, true} {
			t.Run(name, func(t *testing.T) {
				e := newExitEnv(t)
				e.parked(t, "01A111AA", 2*time.Hour)
				b := e.parked(t, "01B222BB", 2*time.Hour)

				e.read(t, "01A111AA")
				stA := e.screen(t, DisplayPaymentRequired, "01A111AA")
				endScreen(e)
				e.read(t, "01B222BB")
				e.screen(t, DisplayPaymentRequired, "01B222BB")
				if reread { // A seen again: waits in the queue behind B
					e.anpr.recentEvents = map[string]time.Time{}
					if res := e.read(t, "01A111AA"); !res.Queued {
						t.Fatalf("A re-read: %+v", res)
					}
				}

				e.mockPay(t, stA)
				if br, _ := e.repos.Barrier.GetByID(e.barrier.ID); br.Status != domain.BarrierOpen {
					t.Fatalf("A paid, barrier %s", br.Status)
				}
				stB := e.screen(t, DisplayPaymentRequired, "01B222BB")
				if s, _ := e.repos.ParkingSession.GetByID(b.ID); s.Status == domain.SessionCompleted {
					t.Fatal("B let out unpaid")
				}
				e.mockPay(t, stB)
				e.screen(t, DisplayPaid, "01B222BB")
				e.stays(t, DisplayPaid, "01B222BB")
			})
		}
	}
}

// The operator let A out unpaid: A's late payment must not open the barrier
// for B, which stands there now.
func TestExitQueueLatePaymentAfterManualOpenKeepsBarrierClosed(t *testing.T) {
	e := newExitEnv(t)
	e.parked(t, "01A111AA", 2*time.Hour)
	e.parked(t, "01B222BB", 2*time.Hour)

	e.read(t, "01A111AA")
	stA := e.screen(t, DisplayPaymentRequired, "01A111AA")
	if err := e.barriers.OpenByOperator(e.barrier.ID, "test"); err != nil {
		t.Fatal(err)
	}
	e.read(t, "01B222BB")
	e.screen(t, DisplayPaymentRequired, "01B222BB")
	if err := e.repos.Barrier.UpdateStatus(e.barrier.ID, domain.BarrierClosed); err != nil {
		t.Fatal(err)
	}

	e.mockPay(t, stA)
	e.stays(t, DisplayPaymentRequired, "01B222BB")
	if br, _ := e.repos.Barrier.GetByID(e.barrier.ID); br.Status == domain.BarrierOpen {
		t.Fatal("barrier opened for unpaid B")
	}
}

func (e *exitEnv) barrierStatus(t *testing.T) domain.BarrierStatus {
	t.Helper()
	b, err := e.repos.Barrier.GetByID(e.barrier.ID)
	if err != nil {
		t.Fatal(err)
	}
	return b.Status
}

// The QR screen timeout does not mean the car left: a free car waiting behind
// must not open the barrier for the unpaid one.
func TestExitQueuePaymentTimeoutKeepsLaneHeld(t *testing.T) {
	e := newExitEnv(t)
	e.display.SetPaymentTimeout(40 * time.Millisecond)
	e.parked(t, "01A111AA", 2*time.Hour)
	e.parked(t, "01C333CC", 5*time.Minute)

	e.read(t, "01A111AA")
	stA := e.screen(t, DisplayPaymentRequired, "01A111AA")
	e.read(t, "01C333CC") // queued
	e.stays(t, DisplayPaymentRequired, "01A111AA")
	if e.barrierStatus(t) == domain.BarrierOpen {
		t.Fatal("barrier opened for unpaid A")
	}

	e.mockPay(t, stA)
	e.screen(t, DisplayPaid, "01A111AA")
	e.screen(t, DisplayFree, "01C333CC")
}

// B pays at the cashier while still parked and A's QR is up. The operator
// opens the barrier for A: A's screen goes, the queue moves on, and B is let
// out when it drives up (not ignored as "just left").
func TestExitQueueManualOpenIgnoresPaidCarStillParked(t *testing.T) {
	e := newExitEnv(t)
	e.parked(t, "01A111AA", 2*time.Hour)
	b := e.parked(t, "01B222BB", 2*time.Hour)
	e.parked(t, "01D444DD", 2*time.Hour)

	e.read(t, "01A111AA")
	e.screen(t, DisplayPaymentRequired, "01A111AA")
	e.read(t, "01D444DD") // queued
	if _, err := e.pay.CompleteSessionPayment(b.ID, CompletePaymentInput{Amount: 10000, Method: domain.PaymentCash, OperatorName: "op"}); err != nil {
		t.Fatal(err)
	}
	if err := e.barriers.OpenByOperator(e.barrier.ID, "test"); err != nil {
		t.Fatal(err)
	}
	stD := e.screen(t, DisplayPaymentRequired, "01D444DD")

	if res := e.read(t, "01B222BB"); !res.Queued {
		t.Fatalf("paid B was not queued: %+v", res)
	}
	e.mockPay(t, stD)
	e.screen(t, DisplayPaid, "01B222BB")
}

// A misread of the car in front is not a car of its own.
func TestExitQueueMisreadOfFrontCarIsNotQueued(t *testing.T) {
	e := newExitEnv(t)
	e.parked(t, "01A111AA", 2*time.Hour)
	e.read(t, "01A111AA")
	stA := e.screen(t, DisplayPaymentRequired, "01A111AA")

	for _, misread := range []string{"01A111AB", "01A11AA", "1A1111AA"} {
		if res := e.read(t, misread); res.Queued || !res.Ignored {
			t.Fatalf("misread %s: %+v", misread, res)
		}
	}
	e.mockPay(t, stA)
	e.screen(t, DisplayPaid, "01A111AA")
	e.stays(t, DisplayPaid, "01A111AA")
}

// Real cars whose plate looks like the one in front (fleet cars) are queued:
// one still has its session, the other paid at the cashier a while ago.
func TestExitQueueSimilarPlateOfRealCarIsQueued(t *testing.T) {
	e := newExitEnv(t)
	e.parked(t, "01A111AA", 2*time.Hour)
	e.parked(t, "01A112AA", 2*time.Hour)
	paid := e.parked(t, "01A113AA", 2*time.Hour)
	left := time.Now().Add(-5 * time.Minute)
	paid.Status, paid.ExitTime = domain.SessionCompleted, &left
	if err := e.repos.ParkingSession.Update(paid); err != nil {
		t.Fatal(err)
	}

	e.read(t, "01A111AA")
	e.screen(t, DisplayPaymentRequired, "01A111AA")
	for _, plate := range []string{"01A112AA", "01A113AA"} {
		if res := e.read(t, plate); !res.Queued {
			t.Fatalf("%s was not queued: %+v", plate, res)
		}
	}
}

// flakySessions fails the first n calls of Update / FindActiveByPlate for one plate.
type flakySessions struct {
	repository.ParkingSessionRepository
	mu              sync.Mutex
	plate           string
	updates, lookup int
}

var errFlaky = errors.New("db down")

func (f *flakySessions) fail(plate string, n *int) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if plate != f.plate || *n <= 0 {
		return false
	}
	*n--
	return true
}

func (f *flakySessions) Update(s *domain.ParkingSession) error {
	if f.fail(s.PlateNumber, &f.updates) {
		return errFlaky
	}
	return f.ParkingSessionRepository.Update(s)
}

func (f *flakySessions) UpdateIfActive(s *domain.ParkingSession) (bool, error) {
	if f.fail(s.PlateNumber, &f.updates) {
		return false, errFlaky
	}
	return f.ParkingSessionRepository.UpdateIfActive(s)
}

func (f *flakySessions) FindActiveByPlate(plate string) (*domain.ParkingSession, error) {
	if f.fail(plate, &f.lookup) {
		return nil, errFlaky
	}
	return f.ParkingSessionRepository.FindActiveByPlate(plate)
}

// queuedBehindPaying: A pays with C (free) and D waiting; C's DB calls fail.
func (e *exitEnv) queuedBehindPaying(t *testing.T, updates, lookup int) {
	t.Helper()
	flaky := &flakySessions{ParkingSessionRepository: e.repos.ParkingSession, plate: "01C333CC"}
	e.repos.ParkingSession = flaky
	e.parked(t, "01A111AA", 2*time.Hour)
	e.parked(t, "01C333CC", 5*time.Minute)
	e.parked(t, "01D444DD", 2*time.Hour)
	e.read(t, "01A111AA")
	stA := e.screen(t, DisplayPaymentRequired, "01A111AA")
	e.read(t, "01C333CC")
	e.read(t, "01D444DD")
	flaky.mu.Lock()
	flaky.updates, flaky.lookup = updates, lookup
	flaky.mu.Unlock()
	e.mockPay(t, stA)
}

// A queued car whose turn fails on the database keeps its place.
func TestExitQueueErrorKeepsCarAtFront(t *testing.T) {
	for name, n := range map[string][2]int{"save": {2, 0}, "lookup": {0, 2}} {
		t.Run(name, func(t *testing.T) {
			e := newExitEnv(t)
			e.queuedBehindPaying(t, n[0], n[1])
			e.screen(t, DisplayFree, "01C333CC")
			e.screen(t, DisplayPaymentRequired, "01D444DD")
		})
	}
}

// Every try fails: the driver is sent to the operator and the free car behind
// doesn't open the barrier. A new read of the car starts over.
func TestExitQueueErrorGivesUpWithLaneHeld(t *testing.T) {
	e := newExitEnv(t)
	e.anpr.queueNextWait = 5 * time.Millisecond
	e.queuedBehindPaying(t, exitQueueRetries+1, 0)
	e.screen(t, DisplayError, "01C333CC")
	e.stays(t, DisplayError, "01C333CC")

	e.anpr.recentEvents = map[string]time.Time{}
	e.read(t, "01C333CC")
	e.screen(t, DisplayPaymentRequired, "01D444DD")
}

// A camera that never reports a clear lane: the fallback moves the queue on,
// and renewing the expired QR does not start it again.
func TestExitQueueUnpaidHoldFallback(t *testing.T) {
	e := newExitEnv(t)
	e.display.SetPaymentTimeout(time.Millisecond)
	e.display.unpaidHold = 300 * time.Millisecond
	e.parked(t, "01A111AA", 2*time.Hour)
	e.parked(t, "01B222BB", 2*time.Hour)
	start := time.Now()
	e.read(t, "01A111AA")
	stA := e.screen(t, DisplayPaymentRequired, "01A111AA")
	e.read(t, "01B222BB") // queued

	time.Sleep(150 * time.Millisecond)
	old, _ := e.repos.PaymentRequest.GetByID(*stA.PaymentRequestID)
	if _, err := e.repos.PaymentRequest.MarkStatus(old.ID, domain.PaymentRequestPending, domain.PaymentRequestExpired); err != nil {
		t.Fatal(err)
	}
	e.qr.(*qrPaymentService).reissueIfDisplayed(old)
	if now := e.display.Get(e.cam); now.PlateNumber != "01A111AA" || *now.PaymentRequestID == old.ID {
		t.Fatalf("A's QR was not renewed: %+v", now)
	}
	e.display.mu.Lock()
	since := e.display.states[e.cam.ID].heldSince
	e.display.mu.Unlock()
	if since.Sub(start) > 140*time.Millisecond {
		t.Fatal("renewing the QR restarted the hold")
	}
	e.screen(t, DisplayPaymentRequired, "01B222BB")
}

// The unpaid car's error screen (QR could not be renewed, wrong sum) holds the
// lane like its QR; the error after a payment stays short.
func TestUnpaidErrorScreenHoldsLane(t *testing.T) {
	e := newExitEnv(t)
	e.parked(t, "01A111AA", 2*time.Hour)
	e.read(t, "01A111AA")
	st := e.screen(t, DisplayPaymentRequired, "01A111AA")
	pr, _ := e.repos.PaymentRequest.GetByID(*st.PaymentRequestID)
	e.qr.(*qrPaymentService).showError(pr, "xato")
	if got := e.display.Get(e.cam); got.State != DisplayError || !got.unpaid || got.heldSince.IsZero() {
		t.Fatalf("error screen of an unpaid car: %+v", got)
	}
	// An old bill checked later, the car long gone: the lane is not held.
	e.display.Set(e.cam, DisplayState{State: DisplayIdle})
	e.qr.(*qrPaymentService).showError(pr, "xato")
	if got := e.display.Get(e.cam); got.State != DisplayError || got.unpaid {
		t.Fatalf("error screen on an empty lane: %+v", got)
	}
	e.display.Set(e.cam, DisplayState{State: DisplayError, PlateNumber: "01A111AA"})
	if got := e.display.Get(e.cam); !got.heldSince.IsZero() {
		t.Fatal("a paid car's error screen must keep its short timer")
	}
}

// A's own screen ended while it stood there, B's QR is up, A pays cash: the
// operator lets A out by hand and B keeps its QR.
func TestExitQueueManualOpenLetsOutFrontCarPaidInCash(t *testing.T) {
	e := newExitEnv(t)
	a := e.parked(t, "01A111AA", 2*time.Hour)
	e.parked(t, "01B222BB", 2*time.Hour)
	e.read(t, "01A111AA")
	e.screen(t, DisplayPaymentRequired, "01A111AA")
	if _, err := e.anpr.LaneClear(e.cam.Code); err != nil {
		t.Fatal(err)
	}
	e.read(t, "01B222BB")
	e.screen(t, DisplayPaymentRequired, "01B222BB")
	if _, err := e.pay.CompleteSessionPayment(a.ID, CompletePaymentInput{Amount: 10000, Method: domain.PaymentCash, OperatorName: "op"}); err != nil {
		t.Fatal(err)
	}
	if err := e.barriers.OpenByOperator(e.barrier.ID, "test"); err != nil {
		t.Fatal(err)
	}
	e.stays(t, DisplayPaymentRequired, "01B222BB")
}

func TestSimilarPlates(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"01A111AA", "01A111AB", true},
		{"01A111AA", "A111AA", true},    // region lost
		{"01A111AA", "01A1111AA", true}, // extra character
		{"01A111AA", "01A222AA", false},
		{"01A111AA", "01B222BB", false},
		{"01A111AA", "?", false},
	} {
		if got := similarPlates(c.a, c.b); got != c.want {
			t.Errorf("similarPlates(%s, %s) = %v", c.a, c.b, got)
		}
	}
}

// The operator lets a car out by hand while its failed turn waits for a retry:
// the retry must not open the barrier again for the car behind.
func TestExitQueueManualOpenDuringRetryDropsCar(t *testing.T) {
	e := newExitEnv(t)
	e.anpr.queueNextWait = 150 * time.Millisecond
	e.queuedBehindPaying(t, 1, 0)
	e.waitFailed(t, "01C333CC")
	if err := e.barriers.OpenByOperator(e.barrier.ID, "test"); err != nil {
		t.Fatal(err)
	}
	e.screen(t, DisplayPaymentRequired, "01D444DD")
	if s, err := e.repos.ParkingSession.FindActiveByPlate("01C333CC"); err != nil || s == nil {
		t.Fatal("C got another turn")
	}
}

// Same, but the cashier takes its money and that opens the barrier.
func TestExitQueuePaymentDuringRetryOpensOnce(t *testing.T) {
	e := newExitEnv(t)
	e.anpr.queueNextWait = 150 * time.Millisecond
	e.queuedBehindPaying(t, 1, 0)
	e.waitFailed(t, "01C333CC")
	c, _ := e.repos.ParkingSession.FindActiveByPlate("01C333CC")
	if _, err := e.pay.CompleteSessionPayment(c.ID, CompletePaymentInput{Amount: 1000, Method: domain.PaymentCash, OperatorName: "op"}); err != nil {
		t.Fatal(err)
	}
	if err := e.repos.Barrier.UpdateStatus(e.barrier.ID, domain.BarrierClosed); err != nil {
		t.Fatal(err)
	}
	e.screen(t, DisplayPaymentRequired, "01D444DD")
	if e.barrierStatus(t) == domain.BarrierOpen {
		t.Fatal("barrier opened a second time, for unpaid D")
	}
}

// waitFailed waits until plate is back at the front after a failed turn.
func (e *exitEnv) waitFailed(t *testing.T, plate string) {
	t.Helper()
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(2 * time.Millisecond) {
		e.anpr.queueMu.Lock()
		q := e.anpr.exitLanes[e.cam.ID].queue
		ok := len(q) > 0 && q[0].plate == plate && q[0].failed > 0
		e.anpr.queueMu.Unlock()
		if ok {
			return
		}
	}
	t.Fatalf("%s has no failed turn", plate)
}

// After the last retry the car pays in cash: its error screen goes and the
// next car follows.
func TestExitQueueCashAfterGivingUpFreesLane(t *testing.T) {
	e := newExitEnv(t)
	e.anpr.queueNextWait = 5 * time.Millisecond
	e.queuedBehindPaying(t, exitQueueRetries+1, 0)
	e.screen(t, DisplayError, "01C333CC")
	c, _ := e.repos.ParkingSession.FindActiveByPlate("01C333CC")
	if _, err := e.pay.CompleteSessionPayment(c.ID, CompletePaymentInput{Amount: 1000, Method: domain.PaymentCash, OperatorName: "op"}); err != nil {
		t.Fatal(err)
	}
	e.screen(t, DisplayPaymentRequired, "01D444DD")
}

// A car with a held payment is real even if its plate looks like the one in front.
func TestExitQueueSimilarPlateWithHeldPaymentIsQueued(t *testing.T) {
	e := newExitEnv(t)
	e.parked(t, "01A111AA", 2*time.Hour)
	b := e.parked(t, "01A112AA", 2*time.Hour)
	e.read(t, "01A111AA")
	e.screen(t, DisplayPaymentRequired, "01A111AA")
	if _, err := e.pay.CompleteSessionPayment(b.ID, CompletePaymentInput{Amount: 10000, Method: domain.PaymentCash, OperatorName: "op"}); err != nil {
		t.Fatal(err)
	}
	if res := e.read(t, "01A112AA"); !res.Queued {
		t.Fatalf("paid car dropped as a misread: %+v", res)
	}
}

// Paid while queued, then waited longer than the exit grace: still let out.
func TestExitQueuePaidCarOutwaitsGrace(t *testing.T) {
	e := newExitEnv(t)
	b := e.parked(t, "01B222BB", 2*time.Hour)
	paidAt := time.Now().Add(-19 * time.Minute)
	b.Status, b.ExitTime, b.UpdatedAt = domain.SessionCompleted, &paidAt, paidAt
	if err := e.repos.ParkingSession.Update(b); err != nil {
		t.Fatal(err)
	}
	if err := e.db.Model(b).UpdateColumn("updated_at", paidAt).Error; err != nil {
		t.Fatal(err)
	}
	el := e.anpr.exitLaneFor(e.cam.ID)
	el.queue = []queuedExit{{plate: "01B222BB", readAt: time.Now().Add(-20 * time.Minute), hadActive: true}}
	e.anpr.scheduleDrain(e.cam.ID, 0)
	e.screen(t, DisplayPaid, "01B222BB")
}

// A live read that fails on the database is not resent by capture-service.
func TestExitLiveReadErrorIsRetried(t *testing.T) {
	e := newExitEnv(t)
	e.parked(t, "01C333CC", 5*time.Minute)
	e.repos.ParkingSession = &flakySessions{ParkingSessionRepository: e.repos.ParkingSession, plate: "01C333CC", updates: 1}
	if _, err := e.anpr.ProcessEvent(&ANPREventRequest{PlateNumber: "01C333CC", CameraID: e.cam.Code, Confidence: 95}); err == nil {
		t.Fatal("want the database error")
	}
	e.screen(t, DisplayFree, "01C333CC")
}

// breakBarrier makes every open command fail (a relay without an address);
// fixBarrier repairs it.
func (e *exitEnv) breakBarrier(t *testing.T) { e.setControl(t, domain.BarrierControlHTTPRelay) }
func (e *exitEnv) fixBarrier(t *testing.T)   { e.setControl(t, domain.BarrierControlNone) }

func (e *exitEnv) setControl(t *testing.T, c domain.BarrierControlType) {
	t.Helper()
	if err := e.db.Model(&domain.Barrier{}).Where("id = ?", e.barrier.ID).Update("control_type", c).Error; err != nil {
		t.Fatal(err)
	}
}

// stuckCars: a car that owes nothing is read at the exit, the barrier fails.
var stuckCars = map[string]func(*testing.T, *exitEnv){
	"free": func(t *testing.T, e *exitEnv) { e.parked(t, "01C333CC", 5*time.Minute) },
	"prepaid": func(t *testing.T, e *exitEnv) {
		s := e.parked(t, "01C333CC", 2*time.Hour)
		paidAt := time.Now().Add(-5 * time.Minute)
		s.Status, s.ExitTime, s.FinalFee = domain.SessionCompleted, &paidAt, 10000
		if err := e.repos.ParkingSession.Update(s); err != nil {
			t.Fatal(err)
		}
	},
}

// The barrier fails for a car that owes nothing. It is still there: the next
// car waits, or its payment would let the first one out.
func TestExitBarrierFailureHoldsLane(t *testing.T) {
	for name, park := range stuckCars {
		t.Run(name, func(t *testing.T) {
			e := newExitEnv(t)
			park(t, e)
			b := e.parked(t, "01B222BB", 2*time.Hour)
			e.breakBarrier(t)

			if res := e.read(t, "01C333CC"); res.BarrierOpened || res.BarrierError == "" {
				t.Fatalf("barrier failure not reported: %+v", res)
			}
			e.screen(t, DisplayError, "01C333CC")
			if res := e.read(t, "01B222BB"); !res.Queued {
				t.Fatalf("car behind a stuck one was not queued: %+v", res)
			}
			e.stays(t, DisplayError, "01C333CC")
			if !e.display.Get(e.cam).stuck {
				t.Fatal("the error screen ends after 45 s with the car still there")
			}

			e.fixBarrier(t)
			if err := e.barriers.OpenByOperator(e.barrier.ID, "test"); err != nil {
				t.Fatal(err)
			}
			e.screen(t, DisplayPaymentRequired, "01B222BB")
			if s, _ := e.repos.ParkingSession.GetByID(b.ID); s.Status == domain.SessionCompleted {
				t.Fatal("B let out unpaid")
			}
			if e.display.HasHeldPayment(e.cam, "01C333CC") {
				t.Fatal("C was let out but is still marked as waiting")
			}
		})
	}
}

// Read again after the repair: the barrier is tried again, although the
// session was closed seconds ago.
func TestExitBarrierFailureRetriedOnNextRead(t *testing.T) {
	for name, park := range stuckCars {
		t.Run(name, func(t *testing.T) {
			e := newExitEnv(t)
			park(t, e)
			e.breakBarrier(t)
			e.read(t, "01C333CC")
			e.fixBarrier(t)
			e.anpr.recentEvents = map[string]time.Time{}
			if res := e.read(t, "01C333CC"); res.Ignored || !res.BarrierOpened {
				t.Fatalf("second read of the stuck car: %+v", res)
			}
			e.screen(t, DisplayPaid, "01C333CC")
			if e.display.HasHeldPayment(e.cam, "01C333CC") {
				t.Fatal("C was let out but is still marked as waiting")
			}
		})
	}
}

// The same when the barrier fails after the driver paid the QR.
func TestExitBarrierFailureAfterPaymentHoldsLane(t *testing.T) {
	e := newExitEnv(t)
	e.parked(t, "01A111AA", 2*time.Hour)
	e.read(t, "01A111AA")
	st := e.screen(t, DisplayPaymentRequired, "01A111AA")
	e.breakBarrier(t)
	e.mockPay(t, st)
	if st := e.screen(t, DisplayError, "01A111AA"); !st.stuck {
		t.Fatal("the error screen ends after 45 s with the car still there")
	}
	e.fixBarrier(t)
	e.anpr.recentEvents = map[string]time.Time{}
	if res := e.read(t, "01A111AA"); res.Ignored || !res.BarrierOpened {
		t.Fatalf("second read of the stuck car: %+v", res)
	}
}

// A's car left the lane before it was paid for at the cashier: a barrier
// failure then must not hold the empty lane.
func TestExitBarrierFailureOfAbsentCarIsShort(t *testing.T) {
	e := newExitEnv(t)
	a := e.parked(t, "01A111AA", 2*time.Hour)
	e.read(t, "01A111AA")
	e.screen(t, DisplayPaymentRequired, "01A111AA")
	if _, err := e.anpr.LaneClear(e.cam.Code); err != nil {
		t.Fatal(err)
	}
	e.breakBarrier(t)
	if _, err := e.pay.CompleteSessionPayment(a.ID, CompletePaymentInput{Amount: 10000, Method: domain.PaymentCash, OperatorName: "op"}); err != nil {
		t.Fatal(err)
	}
	if st := e.screen(t, DisplayError, "01A111AA"); st.stuck {
		t.Fatal("an empty lane is held")
	}
}

// A stands in front of the stuck C and pays its old QR: A leaves, C must still
// get its turn.
func TestExitStuckCarReturnsAfterFrontCarPays(t *testing.T) {
	e := newExitEnv(t)
	e.parked(t, "01A111AA", 2*time.Hour)
	e.parked(t, "01C333CC", 5*time.Minute)
	e.read(t, "01A111AA")
	stA := e.screen(t, DisplayPaymentRequired, "01A111AA")
	e.display.Set(e.cam, DisplayState{State: DisplayIdle}) // fallback ended A's screen
	e.breakBarrier(t)
	e.read(t, "01C333CC")
	e.screen(t, DisplayError, "01C333CC")
	e.fixBarrier(t)
	e.mockPay(t, stA)
	e.screen(t, DisplayPaid, "01C333CC")
}

// The stuck car rolled past the camera and the next car's QR is up: a manual
// open lets the stuck car out and keeps that QR.
func TestExitManualOpenForStuckCarKeepsNextQR(t *testing.T) {
	e := newExitEnv(t)
	e.parked(t, "01C333CC", 5*time.Minute)
	e.parked(t, "01B222BB", 2*time.Hour)
	e.breakBarrier(t)
	e.read(t, "01C333CC")
	if _, err := e.anpr.LaneClear(e.cam.Code); err != nil {
		t.Fatal(err)
	}
	e.read(t, "01B222BB")
	e.screen(t, DisplayPaymentRequired, "01B222BB")
	e.fixBarrier(t)
	if err := e.barriers.OpenByOperator(e.barrier.ID, "test"); err != nil {
		t.Fatal(err)
	}
	e.stays(t, DisplayPaymentRequired, "01B222BB")
}

// A's QR screen ended with A still at the barrier. A pays that QR and the
// barrier fails: A keeps the lane, B (if its QR is up by now) waits again and
// its payment must not let A out.
func TestExitFrontCarPaysAndBarrierFails(t *testing.T) {
	for _, behind := range []bool{false, true} {
		e := newExitEnv(t)
		e.parked(t, "01A111AA", 2*time.Hour)
		b := e.parked(t, "01B222BB", 2*time.Hour)
		e.read(t, "01A111AA")
		stA := e.screen(t, DisplayPaymentRequired, "01A111AA")
		e.display.Set(e.cam, DisplayState{State: DisplayIdle})
		if behind {
			e.read(t, "01B222BB")
			e.screen(t, DisplayPaymentRequired, "01B222BB")
			e.anpr.recentEvents = map[string]time.Time{}
			e.read(t, "01A111AA") // A also waits in the queue
		}
		e.breakBarrier(t)
		e.mockPay(t, stA)
		if st := e.screen(t, DisplayError, "01A111AA"); !st.stuck {
			t.Fatalf("behind=%v: A does not keep the lane", behind)
		}
		e.fixBarrier(t)
		if !behind {
			continue
		}
		if err := e.barriers.OpenByOperator(e.barrier.ID, "test"); err != nil {
			t.Fatal(err)
		}
		e.screen(t, DisplayPaymentRequired, "01B222BB")
		if err := e.repos.Barrier.UpdateStatus(e.barrier.ID, domain.BarrierClosed); err != nil {
			t.Fatal(err)
		}
		e.stays(t, DisplayPaymentRequired, "01B222BB") // no second turn for A
		if e.barrierStatus(t) == domain.BarrierOpen {
			t.Fatal("barrier opened for unpaid B")
		}
		if s, _ := e.repos.ParkingSession.GetByID(b.ID); s.Status == domain.SessionCompleted {
			t.Fatal("B let out unpaid")
		}
	}
}

// slowBarrier runs during once an open command is on its way, then fails it.
type slowBarrier struct {
	BarrierService
	during func()
}

func (b *slowBarrier) OpenForLane(uuid.UUID, domain.DirectionType, *uuid.UUID, string) error {
	b.during()
	return errors.New("timeout")
}

// A drove away and is paid for at the cashier. Its barrier command fails late:
// the car that took the lane meanwhile keeps its screen.
func TestExitLateBarrierFailureKeepsOtherCarsScreen(t *testing.T) {
	e := newExitEnv(t)
	a := e.parked(t, "01A111AA", 2*time.Hour)
	e.parked(t, "01B222BB", 2*time.Hour)
	e.read(t, "01A111AA")
	e.screen(t, DisplayPaymentRequired, "01A111AA")
	if _, err := e.anpr.LaneClear(e.cam.Code); err != nil {
		t.Fatal(err)
	}
	e.pay.(*paymentService).barrierSvc = &slowBarrier{BarrierService: e.barriers, during: func() { e.read(t, "01B222BB") }}
	if _, err := e.pay.CompleteSessionPayment(a.ID, CompletePaymentInput{Amount: 10000, Method: domain.PaymentCash, OperatorName: "op"}); err != nil {
		t.Fatal(err)
	}
	e.stays(t, DisplayPaymentRequired, "01B222BB")
}

// The exit grace runs out while the car waits for a broken barrier.
func TestExitStuckCarOutlastsGrace(t *testing.T) {
	e := newExitEnv(t)
	e.anpr.cfg.ExitGraceMinutes = 0
	e.parked(t, "01C333CC", 5*time.Minute)
	e.breakBarrier(t)
	e.read(t, "01C333CC")
	e.fixBarrier(t)
	e.anpr.recentEvents = map[string]time.Time{}
	if res := e.read(t, "01C333CC"); !res.BarrierOpened {
		t.Fatalf("second read of the stuck car: %+v", res)
	}
}

// slowQR runs during() while the QR is being created, like a payment that
// arrives during the Munis call.
type slowQR struct {
	QRPaymentService
	during func()
}

func (q *slowQR) RequestForSession(s *domain.ParkingSession, camID *uuid.UUID) (*domain.PaymentRequest, error) {
	if q.during != nil {
		q.during()
		q.during = nil
	}
	return q.QRPaymentService.RequestForSession(s, camID)
}

// The cashier takes the money while the QR is being created and the car
// leaves: its QR must not appear and hold the lane for the cars behind.
func TestExitCashDuringQRCreationShowsNoQR(t *testing.T) {
	e := newExitEnv(t)
	a := e.parked(t, "01A111AA", 2*time.Hour)
	e.parked(t, "01B222BB", 3*time.Hour)
	e.anpr.qrSvc = &slowQR{QRPaymentService: e.qr, during: func() {
		if _, err := e.pay.CompleteSessionPayment(a.ID, CompletePaymentInput{Amount: 10000, Method: domain.PaymentCash}); err != nil {
			t.Error(err)
		}
	}}

	if res := e.read(t, "01A111AA"); res.RequiresPayment || res.PaymentRequest != nil {
		t.Fatalf("A already paid: %+v", res)
	}
	e.screen(t, DisplayPaid, "01A111AA")
	if pr, err := e.repos.PaymentRequest.GetPendingBySession(a.ID); err == nil && pr != nil {
		t.Fatalf("a QR is still payable for a closed session: %+v", pr)
	}

	if res := e.read(t, "01B222BB"); res.Queued {
		t.Fatalf("B waits behind a car that has left: %+v", res)
	}
	e.screen(t, DisplayPaymentRequired, "01B222BB")
}

// Same, but the barrier fails to open: the car is still at the barrier and
// keeps the lane, or the next car's payment would let it out instead.
func TestExitCashDuringQRCreationBarrierFails(t *testing.T) {
	e := newExitEnv(t)
	a := e.parked(t, "01A111AA", 2*time.Hour)
	e.parked(t, "01B222BB", 3*time.Hour)
	e.anpr.qrSvc = &slowQR{QRPaymentService: e.qr, during: func() {
		e.breakBarrier(t)
		if _, err := e.pay.CompleteSessionPayment(a.ID, CompletePaymentInput{Amount: 10000, Method: domain.PaymentCash}); err != nil {
			t.Error(err)
		}
	}}

	e.read(t, "01A111AA")
	if st := e.screen(t, DisplayError, "01A111AA"); !st.stuck {
		t.Fatalf("A does not hold the lane: %+v", st)
	}
	if res := e.read(t, "01B222BB"); !res.Queued {
		t.Fatalf("B must wait behind A: %+v", res)
	}
}

// The operator closes the session by hand during the call: nothing opened the
// barrier, so the car keeps the lane until the operator does.
func TestExitSessionClosedByHandDuringQRCreationHoldsLane(t *testing.T) {
	e := newExitEnv(t)
	a := e.parked(t, "01A111AA", 2*time.Hour)
	e.parked(t, "01B222BB", 3*time.Hour)
	e.anpr.qrSvc = &slowQR{QRPaymentService: e.qr, during: func() {
		if err := e.db.Model(&domain.ParkingSession{}).Where("id = ?", a.ID).Update("status", domain.SessionCompleted).Error; err != nil {
			t.Error(err)
		}
	}}

	e.read(t, "01A111AA")
	if st := e.display.Get(e.cam); st.QRPayload != "" || st.Message == "QR kod tayyorlanmoqda..." {
		t.Fatalf("A waits for a QR that will not come: %+v", st)
	}
	if res := e.read(t, "01B222BB"); !res.Queued {
		t.Fatalf("B must wait behind A: %+v", res)
	}
	if err := e.barriers.OpenByOperator(e.barrier.ID, "test"); err != nil {
		t.Fatal(err)
	}
	e.screen(t, DisplayPaymentRequired, "01B222BB")
}

// The operator lets the car out during the call: its QR must not come up.
func TestExitLaneClearDuringQRCreationShowsNoQR(t *testing.T) {
	e := newExitEnv(t)
	e.parked(t, "01A111AA", 2*time.Hour)
	e.anpr.qrSvc = &slowQR{QRPaymentService: e.qr, during: func() { e.display.ClearWaiting(e.cam) }}

	e.read(t, "01A111AA")
	if st := e.display.Get(e.cam); st.State != DisplayIdle {
		t.Fatalf("QR of a car that has left: %+v", st)
	}
}

// The car is read again while its QR expires: a renewal that fails in the poll
// loop meanwhile must not keep the new QR off the monitor.
func TestExitFailedRenewalDuringQRCreationKeepsNewQR(t *testing.T) {
	e := newExitEnv(t)
	e.parked(t, "01A111AA", 2*time.Hour)
	e.read(t, "01A111AA")
	old := *e.screen(t, DisplayPaymentRequired, "01A111AA").PaymentRequestID
	e.db.Model(&domain.PaymentRequest{}).Where("id = ?", old).Update("status", domain.PaymentRequestExpired)
	e.anpr.qrSvc = &slowQR{QRPaymentService: e.qr, during: func() {
		// What reissueIfDisplayed does when Munis fails.
		e.display.SetIf(e.cam, func(cur DisplayState) bool {
			return cur.PaymentRequestID != nil && *cur.PaymentRequestID == old
		}, DisplayState{State: DisplayError, PlateNumber: "01A111AA", unpaid: true})
	}}

	e.anpr.recentEvents = map[string]time.Time{}
	e.read(t, "01A111AA")
	if st := e.screen(t, DisplayPaymentRequired, "01A111AA"); *st.PaymentRequestID == old {
		t.Fatalf("expired QR on the monitor: %+v", st)
	}
}

// racingTariff runs during() between handleExit's read of the session and its
// save, like a payment that lands at that very moment.
type racingTariff struct {
	TariffService
	during func()
}

func (r *racingTariff) CalculateFee(tr *domain.Tariff, c *domain.Client, min int) FeeCalculationResult {
	if during := r.during; during != nil {
		r.during = nil
		during()
	}
	return r.TariffService.CalculateFee(tr, c, min)
}

// paidOnce checks the session stayed closed with one payment and no QR left.
func (e *exitEnv) paidOnce(t *testing.T, id uuid.UUID) {
	t.Helper()
	s, err := e.repos.ParkingSession.GetByID(id)
	if err != nil {
		t.Fatal(err)
	}
	if s.Status != domain.SessionCompleted || len(s.Payments) != 1 || s.FinalFee != s.Payments[0].Amount {
		t.Fatalf("session %s, fee %.0f, %d payments", s.Status, s.FinalFee, len(s.Payments))
	}
	if pr, err := e.repos.PaymentRequest.GetPendingBySession(id); err == nil && pr != nil {
		t.Fatalf("the driver is asked to pay again: %+v", pr)
	}
}

// The cashier takes the money while the exit camera's read is being handled:
// saving the read must not reopen the paid session.
func TestExitCashDuringReadIsNotChargedTwice(t *testing.T) {
	e := newExitEnv(t)
	a := e.parked(t, "01A111AA", 2*time.Hour)
	e.anpr.tariffSvc = &racingTariff{TariffService: e.anpr.tariffSvc, during: func() {
		if _, err := e.pay.CompleteSessionPayment(a.ID, CompletePaymentInput{Amount: 7000, Method: domain.PaymentCash}); err != nil {
			t.Error(err)
		}
	}}

	res := e.read(t, "01A111AA")
	e.paidOnce(t, a.ID)
	if res.RequiresPayment || !res.BarrierOpened {
		t.Fatalf("A has paid and stands at the barrier: %+v", res)
	}
	e.screen(t, DisplayPaid, "01A111AA")
}

// Same for a car that pays its QR while it is being read again.
func TestExitQRPaidDuringReadIsNotChargedTwice(t *testing.T) {
	e := newExitEnv(t)
	a := e.parked(t, "01A111AA", 2*time.Hour)
	e.read(t, "01A111AA")
	st := e.screen(t, DisplayPaymentRequired, "01A111AA")
	e.anpr.tariffSvc = &racingTariff{TariffService: e.anpr.tariffSvc, during: func() { e.mockPay(t, st) }}

	e.anpr.recentEvents = map[string]time.Time{}
	if res := e.read(t, "01A111AA"); res.RequiresPayment || res.BarrierOpened {
		t.Fatalf("A has paid and its payment opened the barrier: %+v", res)
	}
	e.paidOnce(t, a.ID)
	e.screen(t, DisplayPaid, "01A111AA")
}

// The payment's own open command is still running when the read finds the
// session closed: no second open (it could let the next car out), and the car
// keeps the lane until the result is known.
func TestExitReadDuringSlowPaymentOpenHoldsLane(t *testing.T) {
	e := newExitEnv(t)
	a := e.parked(t, "01A111AA", 2*time.Hour)
	e.parked(t, "01B222BB", 3*time.Hour)
	e.read(t, "01A111AA")
	e.screen(t, DisplayPaymentRequired, "01A111AA")

	opening, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	e.pay.(*paymentService).barrierSvc = &slowBarrier{BarrierService: e.barriers, during: func() { close(opening); <-release }}
	e.anpr.tariffSvc = &racingTariff{TariffService: e.anpr.tariffSvc, during: func() {
		go func() {
			defer close(done)
			_, _ = e.pay.CompleteSessionPayment(a.ID, CompletePaymentInput{Amount: 10000, Method: domain.PaymentCash})
		}()
		<-opening
	}}

	e.anpr.recentEvents = map[string]time.Time{}
	if res := e.read(t, "01A111AA"); res.RequiresPayment || res.BarrierOpened {
		t.Fatalf("the payment is opening the barrier: %+v", res)
	}
	if res := e.read(t, "01B222BB"); !res.Queued {
		t.Fatalf("B must wait behind A: %+v", res)
	}
	close(release)
	<-done
	if st := e.screen(t, DisplayError, "01A111AA"); !st.stuck {
		t.Fatalf("the barrier did not open, A is still there: %+v", st)
	}
	e.paidOnce(t, a.ID)
}

// Closed by hand with a fee due: the barrier waits for the operator.
func TestExitClosedByHandDuringReadHoldsLane(t *testing.T) {
	e := newExitEnv(t)
	a := e.parked(t, "01A111AA", 2*time.Hour)
	e.parked(t, "01B222BB", 3*time.Hour)
	sessions := NewSessionService(e.repos, e.anpr.tariffSvc, e.barriers, e.anpr.hub, e.display)
	e.anpr.tariffSvc = &racingTariff{TariffService: e.anpr.tariffSvc, during: func() {
		if err := sessions.ManualClose(a.ID, "test"); err != nil {
			t.Error(err)
		}
	}}

	if res := e.read(t, "01A111AA"); res.RequiresPayment || res.BarrierOpened {
		t.Fatalf("closed by hand, nothing paid: %+v", res)
	}
	if s, _ := e.repos.ParkingSession.GetByID(a.ID); s.Status != domain.SessionCompleted {
		t.Fatalf("session reopened: %s", s.Status)
	}
	if res := e.read(t, "01B222BB"); !res.Queued {
		t.Fatalf("B must wait behind A: %+v", res)
	}
	if err := e.barriers.OpenByOperator(e.barrier.ID, "test"); err != nil {
		t.Fatal(err)
	}
	e.screen(t, DisplayPaymentRequired, "01B222BB")
}
