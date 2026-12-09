package service

import (
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/smart-parking/parking-backend/internal/domain"
	"gorm.io/gorm"
)

// Exit lane queue.
//
// capture-service sends one event per vehicle in view, so the car behind can
// be read while the car in front still stands at the barrier looking at its
// QR. capture-service then stays silent about that car for its dedup window
// (60 s, sliding while the car is in view), so a read must never be lost.
//
// One car at a time owns the exit monitor. While a known car blocks the lane
// (PAYMENT_REQUIRED, or ERROR after a payment), reads of other plates wait in
// a FIFO per exit camera. When the lane is released (payment → PAID, lane
// clear, manual barrier open; unpaidHoldMax is the fallback) the next car is
// handled as if just read:
// free → barrier opens, otherwise its own QR is shown.
const (
	exitQueueMax = 5
	// Longer than one car may hold the lane, or the cars behind it are lost.
	exitQueueMaxAge = 2 * unpaidHoldMax
	// How long the PAID / FREE screen of the car in front stays before the
	// next car's screen replaces it (anprService.queueNextWait).
	exitQueueNextWait = 3 * time.Second
	// A car whose turn failed (database error) is tried again this many times,
	// queueNextWait apart.
	exitQueueRetries = 10
)

type queuedExit struct {
	plate    string
	snapshot string
	readAt   time.Time
	// hadActive: the car had an open session when read, so it has not left
	// yet: its turn must not be skipped as a repeat (handleExit).
	hadActive bool
	failed    int // turns that ended with an error
}

type exitLane struct {
	// mu serialises "decide + handleExit" on the lane so a new read can't
	// jump ahead of the car being taken from the queue.
	mu sync.Mutex

	// guarded by anprService.queueMu
	queue  []queuedExit
	timer  *time.Timer
	fireAt time.Time // when timer fires; zero when none is pending
}

// Lock order: plate lock → exitLane.mu → anprService.queueMu → DisplayService.mu.
// The display hook (laneFreed) only takes queueMu and arms a timer.

func (s *anprService) exitLaneFor(camID uuid.UUID) *exitLane {
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	el, ok := s.exitLanes[camID]
	if !ok {
		el = &exitLane{}
		s.exitLanes[camID] = el
	}
	return el
}

// pruneLocked drops reads too old to still be at the gate. queueMu held.
func pruneLocked(el *exitLane, now time.Time) {
	kept := el.queue[:0]
	for _, q := range el.queue {
		if now.Sub(q.readAt) < exitQueueMaxAge {
			kept = append(kept, q)
		}
	}
	el.queue = kept
}

// enqueueIfBehind puts plate in the lane queue when another car owns the
// lane or others are already waiting. Caller holds el.mu. Returns the result
// to send back, or nil when the read should be handled now.
func (s *anprService) enqueueIfBehind(el *exitLane, cam *domain.Camera, plate, snapshot string) *ANPRProcessResult {
	// DB lookups first, outside queueMu.
	a, err := s.repos.ParkingSession.FindActiveByPlate(plate)
	hasActive := err == nil && a != nil
	// known: a real car of ours, not a misread. A failed lookup proves nothing.
	known := hasActive || lookupFailed(err)
	// Paid at the cashier while another car's QR was up: not let out yet, so
	// it waits like a car with an open session.
	if !hasActive && s.display.HasHeldPayment(cam, plate) {
		hasActive, known = true, true
	}
	// letOut: its session is already closed (paid / free / let out) and the
	// car owes nothing.
	letOut, justLeft, waitCycle := false, false, time.Duration(0)
	if !hasActive {
		window := max(time.Duration(s.cfg.ReopenGuardSeconds)*time.Second, time.Duration(s.cfg.ExitGraceMinutes)*time.Minute)
		r, err := s.repos.ParkingSession.FindRecentlyClosedByPlate(plate, time.Now().Add(-window))
		if err == nil && r != nil {
			known = true // paid before it drove up
			letOut = true
			justLeft = s.withinReopenGuard(r.ExitTime)
			// The arm is up for another car (this one was paid earlier, at
			// the cashier): its open now would do nothing.
			if started, left := s.laneOpenCycle(cam); left > 0 && !letOutBy(r, started) {
				waitCycle = left
			}
		}
		known = known || lookupFailed(err)
	}

	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	// Read the lane under queueMu: a release after this point runs its hook
	// (which takes queueMu) after our append, so it finds the car.
	blocker := s.display.BlockedBy(cam)
	if blocker == plate {
		return nil // the car in front read again: handle it as usual
	}
	held := s.display.HeldBy(cam) != ""
	pruneLocked(el, time.Now())

	camID := cam.ID
	res := &ANPRProcessResult{CameraID: &camID, Direction: domain.DirectionExit}
	// Let out moments ago and another car's QR is up: that car stands at the
	// barrier, so this read is of a car driving out in front of it. Opening
	// would let the QR car out unpaid; queued, its turn would do the same
	// later. (Paid longer ago — at the cashier — it is a car driving up now:
	// it waits its turn below.)
	if letOut && blocker != "" && justLeft {
		res.Ignored = true
		res.Message = fmt.Sprintf("Oldinda %s turibdi, shlagbaum qayta ochilmadi", blocker)
		return res
	}
	if letOut && blocker == "" && !held {
		// Only once: a queued read of it must not get a turn too.
		for i, q := range el.queue {
			if q.plate == plate {
				el.queue = append(el.queue[:i], el.queue[i+1:]...)
				break
			}
		}
		if waitCycle > 0 {
			// Its turn comes when the arm is down again.
			el.queue = append([]queuedExit{{plate: plate, snapshot: snapshot, readAt: time.Now()}}, el.queue...)
			log.Printf("[ANPR] %s: %s shlagbaum yopilishini kutmoqda\n", cam.Code, plate)
			s.armDrainLocked(cam.ID, el, waitCycle)
			res.Queued = true
			res.Message = "Navbatda: shlagbaum yopilishi kutilmoqda"
			return res
		}
		// Read again with nothing holding the lane: it is still at the
		// barrier (its open did nothing — 2026-12-09, the arm was up for the
		// car in front). It goes first, not behind the cars queued meanwhile.
		return nil
	}
	if blocker == "" && len(el.queue) == 0 {
		return nil
	}
	// The car in front misread: queued, it would get a turn of its own and the
	// monitor would show "entry not recorded" to the next driver.
	if blocker != "" && !known && similarPlates(plate, blocker) {
		log.Printf("[ANPR] %s: %s — oldinda turgan %s ning xato o'qilishi, navbatga qo'yilmadi\n", cam.Code, plate, blocker)
		res.Ignored = true
		res.Message = fmt.Sprintf("Oldinda turgan %s xato o'qilgan, signal e'tiborga olinmadi", blocker)
		return res
	}
	// The first waiting car read again while nothing holds the lane: it is
	// at the barrier now — don't make it wait for the timer.
	if blocker == "" && !held && el.queue[0].plate == plate {
		el.queue = el.queue[1:]
		return nil
	}

	res.Queued = true
	pos := -1
	for i, q := range el.queue {
		if q.plate == plate {
			pos = i
		}
	}
	switch {
	case pos >= 0:
		res.Message = fmt.Sprintf("Navbatda (%d-o'rin)", pos+1)
	case len(el.queue) >= exitQueueMax:
		log.Printf("[ANPR] %s: chiqish navbati to'la (%d), %s e'tiborga olinmadi\n", cam.Code, exitQueueMax, plate)
		res.Queued = false
		res.Ignored = true
		res.Message = "Chiqish navbati to'la, signal e'tiborga olinmadi"
	default:
		el.queue = append(el.queue, queuedExit{plate: plate, snapshot: snapshot, readAt: time.Now(), hadActive: hasActive})
		if blocker != "" {
			log.Printf("[ANPR] %s: %s navbatga qo'yildi — oldinda %s turibdi\n", cam.Code, plate, blocker)
			res.Message = fmt.Sprintf("Navbatda: oldinda %s turibdi", blocker)
		} else {
			log.Printf("[ANPR] %s: %s navbatga qo'yildi (%d-o'rin)\n", cam.Code, plate, len(el.queue))
			res.Message = fmt.Sprintf("Navbatda (%d-o'rin)", len(el.queue))
		}
	}
	if !held {
		s.armDrainLocked(cam.ID, el, s.queueNextWait)
	}
	return res
}

// armDrainLocked arms the lane's drain timer unless one fires sooner.
// queueMu held.
func (s *anprService) armDrainLocked(camID uuid.UUID, el *exitLane, delay time.Duration) {
	if len(el.queue) == 0 {
		return
	}
	at := time.Now().Add(delay)
	if el.timer != nil && !el.fireAt.IsZero() && !el.fireAt.After(at) {
		return
	}
	if el.timer != nil {
		el.timer.Stop()
	}
	el.fireAt = at
	el.timer = time.AfterFunc(delay, func() {
		s.queueMu.Lock()
		el.timer, el.fireAt = nil, time.Time{}
		s.queueMu.Unlock()
		s.drainLane(camID)
	})
}

// scheduleDrain arms the lane's drain timer (unless one fires sooner).
func (s *anprService) scheduleDrain(camID uuid.UUID, delay time.Duration) {
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	if el, ok := s.exitLanes[camID]; ok {
		s.armDrainLocked(camID, el, delay)
	}
}

// laneFreed is the DisplayService hook: the screen that held the lane ended.
// Runs while callers may hold locks: only queueMu and timers here.
func (s *anprService) laneFreed(cam domain.Camera, prev, next DisplayState) {
	// Paid and let out, or at the barrier with the lane its own: a second read
	// of it must not get a turn too, that would reopen the barrier for the car
	// behind.
	if next.State == DisplayPaid || next.stuck {
		s.queueMu.Lock()
		if el, ok := s.exitLanes[cam.ID]; ok {
			for i, q := range el.queue {
				if q.plate == next.PlateNumber {
					el.queue = append(el.queue[:i], el.queue[i+1:]...)
					break
				}
			}
		}
		s.queueMu.Unlock()
	}

	// A payment of another car replaced the screen of the car standing at the
	// barrier. That car is still there and capture-service won't read it
	// again: put it back at the front (its QR keeps its amount).
	if (next.State == DisplayPaid || next.State == DisplayFree || next.stuck) && prev.atBarrier() &&
		prev.PlateNumber != "" && prev.PlateNumber != next.PlateNumber {
		s.queueMu.Lock()
		el, ok := s.exitLanes[cam.ID]
		if !ok {
			el = &exitLane{}
			s.exitLanes[cam.ID] = el
		}
		dup := false
		for _, q := range el.queue {
			dup = dup || q.plate == prev.PlateNumber
		}
		if !dup {
			el.queue = append([]queuedExit{{plate: prev.PlateNumber, readAt: time.Now(), hadActive: true}}, el.queue...)
			log.Printf("[ANPR] %s: %s ekrani boshqa to'lov bilan almashdi — navbat boshiga qaytarildi\n", cam.Code, prev.PlateNumber)
		}
		s.queueMu.Unlock()
	}

	delay := time.Duration(0)
	if next.State == DisplayPaid || next.State == DisplayFree {
		delay = s.queueNextWait // let the driver see the confirmation
	}
	s.scheduleDrain(cam.ID, delay)
}

// drainLane handles the next queued car if nothing holds the lane.
func (s *anprService) drainLane(camID uuid.UUID) {
	cam, err := s.repos.Camera.GetByID(camID)
	if err != nil || cam == nil {
		if lookupFailed(err) {
			log.Printf("[ANPR] chiqish navbati: kamera o'qilmadi: %v\n", err)
			s.scheduleDrain(camID, s.queueNextWait)
		}
		return
	}
	if s.display.HeldBy(cam) != "" {
		return // the release hook arms us again
	}
	// The arm is still up for the car in front: an open now does nothing and
	// the arm comes down in front of this car (2026-12-09). Its turn comes
	// when the open cycle is over.
	if left := s.laneOpenLeft(cam); left > 0 {
		s.scheduleDrain(camID, left)
		return
	}

	s.queueMu.Lock()
	el := s.exitLanes[camID]
	if el == nil {
		s.queueMu.Unlock()
		return
	}
	pruneLocked(el, time.Now())
	if len(el.queue) == 0 {
		s.queueMu.Unlock()
		return
	}
	head := el.queue[0]
	s.queueMu.Unlock()

	// Same order as ProcessEvent: plate lock, then lane lock.
	unlockPlate := s.lockPlate(head.plate)
	defer unlockPlate()
	el.mu.Lock()
	defer el.mu.Unlock()

	if s.display.HeldBy(cam) != "" {
		return
	}
	// Again under the lane lock: a live read may have opened the barrier
	// for another car meanwhile.
	if left := s.laneOpenLeft(cam); left > 0 {
		s.scheduleDrain(camID, left)
		return
	}
	s.queueMu.Lock()
	if len(el.queue) == 0 || el.queue[0].plate != head.plate {
		// The head was handled by its own live read meanwhile: the next car
		// must not be stranded.
		s.armDrainLocked(camID, el, s.queueNextWait)
		s.queueMu.Unlock()
		return
	}
	el.queue = el.queue[1:]
	s.queueMu.Unlock()

	log.Printf("[ANPR] %s: navbatdagi %s ko'rib chiqilmoqda\n", cam.Code, head.plate)
	if err := s.handleQueued(cam, head); err != nil {
		s.retryQueued(cam, el, head, err)
	}

	// Nothing holds the lane (free / already paid)? Next car after a pause.
	if s.display.HeldBy(cam) == "" {
		s.scheduleDrain(camID, s.queueNextWait)
	}
}

func (s *anprService) handleQueued(cam *domain.Camera, q queuedExit) error {
	branch, err := s.repos.Branch.GetByID(cam.BranchID)
	if err != nil {
		return fmt.Errorf("filial topilmadi: %w", err)
	}
	// handleExit takes a failed lookup for "no session".
	if _, err := s.repos.ParkingSession.FindActiveByPlate(q.plate); lookupFailed(err) {
		return err
	}
	id := cam.ID
	// After a failed turn the car was at the barrier with the lane free: if its
	// session is closed now, the payment has let it out (handleExit).
	lane := laneCtx{cam: cam, camID: &id, barrierID: cam.BarrierID, branch: branch,
		direction: domain.DirectionExit, fromQueue: q.hadActive && q.failed == 0, retryTurn: q.failed > 0,
		queuedAt: q.readAt, waited: time.Since(q.readAt)}
	_, err = s.handleExit(q.plate, lane, s.activeClient(q.plate), q.snapshot, time.Now())
	return err
}

// retryQueued: the turn of q (queued, or read live on a free lane) failed. capture-service won't send the car again,
// so it goes back to the front of the queue; the caller arms the next try.
// After the last try the driver is sent to the operator and the lane stays
// held: the car is still at the barrier. Caller holds el.mu.
func (s *anprService) retryQueued(cam *domain.Camera, el *exitLane, q queuedExit, cause error) {
	q.failed++
	if q.failed > exitQueueRetries {
		log.Printf("[ANPR] %s: navbatdagi %s %d marta xato berdi, operator kerak: %v\n", cam.Code, q.plate, q.failed, cause)
		s.display.Set(cam, DisplayState{State: DisplayError, PlateNumber: q.plate, unpaid: true,
			Message: "Texnik nosozlik. Operatorga murojaat qiling."})
		return
	}
	log.Printf("[ANPR] %s: navbatdagi %s xato, qayta uriniladi (%d/%d): %v\n", cam.Code, q.plate, q.failed, exitQueueRetries, cause)
	s.queueMu.Lock()
	el.queue = append([]queuedExit{q}, el.queue...)
	s.queueMu.Unlock()
}

// lookupFailed: err is a real database error, not "no such record".
func lookupFailed(err error) bool {
	return err != nil && !errors.Is(err, gorm.ErrRecordNotFound)
}

// similarPlates: at most two characters differ (changed, missing or extra), so
// one may be a misread of the other.
func similarPlates(a, b string) bool {
	return plateDistance(a, b) <= 2
}

// BarrierOpenedByOperator: the operator opened a barrier from the panel. On
// an exit lane that means the car in front was let through — its screen goes
// home and the next queued car is handled. Payment-driven opens don't call it.
func (s *anprService) BarrierOpenedByOperator(barrier domain.Barrier) {
	if s.display == nil || barrier.Direction != domain.DirectionExit {
		return
	}
	cams, err := s.repos.Camera.ListByBranch(barrier.BranchID)
	if err != nil {
		return
	}
	for i := range cams {
		cam := &cams[i]
		if cam.Direction != domain.DirectionExit {
			continue
		}
		b, err := s.barrierSvc.ResolveLaneBarrier(cam.BranchID, domain.DirectionExit, cam.BarrierID)
		if err != nil || b == nil || b.ID != barrier.ID {
			continue
		}
		// A car paid at the cashier while another car's QR was up, and it was
		// seen in front of that car (its own screen ended, or it was misread):
		// the operator is letting that paid car out — the car whose QR is up
		// has not moved. A paid car not seen here is still parked: it keeps
		// its mark and is let out when it drives up.
		front := s.display.BlockedBy(cam)
		released := ""
		for _, paid := range s.display.HeldPayments(cam) {
			if paid != front && !s.isQueued(cam.ID, paid) && s.display.SeenInFront(cam, paid) {
				released = paid
				break
			}
		}
		if released != "" {
			s.display.ForgetHeldPayment(cam, released)
			s.display.ForgetEndedUnpaid(cam)
			log.Printf("[ANPR] %s: shlagbaum qo'lda ochildi — to'langan %s chiqarildi, ekran o'zgarmadi\n", cam.Code, released)
			continue
		}
		s.display.ForgetHeldPayment(cam, front) // its barrier had failed
		if s.display.ClearWaiting(cam) {
			log.Printf("[ANPR] %s: shlagbaum qo'lda ochildi — oldingi mashina o'tdi deb hisoblandi\n", cam.Code)
		} else {
			s.dropFailedHead(cam)
		}
		s.display.ForgetEndedUnpaid(cam)
		s.scheduleDrain(cam.ID, 0)
	}
}

// dropFailedHead: the operator opened the barrier while the first queued car
// stood at it waiting for another try. It has left: one more turn would open
// the barrier for the car behind.
func (s *anprService) dropFailedHead(cam *domain.Camera) {
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	if el, ok := s.exitLanes[cam.ID]; ok && len(el.queue) > 0 && el.queue[0].failed > 0 {
		log.Printf("[ANPR] %s: shlagbaum qo'lda ochildi — %s navbatdan olindi\n", cam.Code, el.queue[0].plate)
		el.queue = el.queue[1:]
	}
}

func (s *anprService) isQueued(camID uuid.UUID, plate string) bool {
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	if el, ok := s.exitLanes[camID]; ok {
		for _, q := range el.queue {
			if q.plate == plate {
				return true
			}
		}
	}
	return false
}

// activeClient: the plate's VIP / discount client, if active.
func (s *anprService) activeClient(plate string) *domain.Client {
	client, _ := s.repos.Client.GetByPlate(plate)
	if client != nil && !client.Active {
		return nil
	}
	return client
}
