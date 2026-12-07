package service

import (
	"errors"
	"log"
	"time"

	"github.com/google/uuid"
	"github.com/smart-parking/parking-backend/internal/domain"
	"github.com/smart-parking/parking-backend/internal/repository"
)

type SessionService interface {
	ListSessions(filter repository.SessionFilter) ([]domain.ParkingSession, int64, error)
	GetSessionByID(id uuid.UUID) (*domain.ParkingSession, error)
	ManualClose(sessionID uuid.UUID, reason string) error
	RecalculateFee(sessionID uuid.UUID) (*domain.ParkingSession, error)
	GetVehicleHistory(plate string) ([]domain.ParkingSession, error)
}

type sessionService struct {
	repos      *repository.RepositoryContainer
	tariffSvc  TariffService
	barrierSvc BarrierService
	hub        *WebSocketHub
	display    *DisplayService // nil in tests that don't need lane monitors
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
