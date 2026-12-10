package service

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/smart-parking/parking-backend/internal/config"
	"github.com/smart-parking/parking-backend/internal/domain"
	"github.com/smart-parking/parking-backend/internal/repository"
	"gorm.io/gorm"
)

// ANPREventRequest is a plate read from any source: Hikvision ANPR camera,
// parking-capture-service, or the admin simulator.
type ANPREventRequest struct {
	PlateNumber    string               `json:"plate_number"`
	CameraID       string               `json:"camera_id,omitempty"` // camera UUID or code (e.g. "cam-entry")
	Direction      domain.DirectionType `json:"direction"`           // used only when the camera is unknown
	Confidence     float64              `json:"confidence"`          // 0-1 or 0-100
	Timestamp      *time.Time           `json:"timestamp,omitempty"`
	SnapshotBase64 string               `json:"snapshot_base64,omitempty"`
	SnapshotURL    string               `json:"snapshot_url,omitempty"`
	BranchID       *uuid.UUID           `json:"branch_id,omitempty"` // simulator: branch when no camera given
	Source         string               `json:"source,omitempty"`
	// PlateSnapshotBase64: the plate crop, kept with the read's camera
	// capture (capture_service.go).
	PlateSnapshotBase64 string `json:"plate_snapshot_base64,omitempty"`
	// Resend: capture-service sends an exit car again because it still
	// stands at the barrier after its open. Skips the debounce and the
	// open-cycle check; the car is let out again.
	Resend bool `json:"resend,omitempty"`

	// Set by trusted callers (Hikvision handler) — never from JSON.
	Camera             *domain.Camera `json:"-"`
	SnapshotBytes      []byte         `json:"-"`
	PlateSnapshotBytes []byte         `json:"-"`
}

type ANPRProcessResult struct {
	Session         *domain.ParkingSession `json:"session"`
	CameraID        *uuid.UUID             `json:"camera_id,omitempty"`
	Direction       domain.DirectionType   `json:"direction"`
	BarrierOpened   bool                   `json:"barrier_opened"`
	BarrierError    string                 `json:"barrier_error,omitempty"`
	RequiresPayment bool                   `json:"requires_payment"`
	AmountDue       float64                `json:"amount_due"`
	PaymentRequest  *domain.PaymentRequest `json:"payment_request,omitempty"`
	Ignored         bool                   `json:"ignored,omitempty"`
	// Queued: another car stands at the exit; this one is handled after it.
	Queued bool `json:"queued,omitempty"`
	// NewSession: this entry read opened a new session (the capture-service
	// then watches whether the car really comes in).
	NewSession bool   `json:"new_session,omitempty"`
	Message    string `json:"message"`
}

type ANPRService interface {
	ProcessEvent(req *ANPREventRequest) (*ANPRProcessResult, error)
	SetCaptureService(c CaptureService)
	ResolveCamera(idOrCode string) (*domain.Camera, error)
	// LaneClear: the camera sees no car any more; a payment / "no session"
	// screen on its monitor goes back to the home screen.
	LaneClear(idOrCode string) (bool, error)
	// AbandonEntry: the capture-service saw the car turn back at the entry
	// barrier; its new session is cancelled (entry_abandon.go).
	AbandonEntry(req AbandonEntryRequest) (*AbandonEntryResult, error)
	// ClearLaneByOperator: the operator saw the car at the monitor leave
	// (the camera did not report it): its payment / "no session" / error
	// screen goes home and the next queued car gets its turn. The barrier is
	// not touched.
	ClearLaneByOperator(idOrCode, operator string) (bool, error)
	// BarrierOpenedByOperator: operator opened a barrier from the panel; on
	// an exit lane the car in front counts as gone and the queue moves on.
	BarrierOpenedByOperator(barrier domain.Barrier)
}

type anprService struct {
	cfg        *config.Config
	repos      *repository.RepositoryContainer
	tariffSvc  TariffService
	barrierSvc BarrierService
	qrSvc      QRPaymentService
	display    *DisplayService
	hub        *WebSocketHub
	uploadDir  string

	// Anti-duplicate debounce cache
	recentEvents map[string]time.Time
	cacheMu      sync.Mutex
	// one event at a time per plate so two cameras / retries can't race
	plateLocks sync.Map

	// exit lane queues (see exit_queue.go)
	queueMu       sync.Mutex
	exitLanes     map[uuid.UUID]*exitLane
	queueNextWait time.Duration

	// sessions read at the entry again after they were opened (entry_abandon.go)
	reentryMu sync.Mutex
	reentered map[uuid.UUID]time.Time

	captures CaptureService // nil: reads are not recorded
}

func NewANPRService(
	cfg *config.Config,
	repos *repository.RepositoryContainer,
	tariffSvc TariffService,
	barrierSvc BarrierService,
	qrSvc QRPaymentService,
	display *DisplayService,
	hub *WebSocketHub,
) ANPRService {
	s := &anprService{
		cfg:           cfg,
		repos:         repos,
		tariffSvc:     tariffSvc,
		barrierSvc:    barrierSvc,
		qrSvc:         qrSvc,
		display:       display,
		hub:           hub,
		uploadDir:     cfg.UploadDir,
		recentEvents:  make(map[string]time.Time),
		exitLanes:     make(map[uuid.UUID]*exitLane),
		queueNextWait: exitQueueNextWait,
	}
	if display != nil {
		display.SetOnLaneFree(s.laneFreed)
	}
	return s
}

const debounceWindow = 12 * time.Second

func (s *anprService) LaneClear(idOrCode string) (bool, error) {
	cam, err := s.ResolveCamera(idOrCode)
	if err != nil {
		return false, err
	}
	if s.display == nil {
		return false, nil
	}
	// Nothing in view for a while: cars queued behind are gone too.
	s.queueMu.Lock()
	if el, ok := s.exitLanes[cam.ID]; ok && len(el.queue) > 0 {
		log.Printf("[ANPR] %s: yo'lak bo'sh — navbatdagi %d mashina olib tashlandi\n", cam.Code, len(el.queue))
		el.queue = nil
	}
	s.queueMu.Unlock()
	cleared := s.display.ClearWaiting(cam)
	if cleared {
		log.Printf("[ANPR] %s: mashina ketdi, monitor bosh sahifaga qaytdi\n", cam.Code)
	}
	return cleared, nil
}

func (s *anprService) ClearLaneByOperator(idOrCode, operator string) (bool, error) {
	cam, err := s.ResolveCamera(idOrCode)
	if err != nil || cam == nil {
		return false, errors.New("kamera topilmadi")
	}
	if s.display == nil {
		return false, nil
	}
	front := s.display.Get(cam)
	// Unlike LaneClear the queue stays: cars read behind may still be there,
	// and the lane-free hook gives the first of them its turn.
	cleared := s.display.ClearWaiting(cam)
	if cleared {
		s.display.ForgetEndedUnpaid(cam)
		log.Printf("[ANPR] %s: operator %q monitorni tozaladi — %s (%s) ketgan deb hisoblandi\n",
			cam.Code, operator, front.PlateNumber, front.State)
	}
	return cleared, nil
}

func (s *anprService) ResolveCamera(idOrCode string) (*domain.Camera, error) {
	idOrCode = strings.TrimSpace(idOrCode)
	if idOrCode == "" {
		return nil, errors.New("kamera ko'rsatilmagan")
	}
	if id, err := uuid.Parse(idOrCode); err == nil {
		return s.repos.Camera.GetByID(id)
	}
	return s.repos.Camera.GetByCode(idOrCode)
}

func normalizeConfidence(c float64) float64 {
	if c > 0 && c <= 1 {
		return c * 100
	}
	return c
}

// isDuplicate implements the debounce and prunes old keys.
func (s *anprService) isDuplicate(key string, now time.Time) bool {
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	if last, ok := s.recentEvents[key]; ok && now.Sub(last) < debounceWindow && now.Sub(last) > -debounceWindow {
		return true
	}
	s.recentEvents[key] = now
	if len(s.recentEvents) > 500 {
		for k, t := range s.recentEvents {
			if now.Sub(t) > time.Minute {
				delete(s.recentEvents, k)
			}
		}
	}
	return false
}

// staleSession: ses has been open longer than STALE_SESSION_HOURS at `at` —
// its exit was never recorded (session_service.go, CancelStale).
func (s *anprService) staleSession(ses *domain.ParkingSession, at time.Time) bool {
	return s.cfg.StaleSessionHours > 0 && at.Sub(ses.EntryTime) > time.Duration(s.cfg.StaleSessionHours)*time.Hour
}

// laneOpenCycle: the current open cycle of the barrier of cam's lane (left 0
// = none, or unknown).
func (s *anprService) laneOpenCycle(cam *domain.Camera) (started time.Time, left time.Duration) {
	if cam == nil || s.barrierSvc == nil {
		return time.Time{}, 0
	}
	b, err := s.barrierSvc.ResolveLaneBarrier(cam.BranchID, cam.Direction, cam.BarrierID)
	if err != nil || b == nil {
		return time.Time{}, 0
	}
	return s.barrierSvc.OpenCycle(b.ID)
}

func (s *anprService) laneOpenLeft(cam *domain.Camera) time.Duration {
	_, left := s.laneOpenCycle(cam)
	return left
}

// cycleSlack: a session is closed a moment before the open it triggers.
const cycleSlack = 5 * time.Second

// letOutBy: the closed session was let out by the open cycle that started at
// started — the arm is up for this very car (vs. a car paid at the cashier
// earlier that drives up while the arm is up for someone else).
func letOutBy(closed *domain.ParkingSession, started time.Time) bool {
	return closed != nil && !started.IsZero() && !closed.UpdatedAt.Before(started.Add(-cycleSlack))
}

// resendMaxAge: a resend is about the car standing at the barrier now. One
// replayed late (from the agent's offline queue) would open the barrier for
// whoever stands there then.
const resendMaxAge = 10 * time.Second

// withinReopenGuard: t (an entry or exit) is so recent that a camera seeing
// the car again is the same pass, not a new arrival. At the exit it only tells
// a car driving out from one arriving while another car's QR is up
// (enqueueIfBehind): a car read again with the lane free has not left and is
// let out (handleExit).
func (s *anprService) withinReopenGuard(t *time.Time) bool {
	if t == nil || s.cfg.ReopenGuardSeconds <= 0 {
		return false
	}
	return time.Since(*t) < time.Duration(s.cfg.ReopenGuardSeconds)*time.Second
}

func (s *anprService) lockPlate(plate string) func() {
	v, _ := s.plateLocks.LoadOrStore(plate, &sync.Mutex{})
	m := v.(*sync.Mutex)
	m.Lock()
	return m.Unlock
}

// ProcessEvent handles a plate read, then stores its camera capture — after
// the plate and lane locks are released, so the disk and database writes
// never hold up the next car.
func (s *anprService) ProcessEvent(req *ANPREventRequest) (*ANPRProcessResult, error) {
	ci := &captureInfo{}
	res, err := s.processEvent(req, ci)
	if s.captures != nil {
		s.captures.RecordRead(req, ci, res, err)
	}
	return res, err
}

// SetCaptureService: where reads are recorded for the admin's camera
// captures page (nil = not recorded).
func (s *anprService) SetCaptureService(c CaptureService) { s.captures = c }

func (s *anprService) processEvent(req *ANPREventRequest, ci *captureInfo) (*ANPRProcessResult, error) {
	arrived := time.Now()
	cleanPlate := NormalizePlate(req.PlateNumber)
	if len(cleanPlate) < 3 {
		return nil, errors.New("davlat raqami ko'rsatilmagan yoki juda qisqa")
	}

	// 1. Which lane? Camera decides direction and branch.
	cam := req.Camera
	if cam == nil && req.CameraID != "" {
		c, err := s.ResolveCamera(req.CameraID)
		if err != nil || c == nil {
			// Don't strand a car at the gate over a misconfigured code: fall
			// back to the direction the sender reported.
			log.Printf("[ANPR] OGOHLANTIRISH: kamera %q topilmadi — yo'nalish (%s) bo'yicha qayta ishlanadi. Admin panelda kamera kodini tekshiring.\n", req.CameraID, req.Direction)
		} else {
			cam = c
		}
	}

	direction := domain.DirectionType(strings.ToUpper(string(req.Direction)))
	var branch *domain.Branch
	var err error
	if cam != nil {
		direction = cam.Direction
		branch, err = s.repos.Branch.GetByID(cam.BranchID)
		_ = s.repos.Camera.UpdateHeartbeat(cam.ID)
	} else if req.BranchID != nil {
		branch, err = s.repos.Branch.GetByID(*req.BranchID)
	} else {
		branch, err = s.repos.Branch.GetFirst()
	}
	if err != nil || branch == nil {
		return nil, errors.New("filial topilmadi")
	}
	if direction != domain.DirectionEntry && direction != domain.DirectionExit {
		direction = domain.DirectionEntry
	}
	ci.branch, ci.direction, ci.plate = branch, direction, cleanPlate
	// Without an explicit camera, use the branch's first camera of that
	// direction so the lane display / barrier binding still work.
	if cam == nil {
		if cams, err := s.repos.Camera.ListByBranch(branch.ID); err == nil {
			for i := range cams {
				if cams[i].Direction == direction {
					cam = &cams[i]
					break
				}
			}
		}
	}

	ci.cam = cam
	var camID *uuid.UUID
	var barrierID *uuid.UUID
	if cam != nil {
		id := cam.ID
		camID = &id
		barrierID = cam.BarrierID
	}

	confidence := normalizeConfidence(req.Confidence)
	if cam != nil && cam.MinConfidence > 0 && confidence > 0 && confidence < cam.MinConfidence {
		log.Printf("[ANPR] %s (%s) ignored: confidence %.1f < %.1f\n", cleanPlate, direction, confidence, cam.MinConfidence)
		return &ANPRProcessResult{Ignored: true, CameraID: camID, Direction: direction,
			Message: fmt.Sprintf("Aniqlik past (%.0f%%), hodisa e'tiborga olinmadi", confidence)}, nil
	}

	if res := s.ignoreIfStale(req, arrived, cleanPlate, direction, camID); res != nil {
		ci.skipFrame = true
		return res, nil
	}

	// A misread exit plate (no session of its own) is taken as the one open
	// session it clearly belongs to (plate_match.go), before the plate lock,
	// debounce and lane queue, so all of them see the car's real plate.
	readAs := ""
	if direction == domain.DirectionExit {
		if p := s.resolveExitPlate(cleanPlate, branch, cam); p != cleanPlate {
			readAs, cleanPlate = cleanPlate, p
			ci.plate = cleanPlate
		}
	}

	eventTime := time.Now()
	if req.Timestamp != nil && !req.Timestamp.IsZero() && time.Since(*req.Timestamp) < 10*time.Minute && time.Until(*req.Timestamp) < time.Minute {
		eventTime = *req.Timestamp // trust device clocks only when sane
	}

	unlock := s.lockPlate(cleanPlate)
	defer unlock()
	// Again under the lock: a read that came in fresh may have waited here.
	if res := s.ignoreIfStale(req, arrived, cleanPlate, direction, camID); res != nil {
		ci.skipFrame = true
		return res, nil
	}

	// 2. Anti-duplicate (same plate + lane within the window)
	laneKey := string(direction)
	if camID != nil {
		laneKey = camID.String()
	}
	resend := req.Resend && direction == domain.DirectionExit
	if resend && (req.Timestamp == nil || time.Since(*req.Timestamp) > resendMaxAge) {
		log.Printf("[ANPR] %s: kechikkan qayta yuborish e'tiborga olinmadi\n", cleanPlate)
		return &ANPRProcessResult{Ignored: true, CameraID: camID, Direction: direction,
			Message: "Qayta yuborish kechikkan, e'tiborga olinmadi"}, nil
	}
	if resend {
		log.Printf("[ANPR] %s: chiqishda shlagbaum oldida hali turibdi — qayta yuborildi\n", cleanPlate)
	}
	if !resend && s.isDuplicate(cleanPlate+":"+laneKey, time.Now()) {
		log.Printf("[ANPR] Duplicate event ignored for %s (%s)\n", cleanPlate, direction)
		ci.skipFrame = true
		active, _ := s.repos.ParkingSession.FindActiveByPlate(cleanPlate)
		return &ANPRProcessResult{Session: active, Ignored: true, CameraID: camID, Direction: direction,
			Message: "Takroriy signal e'tiborga olinmadi (anti-duplicate)"}, nil
	}

	// 3. Snapshot
	snapshotPath := req.SnapshotURL
	if len(req.SnapshotBytes) > 0 {
		if p, err := s.saveSnapshotBytes(cleanPlate, req.SnapshotBytes); err == nil {
			snapshotPath = p
		}
	} else if req.SnapshotBase64 != "" {
		if p, err := s.saveSnapshot(cleanPlate, req.SnapshotBase64); err == nil {
			snapshotPath = p
		}
	}

	ci.snapshotPath = snapshotPath
	client := s.activeClient(cleanPlate)

	// Exit with a monitor: one car at a time owns the lane (exit_queue.go).
	if direction == domain.DirectionExit && cam != nil && s.display != nil {
		el := s.exitLaneFor(cam.ID)
		el.mu.Lock()
		defer el.mu.Unlock()
		// Waited for the lane: the car may have left meanwhile.
		if res := s.ignoreIfStale(req, arrived, cleanPlate, direction, camID); res != nil {
			ci.skipFrame = true
			return res, nil
		}
		if q := s.enqueueIfBehind(el, cam, cleanPlate, snapshotPath); q != nil {
			return q, nil
		}
		// Handled now (maybe taken from the head of the queue): if the lane
		// is free afterwards, the next waiting car must follow.
		defer func() {
			if s.display.HeldBy(cam) == "" {
				if err != nil { // saving its open session failed
					s.retryQueued(cam, el, queuedExit{plate: cleanPlate, snapshot: snapshotPath, readAt: time.Now(), hadActive: true}, err)
				}
				s.scheduleDrain(cam.ID, s.queueNextWait)
			}
		}()
	}

	lane := laneCtx{cam: cam, camID: camID, barrierID: barrierID, branch: branch, direction: direction, readAs: readAs,
		resend: resend}
	var res *ANPRProcessResult
	if direction == domain.DirectionEntry {
		res, err = s.handleEntry(cleanPlate, lane, client, snapshotPath, eventTime)
	} else {
		res, err = s.handleExit(cleanPlate, lane, client, snapshotPath, eventTime)
	}
	if res != nil {
		res.CameraID = camID
		res.Direction = direction
	}
	return res, err
}

// ignoreIfStale returns an Ignored result for a read too old to act on — the
// car it saw is long gone from the gate — or nil. Two clocks are checked:
//   - how long this call has been waiting (server clock, any source): a read
//     that arrived fresh but waited on a lock;
//   - the read's own detection time, for capture-service only (the branch PC,
//     NTP): a read delivered late from a retry queue. Camera clocks
//     (Hikvision) are often wrong and are not trusted for this.
func (s *anprService) ignoreIfStale(req *ANPREventRequest, arrived time.Time, plate string,
	direction domain.DirectionType, camID *uuid.UUID) *ANPRProcessResult {
	if s.cfg.StaleEventSeconds <= 0 {
		return nil
	}
	limit := time.Duration(s.cfg.StaleEventSeconds) * time.Second
	age := time.Since(arrived)
	why := "backendda kutib qoldi"
	if age <= limit && req.Timestamp != nil && !req.Timestamp.IsZero() && (req.Source == "" || req.Source == "capture-service") {
		age = time.Since(*req.Timestamp)
		// The branch PC's clock against ours: if every read from a branch is
		// "stale", that clock is behind, not the network.
		why = fmt.Sprintf("%s da o'qilgan, server vaqti %s — kechikkan yoki filial kompyuteri soati orqada",
			req.Timestamp.Local().Format("15:04:05"), time.Now().Format("15:04:05"))
	}
	if age <= limit {
		return nil
	}
	log.Printf("[ANPR] %s (%s) eskirgan hodisa (%s; %s) — e'tiborga olinmadi, shlagbaum ochilmadi\n",
		plate, direction, age.Round(time.Second), why)
	return &ANPRProcessResult{Ignored: true, CameraID: camID, Direction: direction,
		Message: fmt.Sprintf("Hodisa eskirgan (%s oldin o'qilgan), e'tiborga olinmadi", age.Round(time.Second))}
}

type laneCtx struct {
	cam       *domain.Camera
	camID     *uuid.UUID
	barrierID *uuid.UUID
	branch    *domain.Branch
	direction domain.DirectionType
	// fromQueue: the car waited behind another one and has not passed yet:
	// its open must not be skipped as a repeat.
	fromQueue bool
	// resend: capture-service saw the car still standing at the barrier
	// after its open (ANPREventRequest.Resend).
	resend bool
	// retryTurn: another try of a queued car whose turn failed. It stood at
	// the barrier with the lane free, so if its session was closed after it
	// was queued (queuedAt), the payment that closed it has opened the
	// barrier for it.
	retryTurn bool
	queuedAt  time.Time
	// waited: how long it stood in the queue. A car that paid meanwhile must
	// not run out of its exit grace there.
	waited time.Duration
	// readAs: the plate the camera actually read when it was matched to this
	// session's plate (resolveExitPlate); noted on the session.
	readAs string
}

func (s *anprService) openLane(l laneCtx, reason string) (bool, string) {
	if err := s.barrierSvc.OpenForLane(l.branch.ID, l.direction, l.barrierID, reason); err != nil {
		return false, err.Error()
	}
	return true, ""
}

func (s *anprService) broadcastOccupancy(branch *domain.Branch) int64 {
	activeCount, _ := s.repos.ParkingSession.CountActiveByBranch(&branch.ID)
	_ = s.repos.Branch.UpdateOccupiedSpaces(branch.ID, int(activeCount))
	s.hub.Broadcast(WSEventOccupancyUpdate, map[string]interface{}{
		"branch_id":        branch.ID,
		"occupied_spaces":  activeCount,
		"total_spaces":     branch.TotalSpaces,
		"available_spaces": branch.TotalSpaces - int(activeCount),
	})
	return activeCount
}

func (s *anprService) handleEntry(
	plate string,
	l laneCtx,
	client *domain.Client,
	snapshotPath string,
	entryTime time.Time,
) (*ANPRProcessResult, error) {
	// Already inside according to the system (exit was missed): let it in and
	// keep the original session so the stay is still billed.
	active, _ := s.repos.ParkingSession.FindActiveByPlate(plate)
	// Business rule 2026-12-10: a session left open longer than
	// STALE_SESSION_HOURS is one whose exit was never recorded, not a stay.
	// The car left and came back: the old session is cancelled and a new one
	// starts, so the car is billed from today, not from the day before.
	if active != nil && s.staleSession(active, entryTime) {
		note := fmt.Sprintf(" [Avtomatik bekor qilindi: %d soatdan ortiq faol qoldi, qayta kirdi — chiqishi qayd etilmagan]", s.cfg.StaleSessionHours)
		now := time.Now()
		// No exit-read guard as in the sweep: the car is at the entry, not
		// standing at an exit.
		if ok, err := s.repos.ParkingSession.CancelStaleIfActive(active.ID, note, now, now.Add(time.Second)); err != nil {
			return nil, err
		} else if ok {
			log.Printf("[ANPR] %s: eski sessiya %s (kirish %s) bekor qilindi — qayta kirdi, yangi sessiya ochiladi\n",
				plate, active.SessionCode, active.EntryTime.Format("2006-01-02 15:04"))
			active = nil
		}
	}
	if active != nil {
		s.noteEntryReadAgain(active.ID)
		if s.withinReopenGuard(&active.EntryTime) {
			// The same car seen again at the gate it just came through.
			return &ANPRProcessResult{Session: active, Ignored: true,
				Message: fmt.Sprintf("Avtomobil hozirgina kirgan (Sessiya: %s), shlagbaum qayta ochilmadi", active.SessionCode)}, nil
		}
		log.Printf("[ANPR] Warning: Vehicle %s is already inside parking (Session: %s)\n", plate, active.SessionCode)
		opened, barrierErr := s.openLane(l, "Qayta kirish: "+plate)
		s.display.Set(l.cam, DisplayState{State: DisplayWelcome, PlateNumber: plate, EntryTime: &active.EntryTime,
			Message: "Xush kelibsiz!"})
		return &ANPRProcessResult{
			Session:       active,
			BarrierOpened: opened,
			BarrierError:  barrierErr,
			Message:       fmt.Sprintf("Avtomobil allaqachon ichkarida (Sessiya: %s)", active.SessionCode),
		}, nil
	}

	tariff, err := s.repos.Tariff.GetDefault()
	if err != nil {
		return nil, fmt.Errorf("tarif topilmadi: %w", err)
	}

	var clientID *uuid.UUID
	if client != nil {
		clientID = &client.ID
	}

	session := &domain.ParkingSession{
		ID:            uuid.New(),
		SessionCode:   generateSessionCode(),
		BranchID:      l.branch.ID,
		PlateNumber:   plate,
		EntryTime:     entryTime,
		EntryCameraID: l.camID,
		EntrySnapshot: snapshotPath,
		TariffID:      tariff.ID,
		ClientID:      clientID,
		Status:        domain.SessionActive,
		CreatedAt:     entryTime,
		UpdatedAt:     entryTime,
	}

	if err := s.repos.ParkingSession.Create(session); err != nil {
		return nil, fmt.Errorf("sessiyani saqlashda xatolik: %w", err)
	}

	opened, barrierErr := s.openLane(l, "Kirish ruxsat etildi: "+plate)

	session.Tariff = tariff
	session.Client = client
	s.hub.Broadcast(WSEventEntry, session)
	s.broadcastOccupancy(l.branch)
	s.display.Set(l.cam, DisplayState{State: DisplayWelcome, PlateNumber: plate, EntryTime: &session.EntryTime,
		Message: "Xush kelibsiz!"})

	log.Printf("[ANPR] ENTRY %s (Code: %s, barrier opened: %v)\n", plate, session.SessionCode, opened)

	msg := "Avtomobil muvaffaqiyatli kiritildi. Shlagbaum ochildi."
	if !opened {
		msg = "Avtomobil kiritildi, lekin shlagbaum ochilmadi: " + barrierErr
	}
	return &ANPRProcessResult{
		Session:       session,
		BarrierOpened: opened,
		BarrierError:  barrierErr,
		NewSession:    true,
		Message:       msg,
	}, nil
}

func (s *anprService) handleExit(
	plate string,
	l laneCtx,
	client *domain.Client,
	snapshotPath string,
	exitTime time.Time,
) (*ANPRProcessResult, error) {
	session, err := s.activeOrRevived(plate)
	if err != nil || session == nil {
		// Paid moments ago (operator / earlier QR)? Let it out.
		grace := time.Duration(s.cfg.ExitGraceMinutes) * time.Minute
		if s.display.HasHeldPayment(l.cam, plate) {
			grace += heldPaymentTTL // not let out yet: the grace must not run out here
		}
		if grace > 0 {
			if recent, err := s.repos.ParkingSession.FindRecentlyClosedByPlate(plate, time.Now().Add(-grace-l.waited)); err == nil && recent != nil {
				// Read again after it was let out: it has not left (business
				// rule 2026-12-09 — the 90 s reopen guard kept a car whose open
				// did nothing at a closed barrier). Only while the arm is still
				// up is a repeat skipped: an open then does nothing, and the
				// read is of the car passing under it. A held payment never
				// opened the barrier, so it is not a repeat.
				held := s.display.HasHeldPayment(l.cam, plate)
				if started, left := s.laneOpenCycle(l.cam); !l.fromQueue && !l.resend && !held && left > 0 && letOutBy(recent, started) {
					return &ANPRProcessResult{Session: recent, Ignored: true,
						Message: "Shlagbaum hali ochiq, qayta ochilmadi"}, nil
				}
				if l.retryTurn && !held && recent.UpdatedAt.After(l.queuedAt) {
					log.Printf("[ANPR] %s: navbatdagi turi kutilayotganda to'lov bilan chiqarilgan — qayta ochilmadi\n", plate)
					return &ANPRProcessResult{Session: recent, Ignored: true,
						Message: "To'lov bilan chiqarilgan, shlagbaum qayta ochilmadi"}, nil
				}
				return s.letOutPaid(plate, l, recent), nil
			}
		}

		// Business rule (2026-12-08): a car with no recorded entry is let out
		// free rather than left waiting for an operator. Only a real Uzbek
		// plate (not the camera's own "CAMERA01" text, not a fragment) and
		// only when the database really has no session for it — a failed
		// lookup must not let a paying car out for free.
		if s.cfg.ExitOpenUnknown && errors.Is(err, gorm.ErrRecordNotFound) && isUzbekPlate(plate) {
			return s.letOutUnknown(plate, l, snapshotPath, exitTime), nil
		}

		log.Printf("[ANPR] Warning: Exit detected for plate %s, but no active entry session found!\n", plate)
		s.display.Set(l.cam, DisplayState{State: DisplayNoSession, PlateNumber: plate,
			Message: "Kirish qayd etilmagan. Iltimos, operatorga murojaat qiling."})
		s.hub.Broadcast(WSEventExitUnknown, map[string]interface{}{
			"plate_number": plate,
			"branch_id":    l.branch.ID,
			"camera_id":    l.camID,
			"snapshot":     snapshotPath,
			"time":         exitTime,
		})
		return &ANPRProcessResult{
			RequiresPayment: true,
			Message:         fmt.Sprintf("Avtomobilning (%s) kirish sessiyasi topilmadi!", plate),
		}, nil
	}

	durationMin := int(exitTime.Sub(session.EntryTime).Minutes())
	if durationMin < 1 {
		durationMin = 1
	}
	if client == nil {
		client = session.Client
	}
	calc := s.tariffSvc.CalculateFee(session.Tariff, client, durationMin)

	// A QR already shown to this car keeps its amount (driver may have scanned it).
	var pending *domain.PaymentRequest
	if pr, err := s.repos.PaymentRequest.GetPendingBySession(session.ID); err == nil && pr != nil && time.Now().Before(pr.ExpiresAt) {
		pending = pr
	}

	session.ExitTime = &exitTime
	session.ExitCameraID = l.camID
	session.ExitSnapshot = snapshotPath
	session.DurationMin = durationMin
	session.CalculatedFee = calc.CalculatedFee
	session.DiscountAmount = calc.DiscountAmount
	session.FinalFee = calc.FinalFee
	if pending != nil {
		session.FinalFee = pending.Amount
	}
	// Business rule 2026-12-10 (a client was charged 60 000 for a session
	// left open since the day before): a session older than
	// STALE_SESSION_HOURS is one whose exit was never recorded — the car is
	// let out free, whether the sweep has cancelled it yet or not. A QR
	// already shown keeps its amount.
	if pending == nil && s.staleSession(session, exitTime) {
		// A QR that expired unpaid gets its last Munis check first (as
		// RequestForSession would before replacing it): money paid at the
		// last second must find the session open.
		if old, err := s.repos.PaymentRequest.GetPendingBySession(session.ID); err == nil && old != nil {
			if checked, _ := s.qrSvc.Check(old.ID); checked != nil && checked.Status == domain.PaymentRequestPaid {
				return s.exitAlreadyClosed(plate, l, session)
			}
			if ok, err := s.repos.PaymentRequest.MarkStatus(old.ID, domain.PaymentRequestPending, domain.PaymentRequestExpired); err != nil {
				return nil, err
			} else if !ok {
				if cur, err := s.repos.PaymentRequest.GetByID(old.ID); err == nil && cur.Status == domain.PaymentRequestPaid {
					return s.exitAlreadyClosed(plate, l, session)
				}
			}
		}
		log.Printf("[ANPR] %s: sessiya %d soatdan ortiq faol qolgan (kirish %s) — bepul chiqariladi\n",
			plate, s.cfg.StaleSessionHours, session.EntryTime.Format("2006-01-02 15:04"))
		calc = FeeCalculationResult{DurationMin: durationMin,
			Description: fmt.Sprintf("%d soatdan ortiq faol qolgan sessiya — bepul", s.cfg.StaleSessionHours)}
		session.CalculatedFee, session.DiscountAmount, session.FinalFee = 0, 0, 0
		session.Notes += fmt.Sprintf(" [%d soatdan ortiq faol qolgan — chiqishda bepul chiqarildi]", s.cfg.StaleSessionHours)
	}
	session.UpdatedAt = time.Now()
	session.Payments = nil
	if note := fmt.Sprintf(" [Chiqishda %s deb o'qildi]", l.readAs); l.readAs != "" && !strings.Contains(session.Notes, note) {
		session.Notes += note
	}

	// Case 1: nothing to pay
	if session.FinalFee == 0 {
		session.Status = domain.SessionCompleted
		if ok, err := s.repos.ParkingSession.UpdateIfActive(session); err != nil {
			return nil, err
		} else if !ok {
			return s.exitAlreadyClosed(plate, l, session)
		}
		opened, barrierErr := s.openLane(l, fmt.Sprintf("Chiqish ruxsat etildi (%s): %s", calc.Description, plate))
		s.hub.Broadcast(WSEventExit, session)
		s.broadcastOccupancy(l.branch)
		s.showLetOut(l.cam, opened, DisplayState{State: DisplayFree, PlateNumber: plate, EntryTime: &session.EntryTime,
			ExitTime: session.ExitTime, DurationMin: durationMin, CalculatedFee: calc.CalculatedFee,
			DiscountAmount: calc.DiscountAmount, Description: calc.Description, Message: "Oq yo'l!"})

		log.Printf("[ANPR] EXIT FREE: %s (Duration: %d min, barrier opened: %v)\n", plate, durationMin, opened)
		msg := fmt.Sprintf("Chiqish tasdiqlandi. %s.", calc.Description)
		if !opened {
			msg = "Chiqish tasdiqlandi, lekin " + barrierErr
		}
		return &ANPRProcessResult{
			Session:       session,
			BarrierOpened: opened,
			BarrierError:  barrierErr,
			Message:       msg,
		}, nil
	}

	// Case 2: payment required — barrier stays closed until paid.
	if ok, err := s.repos.ParkingSession.UpdateIfActive(session); err != nil {
		return nil, err
	} else if !ok {
		return s.exitAlreadyClosed(plate, l, session)
	}
	s.hub.Broadcast(WSEventExit, session)

	res := &ANPRProcessResult{
		Session:         session,
		RequiresPayment: true,
		AmountDue:       session.FinalFee,
		Message:         fmt.Sprintf("To'lov talab qilinadi: %.0f so'm (%s)", session.FinalFee, calc.Description),
	}

	disp := DisplayState{
		State:          DisplayPaymentRequired,
		PlateNumber:    plate,
		EntryTime:      &session.EntryTime,
		ExitTime:       session.ExitTime,
		DurationMin:    durationMin,
		CalculatedFee:  calc.CalculatedFee,
		DiscountAmount: calc.DiscountAmount,
		Amount:         session.FinalFee,
		Description:    calc.Description,
		Message:        "QR kod tayyorlanmoqda...",
	}

	// The Munis call takes up to 15 s. The car takes the lane first, so a cash
	// payment or a manual open meanwhile finds it at the barrier. Its own QR,
	// if already up, stays.
	waiting := func(cur DisplayState) bool {
		return cur.State == DisplayPaymentRequired && cur.PlateNumber == plate
	}
	s.display.Update(l.cam, func(cur DisplayState) (DisplayState, bool) {
		if waiting(cur) {
			cur.heldSince = time.Time{} // just read: the hold starts again
			// This call renews the QR: a failed reissueIfDisplayed must not
			// replace the screen meanwhile.
			cur.PaymentRequestID = nil
			return cur, true
		}
		return disp, true
	})
	disp.Message = "QR kodni skanerlab to'lang"

	pr, qrErr := s.qrSvc.RequestForSession(session, l.camID)
	if now, err := s.repos.ParkingSession.GetByID(session.ID); err == nil && now.Status != domain.SessionActive {
		// Closed during the call: cash, the expired QR paid at the last second
		// (the payment updates the monitor itself), or by hand in the panel
		// (nothing does, and the barrier is still closed).
		if pr != nil {
			_, _ = s.repos.PaymentRequest.MarkStatus(pr.ID, domain.PaymentRequestPending, domain.PaymentRequestCancelled)
		}
		s.display.Update(l.cam, func(cur DisplayState) (DisplayState, bool) {
			cur.QRPayload, cur.PaymentRequestID, cur.ExpiresAt = "", nil, nil
			cur.Message = waitForBarrierMsg
			return cur, waiting(cur)
		})
		res.Session = now
		res.RequiresPayment = false
		res.AmountDue = 0
		res.Message = alreadyClosedMsg
		return res, nil
	}
	switch {
	case qrErr == nil && pr != nil && pr.Status == domain.PaymentRequestPaid:
		// The money arrived but the session could not be closed.
		res.RequiresPayment = false
		res.Message = "To'lov allaqachon qabul qilingan"
		disp.Message = "To'lov qabul qilindi. Operatorga murojaat qiling."
	case qrErr == nil && pr != nil:
		res.PaymentRequest = pr
		disp.QRPayload = pr.QRPayload
		disp.PaymentRequestID = &pr.ID
		disp.ExpiresAt = &pr.ExpiresAt
		disp.Amount = pr.Amount
	case errors.Is(qrErr, ErrQRDisabled):
		disp.Message = "Iltimos, to'lovni kassada amalga oshiring"
	default:
		log.Printf("[ANPR] %s: QR yaratilmadi: %v\n", plate, qrErr)
		disp.Message = "QR vaqtincha mavjud emas. To'lovni kassada amalga oshiring"
	}
	// Not if the car was paid for or let out meanwhile.
	s.display.SetIf(l.cam, waiting, disp)

	log.Printf("[ANPR] EXIT PAYMENT REQUIRED: %s (Amount due: %.0f UZS)\n", plate, session.FinalFee)
	return res, nil
}

const (
	waitForBarrierMsg = "Shlagbaum ochilishini kuting. Ochilmasa, operatorga murojaat qiling."
	alreadyClosedMsg  = "Sessiya allaqachon yopilgan, to'lov talab qilinmaydi"
)

// Uzbek plate formats (as capture-service's normalizer): private
// 01A123BC, legal 01123ABC, special 01H012727, two-row (motorcycle /
// trailer, region + number + letters) 01123AA; without a region: diplomatic
// D/T/X 000000, CMD 0000, UN 0000.
// The two-row form is the motorcycle plate only (3 digits + 2 letters): a
// wider "digits then letters" shape also matches a one-row plate read
// without its last letter, which must not be let out free as unknown.
var uzbekPlateRe = regexp.MustCompile(`^(\d{2}([A-Z]\d{3}[A-Z]{2}|\d{3}[A-Z]{3}|[A-Z]{1,2}\d{4,6}|\d{3}[A-Z]{2})|[DTX]\d{6}|CMD\d{4}|UN\d{4})$`)

func isUzbekPlate(p string) bool { return uzbekPlateRe.MatchString(p) }

// letOutUnknown opens the exit for a car with no recorded entry
// (EXIT_OPEN_UNKNOWN). A closed, free session is written for it: the operator
// sees which cars left without an entry, and a second read of the car is
// handled like any car let out (handleExit: skipped while the arm is still up,
// let out again after that).
func (s *anprService) letOutUnknown(plate string, l laneCtx, snapshotPath string, exitTime time.Time) *ANPRProcessResult {
	ses := &domain.ParkingSession{
		ID:           uuid.New(),
		SessionCode:  generateSessionCode(),
		BranchID:     l.branch.ID,
		PlateNumber:  plate,
		EntryTime:    exitTime,
		ExitTime:     &exitTime,
		ExitCameraID: l.camID,
		ExitSnapshot: snapshotPath,
		Status:       domain.SessionCompleted,
		Notes:        " [Kirish qayd etilmagan — chiqishda bepul ochildi]",
		CreatedAt:    exitTime,
		UpdatedAt:    time.Now(),
	}
	if tariff, err := s.repos.Tariff.GetDefault(); err == nil && tariff != nil {
		ses.TariffID = tariff.ID
	}
	if err := s.repos.ParkingSession.Create(ses); err != nil {
		// The car is still let out: a stuck car is the worse failure.
		log.Printf("[ANPR] %s: kirishsiz chiqish yozuvi saqlanmadi: %v\n", plate, err)
		ses = nil
	}
	opened, barrierErr := s.openLane(l, "Kirish qayd etilmagan, bepul chiqish: "+plate)
	log.Printf("[ANPR] EXIT UNKNOWN: %s — kirish qayd etilmagan, bepul chiqarildi (barrier opened: %v)\n", plate, opened)
	s.hub.Broadcast(WSEventExitUnknown, map[string]interface{}{
		"plate_number":   plate,
		"branch_id":      l.branch.ID,
		"camera_id":      l.camID,
		"snapshot":       snapshotPath,
		"time":           exitTime,
		"barrier_opened": opened,
	})
	s.showLetOut(l.cam, opened, DisplayState{State: DisplayFree, PlateNumber: plate, ExitTime: &exitTime,
		Message: "Oq yo'l!"})
	msg := "Kirish qayd etilmagan — shlagbaum ochildi (bepul)"
	if !opened {
		msg = "Kirish qayd etilmagan, lekin shlagbaum ochilmadi: " + barrierErr
	}
	return &ANPRProcessResult{Session: ses, BarrierOpened: opened, BarrierError: barrierErr, Message: msg}
}

// letOutPaid opens the lane for a car whose session is closed already.
func (s *anprService) letOutPaid(plate string, l laneCtx, closed *domain.ParkingSession) *ANPRProcessResult {
	opened, barrierErr := s.openLane(l, "Oldindan to'langan: "+plate)
	s.showLetOut(l.cam, opened, DisplayState{State: DisplayPaid, PlateNumber: plate, EntryTime: &closed.EntryTime,
		ExitTime: closed.ExitTime, DurationMin: closed.DurationMin, Amount: closed.FinalFee,
		Message: "To'lov qilingan. Yo'lingiz ochiq!"})
	msg := "Sessiya oldindan to'langan, shlagbaum ochildi"
	if !opened {
		msg = "Sessiya oldindan to'langan, lekin " + barrierErr
	}
	return &ANPRProcessResult{Session: closed, BarrierOpened: opened, BarrierError: barrierErr, Message: msg}
}

// exitAlreadyClosed: session was closed while this read of its car was being
// handled, so the car stands at the barrier and must not be asked to pay (again).
func (s *anprService) exitAlreadyClosed(plate string, l laneCtx, session *domain.ParkingSession) (*ANPRProcessResult, error) {
	closed, err := s.repos.ParkingSession.GetByID(session.ID)
	if err != nil {
		return nil, err
	}
	log.Printf("[ANPR] %s: sessiya shu payt yopildi (%s), qayta to'lov so'ralmaydi\n", plate, closed.SessionCode)

	paid := len(closed.Payments) > 0
	// The payment is opening this lane right now. A second open could land
	// late, when the next car stands at the barrier.
	paymentOpens := paid && l.camID != nil && closed.ExitCameraID != nil && *closed.ExitCameraID == *l.camID
	// Closed by hand with a fee due: only the operator lets it out.
	byHand := !paid && session.FinalFee > 0
	if !paymentOpens && !byHand {
		return s.letOutPaid(plate, l, closed), nil
	}

	// The car holds the lane until then, unless the payment has already
	// put its result on the monitor.
	s.display.Update(l.cam, func(cur DisplayState) (DisplayState, bool) {
		done := cur.PlateNumber == plate && (cur.State == DisplayPaid || cur.State == DisplayError)
		return DisplayState{State: DisplayPaymentRequired, PlateNumber: plate, EntryTime: &closed.EntryTime,
			ExitTime: closed.ExitTime, DurationMin: closed.DurationMin, Amount: session.FinalFee,
			Message: waitForBarrierMsg}, !done
	})
	return &ANPRProcessResult{Session: closed, Message: alreadyClosedMsg}, nil
}

// showLetOut shows st for a car that owes nothing. If its barrier failed to
// open, the car is still there: it keeps the lane for a while, or the next
// car's payment would let it out instead.
func (s *anprService) showLetOut(cam *domain.Camera, opened bool, st DisplayState) {
	if opened {
		s.display.ForgetHeldPayment(cam, st.PlateNumber)
	} else {
		s.display.NoteHeldPayment(cam, st.PlateNumber)
		st.State, st.stuck = DisplayError, true
		st.Message = "Shlagbaum ochilmadi. Operatorga murojaat qiling."
	}
	s.display.Set(cam, st)
}

func (s *anprService) saveSnapshotBytes(plate string, data []byte) (string, error) {
	filename := fmt.Sprintf("%s_%d.jpg", plate, time.Now().UnixNano())
	if err := os.WriteFile(filepath.Join(s.uploadDir, filename), data, 0644); err != nil {
		return "", err
	}
	return "/uploads/" + filename, nil
}

func (s *anprService) saveSnapshot(plate, base64Data string) (string, error) {
	// Strip prefix if exists
	parts := strings.Split(base64Data, ",")
	rawData := parts[len(parts)-1]

	decoded, err := base64.StdEncoding.DecodeString(rawData)
	if err != nil {
		// Try hex if not standard base64
		decoded, err = hex.DecodeString(rawData)
		if err != nil {
			return "", err
		}
	}

	filename := fmt.Sprintf("%s_%d.jpg", plate, time.Now().UnixNano())
	fullPath := filepath.Join(s.uploadDir, filename)
	if err := os.WriteFile(fullPath, decoded, 0644); err != nil {
		return "", err
	}

	return "/uploads/" + filename, nil
}

// NormalizePlate upper-cases and keeps only latin letters and digits
// ("01 A 777 AA", "01-A777AA|" → "01A777AA").
func NormalizePlate(p string) string {
	var b strings.Builder
	for _, r := range strings.ToUpper(p) {
		if (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func generateSessionCode() string {
	dateStr := time.Now().Format("20060102")
	// 4 random bytes: 2 bytes collided with the unique index after a few
	// hundred sessions a day (birthday bound) and made the entry fail.
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	randHex := strings.ToUpper(hex.EncodeToString(b))
	return fmt.Sprintf("PK-%s-%s", dateStr, randHex)
}
