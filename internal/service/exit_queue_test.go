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

type exitEnv struct {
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
	pay := NewPaymentService(repos, barrierSvc, display, hub)
	qr := NewQRPaymentService(cfg, repos, pay, display)
	anpr := NewANPRService(cfg, repos, NewTariffService(repos.Tariff), barrierSvc, qr, display, hub).(*anprService)
	anpr.queueNextWait = 30 * time.Millisecond
	barrierSvc.SetOperatorOpenListener(anpr.BarrierOpenedByOperator)
	return &exitEnv{repos: repos, anpr: anpr, qr: qr, pay: pay, display: display, cam: cam, barrier: barrier, barriers: barrierSvc}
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

// screen waits until the monitor shows state for plate.
func (e *exitEnv) screen(t *testing.T, state, plate string) DisplayState {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		st := e.display.Get(e.cam)
		if st.State == state && st.PlateNumber == plate {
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

	e.read(t, "01A111AB") // misread
	e.screen(t, DisplayNoSession, "01A111AB")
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

	e.read(t, "01B222BX") // misread of B
	e.screen(t, DisplayNoSession, "01B222BX")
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
