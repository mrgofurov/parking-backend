package service

import (
	"log"
	"sort"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/smart-parking/parking-backend/internal/domain"
	"github.com/smart-parking/parking-backend/internal/pkg/ledscreen"
)

// Display states shown on the customer-facing lane monitor.
const (
	DisplayIdle            = "IDLE"
	DisplayWelcome         = "WELCOME"          // entry: barrier opened
	DisplayPaymentRequired = "PAYMENT_REQUIRED" // exit: amount + QR
	DisplayPaid            = "PAID"             // exit: payment received, barrier opened
	DisplayFree            = "FREE"             // exit: nothing to pay, barrier opened
	DisplayNoSession       = "NO_SESSION"       // exit: entry not found
	DisplayError           = "ERROR"
)

const WSEventDisplay WSEventType = "LANE_DISPLAY"

// DisplayState is everything a lane monitor needs to render itself.
type DisplayState struct {
	CameraID         uuid.UUID            `json:"camera_id"`
	CameraCode       string               `json:"camera_code"`
	BranchID         uuid.UUID            `json:"branch_id"`
	LaneName         string               `json:"lane_name"`
	Direction        domain.DirectionType `json:"direction"`
	State            string               `json:"state"`
	PlateNumber      string               `json:"plate_number,omitempty"`
	EntryTime        *time.Time           `json:"entry_time,omitempty"`
	ExitTime         *time.Time           `json:"exit_time,omitempty"`
	DurationMin      int                  `json:"duration_min,omitempty"`
	CalculatedFee    float64              `json:"calculated_fee,omitempty"`
	DiscountAmount   float64              `json:"discount_amount,omitempty"`
	Amount           float64              `json:"amount,omitempty"`
	Description      string               `json:"description,omitempty"`
	QRPayload        string               `json:"qr_payload,omitempty"`
	PaymentRequestID *uuid.UUID           `json:"payment_request_id,omitempty"`
	ExpiresAt        *time.Time           `json:"expires_at,omitempty"`
	Message          string               `json:"message,omitempty"`
	UpdatedAt        time.Time            `json:"updated_at"`

	// unpaid: an ERROR screen of a car that has not paid. It holds the lane
	// as long as its QR would.
	unpaid bool
	// stuck: an ERROR screen of a car that owes nothing and is still at the
	// barrier, which failed to open. It holds the lane for stuckHoldMax.
	stuck bool
	// heldSince: when the car was last read. Kept when only its QR is renewed,
	// so renewing can't hold the lane for ever.
	heldSince time.Time
}

// DisplayService keeps the latest state per lane (camera) in memory and pushes
// changes over WebSocket. Terminal states fall back to IDLE automatically.
// Lanes whose camera has DisplayIP also get the state on their LED screen.
type DisplayService struct {
	hub    *WebSocketHub
	led    *ledSink
	mu     sync.Mutex
	states map[uuid.UUID]*DisplayState
	timers map[uuid.UUID]*time.Timer
	gen    map[uuid.UUID]uint64 // bumped on every Set: which screen a timer belongs to
	// heldPaid: a car that owes nothing but was not let out: it paid at the
	// cashier while another car's QR was up, so the barrier was kept closed
	// (see PaymentService), or the barrier failed to open. Per lane.
	heldPaid map[uuid.UUID]map[string]time.Time
	// endedUnpaid: cars whose QR screen ended without payment (timeout, lane
	// clear), whose barrier failed, or whose plate was unknown (maybe a
	// misread). Such a car may still stand at the barrier. Per lane.
	endedUnpaid map[uuid.UUID]map[string]time.Time
	// outbox keeps WS frames in the order states were set without holding
	// d.mu while the hub channel may be full.
	outbox chan DisplayState
	// paymentTimeout: how long the payment screen (QR) stays without payment
	paymentTimeout time.Duration
	// unpaidHold: the same for a real car at the exit, see unpaidHoldMax
	unpaidHold time.Duration
	// onLaneFree is called when a lane stops being blocked by the car in
	// front of it, so cars read behind it can be handled, and when a stuck car
	// takes the lane, maybe from a car that must wait again.
	onLaneFree func(cam domain.Camera, prev, next DisplayState)
}

// NewDisplayService: newLEDDriver builds the driver for a lane's LED screen
// (normally ledscreen.NewDriver); nil disables LED output.
func NewDisplayService(hub *WebSocketHub, newLEDDriver func(addr string) ledscreen.Driver) *DisplayService {
	d := &DisplayService{
		hub:            hub,
		states:         map[uuid.UUID]*DisplayState{},
		timers:         map[uuid.UUID]*time.Timer{},
		gen:            map[uuid.UUID]uint64{},
		heldPaid:       map[uuid.UUID]map[string]time.Time{},
		endedUnpaid:    map[uuid.UUID]map[string]time.Time{},
		paymentTimeout: 5 * time.Minute,
		unpaidHold:     unpaidHoldMax,
	}
	if newLEDDriver != nil {
		d.led = newLEDSink(newLEDDriver)
	}
	if hub != nil {
		d.outbox = make(chan DisplayState, 1024)
		go func() {
			for st := range d.outbox {
				hub.Broadcast(WSEventDisplay, st)
			}
		}()
	}
	return d
}

// heldPaymentTTL: after this a held payment no longer marks the car as
// "paid, waiting for the barrier".
const heldPaymentTTL = 10 * time.Minute

// NoteHeldPayment records that plate owes nothing but was not let out: another
// car's QR was up at this lane, or the barrier failed to open.
func (d *DisplayService) NoteHeldPayment(cam *domain.Camera, plate string) {
	if cam == nil {
		return
	}
	d.mu.Lock()
	if d.heldPaid[cam.ID] == nil {
		d.heldPaid[cam.ID] = map[string]time.Time{}
	}
	d.heldPaid[cam.ID][plate] = time.Now()
	d.mu.Unlock()
}

// HeldPaymentPlates: the plates of cam's lane that paid but were not let out.
func (d *DisplayService) HeldPaymentPlates(cam *domain.Camera) []string {
	if d == nil || cam == nil {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []string
	for p, at := range d.heldPaid[cam.ID] {
		if time.Since(at) <= heldPaymentTTL {
			out = append(out, p)
		}
	}
	return out
}

// HasHeldPayment: plate paid at the cashier but has not been let out yet.
// Such a car is not "just left" even though its session has an exit time.
func (d *DisplayService) HasHeldPayment(cam *domain.Camera, plate string) bool {
	if d == nil || cam == nil {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	at, ok := d.heldPaid[cam.ID][plate]
	return ok && time.Since(at) <= heldPaymentTTL
}

// HeldPayments lists the lane's held paid plates, newest first.
func (d *DisplayService) HeldPayments(cam *domain.Camera) []string {
	if cam == nil {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	type hp struct {
		plate string
		at    time.Time
	}
	var list []hp
	for p, at := range d.heldPaid[cam.ID] {
		if time.Since(at) <= heldPaymentTTL {
			list = append(list, hp{p, at})
		} else {
			delete(d.heldPaid[cam.ID], p)
		}
	}
	sort.Slice(list, func(i, j int) bool { return list[i].at.After(list[j].at) })
	out := make([]string, len(list))
	for i := range list {
		out[i] = list[i].plate
	}
	return out
}

// ForgetHeldPayment: the held car was let out.
func (d *DisplayService) ForgetHeldPayment(cam *domain.Camera, plate string) {
	if d == nil || cam == nil {
		return
	}
	d.mu.Lock()
	delete(d.heldPaid[cam.ID], plate)
	d.mu.Unlock()
}

// endedUnpaidTTL: a QR shown on the monitor can still be paid this long after
// its screen ended.
const endedUnpaidTTL = 15 * time.Minute

// noteScreenChangeLocked keeps endedUnpaid up to date. d.mu held.
func (d *DisplayService) noteScreenChangeLocked(camID uuid.UUID, prev, next DisplayState) {
	switch next.State {
	case DisplayPaid, DisplayFree:
		delete(d.endedUnpaid, camID) // the barrier opened: the lane moved on
	default:
		ended := next.State == DisplayIdle && prev.atBarrier()
		if (ended || prev.State == DisplayNoSession) && prev.PlateNumber != "" && prev.PlateNumber != TestPlate {
			if d.endedUnpaid[camID] == nil {
				d.endedUnpaid[camID] = map[string]time.Time{}
			}
			d.endedUnpaid[camID][prev.PlateNumber] = time.Now()
		}
	}
}

// EndedUnpaid: plate's QR screen ended unpaid at this lane and no car has been
// let out since, so it stands in front of the car whose QR is up now.
func (d *DisplayService) EndedUnpaid(cam *domain.Camera, plate string) bool {
	if d == nil || cam == nil {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	at, ok := d.endedUnpaid[cam.ID][plate]
	return ok && time.Since(at) <= endedUnpaidTTL
}

// SeenInFront: plate, or a misread of it, was read at this lane and no car has
// been let out since, so it stands in front of the car whose QR is up now.
func (d *DisplayService) SeenInFront(cam *domain.Camera, plate string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	for p, at := range d.endedUnpaid[cam.ID] {
		if time.Since(at) <= endedUnpaidTTL && similarPlates(p, plate) {
			return true
		}
	}
	return false
}

// ForgetEndedUnpaid: the operator let a car out, the lane moved on.
func (d *DisplayService) ForgetEndedUnpaid(cam *domain.Camera) {
	d.mu.Lock()
	delete(d.endedUnpaid, cam.ID)
	d.mu.Unlock()
}

// unpaidHoldMax: an unpaid car owns the exit lane until it pays, the camera
// reports the lane clear or the operator opens the barrier. This is only the
// fallback for cameras that never report a clear lane: moving on earlier would
// let the next (free) car open the barrier for the unpaid one.
const unpaidHoldMax = 15 * time.Minute

// stuckHoldMax: how long a car that owes nothing keeps the lane when its
// barrier failed. Short: no money is at risk, and with barrier control down the
// operator lets cars out with the remote, which the backend never hears about.
const stuckHoldMax = 2 * time.Minute

// SetPaymentTimeout sets how long an unpaid payment screen stays up. A real
// car's screen stays at least unpaidHold.
func (d *DisplayService) SetPaymentTimeout(t time.Duration) {
	if t > 0 {
		d.paymentTimeout = t
	}
}

// SetOnLaneFree registers the hook called when a lane stops holding its
// queue (see holds). It runs outside d.mu but may run while callers hold
// other locks (ANPR plate / lane locks, the payment mutex), so it must only
// arm timers — never block or take those locks itself.
func (d *DisplayService) SetOnLaneFree(fn func(cam domain.Camera, prev, next DisplayState)) {
	d.mu.Lock()
	d.onLaneFree = fn
	d.mu.Unlock()
}

// atBarrier: the screen of a real car that has not been let out.
func (st DisplayState) atBarrier() bool {
	return st.State == DisplayPaymentRequired || st.unpaid || st.stuck
}

// isBusy: the monitor is waiting for the car in front of the barrier.
func isBusy(state string) bool {
	return state == DisplayPaymentRequired || state == DisplayNoSession || state == DisplayError
}

// blocks: a known car (real session) stands at the barrier and owns the
// monitor — unpaid, or paid but the barrier failed. Reads of other plates
// wait their turn. NO_SESSION does not block reads: it is often a misread,
// and the correct read of the same car must replace it at once. The
// SUPERADMIN test QR never blocks real cars.
func blocks(st *DisplayState) bool {
	return st != nil && (st.State == DisplayPaymentRequired || st.State == DisplayError) && st.PlateNumber != TestPlate
}

// holds: queued cars are not taken while this screen is up. Like blocks, but
// NO_SESSION too: an unknown car may stand at the barrier, so the next car
// (which may be free and open it) waits until the screen ends.
func holds(st *DisplayState) bool {
	return st != nil && isBusy(st.State) && st.PlateNumber != TestPlate
}

func plateOrUnknown(st *DisplayState) string {
	if st.PlateNumber == "" {
		return "?"
	}
	return st.PlateNumber
}

// BlockedBy returns the plate of the car blocking the lane, or "".
func (d *DisplayService) BlockedBy(cam *domain.Camera) string {
	if cam == nil {
		return ""
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if cur := d.states[cam.ID]; blocks(cur) {
		return plateOrUnknown(cur)
	}
	return ""
}

// HeldBy returns the plate whose screen holds the lane queue, or "".
func (d *DisplayService) HeldBy(cam *domain.Camera) string {
	if cam == nil {
		return ""
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if cur := d.states[cam.ID]; holds(cur) {
		return plateOrUnknown(cur)
	}
	return ""
}

// ClearWaiting sends the lane back to the home screen if it is waiting for
// the car in front of it (payment / no session / error): the car has left.
// Returns whether the screen was cleared.
func (d *DisplayService) ClearWaiting(cam *domain.Camera) bool {
	return d.SetIf(cam, func(cur DisplayState) bool { return isBusy(cur.State) }, DisplayState{State: DisplayIdle})
}

func (d *DisplayService) idleAfter(state string) time.Duration {
	if state == DisplayPaymentRequired {
		return d.paymentTimeout
	}
	return idleAfter(state)
}

func idleAfter(state string) time.Duration {
	switch state {
	case DisplayPaid, DisplayFree:
		// Short: the next car may already be behind (its own read replaces
		// this screen at once anyway).
		return 5 * time.Second
	case DisplayWelcome:
		return 15 * time.Second
	case DisplayNoSession:
		// Short: the cars behind wait while this message is up, and an
		// unrecognised car is handled by the operator, not by the screen.
		return 10 * time.Second
	case DisplayError:
		return 45 * time.Second
	case DisplayPaymentRequired:
		return 5 * time.Minute // see DisplayService.paymentTimeout
	}
	return 0
}

// Set replaces the lane state and broadcasts it.
func (d *DisplayService) Set(cam *domain.Camera, st DisplayState) {
	d.SetIf(cam, nil, st)
}

// SetIf replaces the lane state only if cond (nil = always) holds for the
// current one, checked and applied atomically: a screen shown meanwhile by
// another goroutine is never overwritten by a stale decision.
func (d *DisplayService) SetIf(cam *domain.Camera, cond func(cur DisplayState) bool, st DisplayState) bool {
	return d.Update(cam, func(cur DisplayState) (DisplayState, bool) {
		if cond != nil && !cond(cur) {
			return DisplayState{}, false
		}
		return st, true
	})
}

// Update computes the new lane state from the current one under the lock;
// fn returns false to leave the lane as it is.
func (d *DisplayService) Update(cam *domain.Camera, fn func(cur DisplayState) (DisplayState, bool)) bool {
	if cam == nil {
		return false
	}
	d.mu.Lock()
	prev := d.states[cam.ID]
	cur := DisplayState{State: DisplayIdle}
	if prev != nil {
		cur = *prev
	}
	st, ok := fn(cur)
	if !ok {
		d.mu.Unlock()
		return false
	}
	st.CameraID = cam.ID
	st.CameraCode = cam.Code
	st.BranchID = cam.BranchID
	st.LaneName = cam.Name
	st.Direction = cam.Direction
	st.UpdatedAt = time.Now()

	d.noteScreenChangeLocked(cam.ID, cur, st)
	freed := holds(prev) && !holds(&st)
	hook := d.onLaneFree
	d.gen[cam.ID]++
	gen := d.gen[cam.ID]
	d.states[cam.ID] = &st
	if t, ok := d.timers[cam.ID]; ok {
		t.Stop()
		delete(d.timers, cam.ID)
	}
	if after := d.idleAfter(st.State); after > 0 {
		if st.PlateNumber != TestPlate && (st.State == DisplayPaymentRequired || st.unpaid) {
			if st.heldSince.IsZero() {
				st.heldSince = st.UpdatedAt
			}
			after = max(max(after, d.unpaidHold)-time.Since(st.heldSince), time.Millisecond)
		}
		if st.stuck {
			after = stuckHoldMax
		}
		camCopy := *cam
		d.timers[cam.ID] = time.AfterFunc(after, func() {
			d.setIfGen(&camCopy, gen, DisplayState{State: DisplayIdle})
		})
	}
	// Under the lock so the LED and monitors get frames in the order the
	// states were set. Neither blocks: push only queues a frame, and WS
	// frames go through the outbox (one sender goroutine keeps the order).
	d.led.push(cam, st)
	if d.outbox != nil {
		select {
		case d.outbox <- st:
		default:
			log.Printf("[Display] WS navbati to'la — %s holati monitorga yuborilmadi (monitor 15 s ichida o'zi so'raydi)\n", cam.Code)
		}
	}
	d.mu.Unlock()

	if (freed || st.stuck) && hook != nil {
		hook(*cam, cur, st)
	}
	return true
}

// setIfGen: the idle timer of screen number gen fires — only if nothing was
// shown since.
func (d *DisplayService) setIfGen(cam *domain.Camera, gen uint64, st DisplayState) {
	d.SetIf(cam, func(DisplayState) bool { return d.gen[cam.ID] == gen }, st)
}

// Get returns the current state of a lane (IDLE if nothing happened yet).
func (d *DisplayService) Get(cam *domain.Camera) DisplayState {
	d.mu.Lock()
	defer d.mu.Unlock()
	if st, ok := d.states[cam.ID]; ok {
		return *st
	}
	return DisplayState{
		CameraID:   cam.ID,
		CameraCode: cam.Code,
		BranchID:   cam.BranchID,
		LaneName:   cam.Name,
		Direction:  cam.Direction,
		State:      DisplayIdle,
		UpdatedAt:  time.Now(),
	}
}

// FindByPaymentRequest returns the camera id currently showing a request.
func (d *DisplayService) FindByPaymentRequest(prID uuid.UUID) (uuid.UUID, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for camID, st := range d.states {
		if st.PaymentRequestID != nil && *st.PaymentRequestID == prID {
			return camID, true
		}
	}
	return uuid.Nil, false
}
