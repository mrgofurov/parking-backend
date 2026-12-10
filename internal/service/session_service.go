package service

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/smart-parking/parking-backend/internal/domain"
	"github.com/smart-parking/parking-backend/internal/repository"
	"gorm.io/gorm"
)

type SessionService interface {
	ListSessions(filter repository.SessionFilter) ([]domain.ParkingSession, int64, error)
	GetSessionByID(id uuid.UUID) (*domain.ParkingSession, error)
	ManualClose(sessionID uuid.UUID, reason string) error
	RecalculateFee(sessionID uuid.UUID) (*domain.ParkingSession, error)
	GetVehicleHistory(plate string) ([]domain.ParkingSession, error)
	// CancelStale cancels sessions open longer than maxAge (see staleSweep).
	CancelStale(maxAge time.Duration) (int, error)
	// RunStaleSweep calls CancelStale every `every` until ctx ends.
	RunStaleSweep(ctx context.Context, maxAge, every time.Duration)
}

type sessionService struct {
	repos      *repository.RepositoryContainer
	tariffSvc  TariffService
	barrierSvc BarrierService
	hub        *WebSocketHub
	display    *DisplayService // nil in tests that don't need lane monitors
	// staleAfter: STALE_SESSION_HOURS as given to RunStaleSweep (0 = off).
	staleAfter atomic.Int64
}

func NewSessionService(
	repos *repository.RepositoryContainer,
	tariffSvc TariffService,
	barrierSvc BarrierService,
	hub *WebSocketHub,
	display *DisplayService,
) SessionService {
	return &sessionService{
		repos:      repos,
		tariffSvc:  tariffSvc,
		barrierSvc: barrierSvc,
		hub:        hub,
		display:    display,
	}
}

func (s *sessionService) ListSessions(filter repository.SessionFilter) ([]domain.ParkingSession, int64, error) {
	return s.repos.ParkingSession.List(filter)
}

func (s *sessionService) GetSessionByID(id uuid.UUID) (*domain.ParkingSession, error) {
	return s.repos.ParkingSession.GetByID(id)
}

func (s *sessionService) ManualClose(sessionID uuid.UUID, reason string) error {
	session, err := s.repos.ParkingSession.GetByID(sessionID)
	if err != nil {
		return errors.New("sessiya topilmadi")
	}

	if session.Status == domain.SessionCompleted || session.Status == domain.SessionCancelled {
		return errors.New("sessiya allaqachon yopilgan")
	}

	now := time.Now()
	session.Status = domain.SessionCompleted
	if session.ExitTime == nil {
		session.ExitTime = &now
		session.DurationMin = int(now.Sub(session.EntryTime).Minutes())
	}
	session.Notes = session.Notes + " [Operator tomonidan qo'lda yopildi: " + reason + "]"
	session.UpdatedAt = now
	session.Payments = nil

	if err := s.repos.ParkingSession.Update(session); err != nil {
		return err
	}

	// Any QR still shown for this session is void now.
	if pending, err := s.repos.PaymentRequest.GetPendingBySession(session.ID); err == nil && pending != nil {
		_, _ = s.repos.PaymentRequest.MarkStatus(pending.ID, domain.PaymentRequestPending, domain.PaymentRequestCancelled)
	}
	// ...and so is its payment screen. The monitor state lives in memory: a
	// closed session's QR used to stay up (refresh included) until the 15 min
	// fallback (2026-12-07).
	s.withdrawQROf(session)

	// Decrement occupancy
	branch, _ := s.repos.Branch.GetByID(session.BranchID)
	if branch != nil {
		activeCount, _ := s.repos.ParkingSession.CountActiveByBranch(&branch.ID)
		_ = s.repos.Branch.UpdateOccupiedSpaces(branch.ID, int(activeCount))

		s.hub.Broadcast(WSEventOccupancyUpdate, map[string]interface{}{
			"branch_id":        branch.ID,
			"occupied_spaces":  activeCount,
			"total_spaces":     branch.TotalSpaces,
			"available_spaces": branch.TotalSpaces - int(activeCount),
		})
	}

	s.hub.Broadcast(WSEventExit, session)
	return nil
}

func (s *sessionService) RecalculateFee(sessionID uuid.UUID) (*domain.ParkingSession, error) {
	session, err := s.repos.ParkingSession.GetByID(sessionID)
	if err != nil {
		return nil, errors.New("sessiya topilmadi")
	}

	now := time.Now()
	durationMin := int(now.Sub(session.EntryTime).Minutes())
	if durationMin < 1 {
		durationMin = 1
	}

	calc := s.tariffSvc.CalculateFee(session.Tariff, session.Client, durationMin)
	// Left open longer than STALE_SESSION_HOURS: the exit lets the car out
	// free (handleExit), so the panel must not quote the tariff either.
	if age := time.Duration(s.staleAfter.Load()); age > 0 && session.Status == domain.SessionActive && now.Sub(session.EntryTime) > age {
		calc = FeeCalculationResult{}
	}
	session.DurationMin = durationMin
	session.CalculatedFee = calc.CalculatedFee
	session.DiscountAmount = calc.DiscountAmount
	session.FinalFee = calc.FinalFee

	return session, nil
}

func (s *sessionService) GetVehicleHistory(plate string) ([]domain.ParkingSession, error) {
	return s.repos.ParkingSession.GetVehicleHistory(plate)
}

// withdrawQROf takes the QR off any lane monitor of the session's branch that
// is waiting for its car and asks the driver to wait for the barrier. The
// lane stays held — the same as a session closed by hand while its car was
// being read (exitAlreadyClosed): the car may still stand there, and the cars
// queued behind must not take their turn before the operator lets it out
// (manual open), the camera reports it gone (lane-clear) or the operator
// clears the screen.
func (s *sessionService) withdrawQROf(session *domain.ParkingSession) {
	if s.display == nil {
		return
	}
	cams, err := s.repos.Camera.ListByBranch(session.BranchID)
	if err != nil {
		return
	}
	plate := NormalizePlate(session.PlateNumber)
	for i := range cams {
		cam := &cams[i]
		if s.display.Update(cam, func(cur DisplayState) (DisplayState, bool) {
			if !isBusy(cur.State) || NormalizePlate(cur.PlateNumber) != plate {
				return cur, false
			}
			cur.QRPayload, cur.PaymentRequestID, cur.ExpiresAt = "", nil, nil
			cur.Message = waitForBarrierMsg
			return cur, true
		}) {
			log.Printf("[Display] %s: %s sessiyasi qo'lda yopildi — QR olib tashlandi, shlagbaum kutilmoqda\n", cam.Code, session.PlateNumber)
		}
	}
}

// Sessions left open for good.
//
// A car whose exit was never recorded (misread at the exit and let out by
// hand, a passing car or the camera's own on-screen text read at the entry —
// "CAMERA01" on 2026-12-08) keeps an ACTIVE session forever: it inflates the
// occupancy, and its plate gets in the way of matching misread exit plates.
// Such sessions are CANCELLED, not COMPLETED: no money was taken, and a
// completed session would count as revenue in the reports.
//
// A session whose car is at an exit right now is left alone: it was read at an
// exit within the last hour, has a PENDING QR, or is on a lane monitor. Its
// car is let out free whenever it turns up (business rule 2026-12-10): the
// exit read reopens the cancelled session to record the exit on it
// (anprService.activeOrRevived), and handleExit charges nothing for a session
// that old. Read at an entry instead, it starts a new session (handleEntry).

const staleSweepBatch = 500

func (s *sessionService) CancelStale(maxAge time.Duration) (int, error) {
	if maxAge <= 0 {
		return 0, nil
	}
	now := time.Now()
	sessions, err := s.repos.ParkingSession.ListActiveEnteredBefore(now.Add(-maxAge), staleSweepBatch)
	if err != nil {
		return 0, err
	}
	note := fmt.Sprintf(" [Avtomatik bekor qilindi: %.0f soatdan ortiq faol qoldi, chiqish qayd etilmagan]", maxAge.Hours())
	exitBefore := now.Add(-time.Hour)
	cancelled := 0
	branches := map[uuid.UUID]bool{}
	for i := range sessions {
		ses := &sessions[i]
		// Any PENDING QR, even past its expiry: the poll loop gives it a last
		// Munis check before EXPIRED, and money paid at the last second must
		// still find an open session. The next sweep takes the session.
		if _, err := s.repos.PaymentRequest.GetPendingBySession(ses.ID); !errors.Is(err, gorm.ErrRecordNotFound) {
			continue
		}
		if s.onMonitor(ses) {
			continue
		}
		// Read at an exit within the last hour (checked on the stored row):
		// its car may be standing there or waiting in the exit queue.
		ok, err := s.repos.ParkingSession.CancelStaleIfActive(ses.ID, note, now, exitBefore)
		if err != nil {
			return cancelled, err
		}
		if !ok {
			continue
		}
		cancelled++
		branches[ses.BranchID] = true
		log.Printf("[Session] %s (%s, kirish %s) avtomatik bekor qilindi: %.0f soatdan ortiq faol\n",
			ses.PlateNumber, ses.SessionCode, ses.EntryTime.Format("2006-01-02 15:04"), maxAge.Hours())
	}
	for id := range branches {
		s.broadcastOccupancy(id)
	}
	return cancelled, nil
}

func (s *sessionService) RunStaleSweep(ctx context.Context, maxAge, every time.Duration) {
	s.staleAfter.Store(int64(maxAge))
	if maxAge <= 0 || every <= 0 {
		return
	}
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		if n, err := s.CancelStale(maxAge); err != nil {
			log.Printf("[Session] eski sessiyalarni bekor qilishda xato: %v\n", err)
		} else if n > 0 {
			log.Printf("[Session] %d ta eski sessiya avtomatik bekor qilindi\n", n)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// onMonitor: some lane monitor of the session's branch shows its car.
func (s *sessionService) onMonitor(ses *domain.ParkingSession) bool {
	if s.display == nil {
		return false
	}
	cams, err := s.repos.Camera.ListByBranch(ses.BranchID)
	if err != nil {
		return true // can't tell: try again next sweep
	}
	plate := NormalizePlate(ses.PlateNumber)
	for i := range cams {
		if st := s.display.Get(&cams[i]); isBusy(st.State) && NormalizePlate(st.PlateNumber) == plate {
			return true
		}
	}
	return false
}

func (s *sessionService) broadcastOccupancy(branchID uuid.UUID) {
	branch, err := s.repos.Branch.GetByID(branchID)
	if err != nil || branch == nil {
		return
	}
	activeCount, _ := s.repos.ParkingSession.CountActiveByBranch(&branch.ID)
	_ = s.repos.Branch.UpdateOccupiedSpaces(branch.ID, int(activeCount))
	s.hub.Broadcast(WSEventOccupancyUpdate, map[string]interface{}{
		"branch_id":        branch.ID,
		"occupied_spaces":  activeCount,
		"total_spaces":     branch.TotalSpaces,
		"available_spaces": branch.TotalSpaces - int(activeCount),
	})
}
