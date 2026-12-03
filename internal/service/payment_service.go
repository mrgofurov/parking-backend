package service

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/smart-parking/parking-backend/internal/domain"
	"github.com/smart-parking/parking-backend/internal/repository"
)

type ProcessPaymentRequest struct {
	SessionID      uuid.UUID            `json:"session_id"`
	Amount         float64              `json:"amount"`
	PaymentMethod  domain.PaymentMethod `json:"payment_method"` // CASH, CARD, QR
	TransactionRef string               `json:"transaction_ref,omitempty"`
	OperatorID     *uuid.UUID           `json:"operator_id,omitempty"`
	OperatorName   string               `json:"operator_name,omitempty"`
}

type ReceiptData struct {
	ReceiptNumber  string               `json:"receipt_number"`
	ParkingName    string               `json:"parking_name"`
	Address        string               `json:"address"`
	PlateNumber    string               `json:"plate_number"`
	SessionCode    string               `json:"session_code"`
	EntryTime      time.Time            `json:"entry_time"`
	ExitTime       time.Time            `json:"exit_time"`
	DurationMin    int                  `json:"duration_min"`
	CalculatedFee  float64              `json:"calculated_fee"`
	DiscountAmount float64              `json:"discount_amount"`
	PaidAmount     float64              `json:"paid_amount"`
	PaymentMethod  domain.PaymentMethod `json:"payment_method"`
	OperatorName   string               `json:"operator_name"`
	PaidAt         time.Time            `json:"paid_at"`
	QRData         string               `json:"qr_data"`
}

type PaymentService interface {
	ProcessPayment(req *ProcessPaymentRequest) (*domain.Payment, error)
	// CompleteSessionPayment records a payment, closes the session, opens the
	// exit barrier of the lane the car stands at and updates its display.
	CompleteSessionPayment(sessionID uuid.UUID, in CompletePaymentInput) (*domain.Payment, error)
	GetReceipt(paymentID uuid.UUID) (*ReceiptData, error)
	ListPayments(page, limit int) ([]domain.Payment, int64, error)
}

type CompletePaymentInput struct {
	Amount           float64
	Method           domain.PaymentMethod
	TransactionRef   string
	OperatorID       *uuid.UUID
	OperatorName     string
	PaymentRequestID *uuid.UUID // set when paid through a QR request
}

type paymentService struct {
	repos      *repository.RepositoryContainer
	barrierSvc BarrierService
	display    *DisplayService
	hub        *WebSocketHub
	mu         sync.Mutex
}

func NewPaymentService(
	repos *repository.RepositoryContainer,
	barrierSvc BarrierService,
	display *DisplayService,
	hub *WebSocketHub,
) PaymentService {
	return &paymentService{
		repos:      repos,
		barrierSvc: barrierSvc,
		display:    display,
		hub:        hub,
	}
}

func (s *paymentService) ProcessPayment(req *ProcessPaymentRequest) (*domain.Payment, error) {
	if req.PaymentMethod == "" {
		req.PaymentMethod = domain.PaymentCash
	}
	if req.Amount < 0 {
		return nil, errors.New("to'lov summasi manfiy bo'lishi mumkin emas")
	}
	return s.CompleteSessionPayment(req.SessionID, CompletePaymentInput{
		Amount:         req.Amount,
		Method:         req.PaymentMethod,
		TransactionRef: req.TransactionRef,
		OperatorID:     req.OperatorID,
		OperatorName:   req.OperatorName,
	})
}

func (s *paymentService) CompleteSessionPayment(sessionID uuid.UUID, in CompletePaymentInput) (*domain.Payment, error) {
	// Serialise completions so an operator payment and a QR payment arriving at
	// the same moment cannot both close the session.
	s.mu.Lock()
	defer s.mu.Unlock()

	session, err := s.repos.ParkingSession.GetByID(sessionID)
	if err != nil {
		return nil, errors.New("sessiya topilmadi")
	}

	if session.Status == domain.SessionCompleted || session.Status == domain.SessionPaid {
		return nil, errors.New("bu sessiya uchun to'lov allaqachon amalga oshirilgan")
	}
	if session.Status == domain.SessionCancelled {
		return nil, errors.New("sessiya bekor qilingan")
	}

	now := time.Now()
	payment := &domain.Payment{
		ID:             uuid.New(),
		SessionID:      session.ID,
		Amount:         in.Amount,
		PaymentMethod:  in.Method,
		TransactionRef: in.TransactionRef,
		OperatorID:     in.OperatorID,
		OperatorName:   in.OperatorName,
		ReceiptNumber:  generateReceiptNumber(),
		PaidAt:         now,
		CreatedAt:      now,
	}

	if err := s.repos.Payment.Create(payment); err != nil {
		return nil, fmt.Errorf("to'lovni saqlashda xatolik: %w", err)
	}

	session.Status = domain.SessionCompleted
	if session.ExitTime == nil {
		session.ExitTime = &now
		session.DurationMin = int(now.Sub(session.EntryTime).Minutes())
	}
	session.FinalFee = in.Amount
	session.UpdatedAt = now
	session.Payments = nil
	if err := s.repos.ParkingSession.Update(session); err != nil {
		log.Printf("[Payment] Session %s update failed after payment %s: %v\n", session.SessionCode, payment.ReceiptNumber, err)
	}

	// Any other QR still waiting for this session is now void.
	if pending, err := s.repos.PaymentRequest.GetPendingBySession(session.ID); err == nil && pending != nil {
		if in.PaymentRequestID == nil || pending.ID != *in.PaymentRequestID {
			_, _ = s.repos.PaymentRequest.MarkStatus(pending.ID, domain.PaymentRequestPending, domain.PaymentRequestCancelled)
		}
	}

	// Occupancy of the session's branch
	if branch, err := s.repos.Branch.GetByID(session.BranchID); err == nil {
		activeCount, _ := s.repos.ParkingSession.CountActiveByBranch(&branch.ID)
		_ = s.repos.Branch.UpdateOccupiedSpaces(branch.ID, int(activeCount))
		s.hub.Broadcast(WSEventOccupancyUpdate, map[string]interface{}{
			"branch_id":        branch.ID,
			"occupied_spaces":  activeCount,
			"total_spaces":     branch.TotalSpaces,
			"available_spaces": branch.TotalSpaces - int(activeCount),
		})
	}

	// Open the exit barrier of the lane the car was seen at.
	var exitCam *domain.Camera
	var barrierID *uuid.UUID
	if session.ExitCameraID != nil {
		if cam, err := s.repos.Camera.GetByID(*session.ExitCameraID); err == nil {
			exitCam = cam
			barrierID = cam.BarrierID
		}
	} else if cam := s.exitShowing(session); cam != nil {
		exitCam, barrierID = cam, cam.BarrierID
	}
	// Another known car stands at this exit with its own unpaid QR (this car
	// is queued behind it, already gone, or still parked): opening now would
	// let that car out unpaid. The money is kept and the session closed; this
	// car is let out by the exit lane queue / grace path when its turn comes.
	blocker, lane := s.exitBlockedByOther(session, exitCam, barrierID)
	hold := func() {
		s.display.NoteHeldPayment(lane, session.PlateNumber)
		log.Printf("[Payment] %s to'landi, lekin chiqishda %s turibdi — shlagbaum ochilmadi\n", session.PlateNumber, blocker)
		s.hub.Broadcast(WSEventPayment, payment)
		s.hub.Broadcast(WSEventExit, session)
		s.hub.Broadcast(WSEventBarrierHeld, map[string]interface{}{
			"plate_number": session.PlateNumber,
			"blocked_by":   blocker,
			"branch_id":    session.BranchID,
		})
	}
	// Except when this car's own QR screen ended unpaid (timeout, lane clear)
	// and it now pays that QR: it is the one at the barrier, the car with the
	// QR on the monitor stands behind it and gets its screen back.
	inFront := in.PaymentRequestID != nil && s.display.EndedUnpaid(exitCam, session.PlateNumber)
	if blocker != "" && !inFront {
		hold()
		return payment, nil
	}

	reason := fmt.Sprintf("To'lov qilindi (%.0f UZS, %s): %s", in.Amount, in.Method, session.PlateNumber)
	barrierErr := s.barrierSvc.OpenForLane(session.BranchID, domain.DirectionExit, barrierID, reason)

	if exitCam != nil && s.display != nil {
		msg := "To'lov muvaffaqiyatli amalga oshirildi. Yo'lingiz ochiq!"
		state := DisplayPaid
		if barrierErr != nil {
			msg = "To'lov qabul qilindi. Shlagbaum ochilmadi — operatorga murojaat qiling."
			state = DisplayError
			s.display.NoteHeldPayment(exitCam, session.PlateNumber)
		}
		st := DisplayState{
			State:          state,
			PlateNumber:    session.PlateNumber,
			EntryTime:      &session.EntryTime,
			ExitTime:       session.ExitTime,
			DurationMin:    session.DurationMin,
			CalculatedFee:  session.CalculatedFee,
			DiscountAmount: session.DiscountAmount,
			Amount:         in.Amount,
			Message:        msg,
		}
		s.display.Update(exitCam, func(cur DisplayState) (DisplayState, bool) {
			if barrierErr != nil {
				// Still at the barrier: it keeps the lane, and a car behind it
				// whose QR was up waits again. Otherwise it drove away before it
				// was paid for and must not take the lane from another car.
				if blocks(&cur) && cur.PlateNumber != session.PlateNumber && !inFront {
					return st, false
				}
				st.stuck = inFront || blocks(&cur)
			}
			return st, true
		})
	}

	s.hub.Broadcast(WSEventPayment, payment)
	s.hub.Broadcast(WSEventExit, session)

	log.Printf("[Payment] %s paid %.0f UZS via %s (receipt %s)\n", session.PlateNumber, in.Amount, in.Method, payment.ReceiptNumber)
	return payment, nil
}

func (s *paymentService) GetReceipt(paymentID uuid.UUID) (*ReceiptData, error) {
	payment, err := s.repos.Payment.GetByID(paymentID)
	if err != nil {
		return nil, errors.New("to'lov topilmadi")
	}

	session, err := s.repos.ParkingSession.GetByID(payment.SessionID)
	if err != nil {
		return nil, errors.New("bog'langan sessiya topilmadi")
	}

	branch, _ := s.repos.Branch.GetByID(session.BranchID)
	branchName := "Smart Parking"
	address := "Toshkent shahri"
	if branch != nil {
		branchName = branch.Name
		address = branch.Address
	}

	exitTime := payment.PaidAt
	if session.ExitTime != nil {
		exitTime = *session.ExitTime
	}

	qrData := fmt.Sprintf("VERIFY:%s:%s:%.0fUZS:%s", payment.ReceiptNumber, session.PlateNumber, payment.Amount, payment.PaidAt.Format(time.RFC3339))

	return &ReceiptData{
		ReceiptNumber:  payment.ReceiptNumber,
		ParkingName:    branchName,
		Address:        address,
		PlateNumber:    session.PlateNumber,
		SessionCode:    session.SessionCode,
		EntryTime:      session.EntryTime,
		ExitTime:       exitTime,
		DurationMin:    session.DurationMin,
		CalculatedFee:  session.CalculatedFee,
		DiscountAmount: session.DiscountAmount,
		PaidAmount:     payment.Amount,
		PaymentMethod:  payment.PaymentMethod,
		OperatorName:   payment.OperatorName,
		PaidAt:         payment.PaidAt,
		QRData:         qrData,
	}, nil
}

func (s *paymentService) ListPayments(page, limit int) ([]domain.Payment, int64, error) {
	return s.repos.Payment.List(page, limit)
}

func generateReceiptNumber() string {
	dateStr := time.Now().Format("20060102")
	b := make([]byte, 3)
	_, _ = rand.Read(b)
	randHex := strings.ToUpper(hex.EncodeToString(b))
	return fmt.Sprintf("RCP-%s-%s", dateStr, randHex)
}

// exitShowing finds the exit lane whose screen waits for this car, for a
// session on which the exit could not be saved (see anprService.retryQueued).
func (s *paymentService) exitShowing(session *domain.ParkingSession) *domain.Camera {
	if s.display == nil {
		return nil
	}
	cams, err := s.repos.Camera.ListByBranch(session.BranchID)
	if err != nil {
		return nil
	}
	for i := range cams {
		if cams[i].Direction == domain.DirectionExit && s.display.BlockedBy(&cams[i]) == session.PlateNumber {
			return &cams[i]
		}
	}
	return nil
}

// exitBlockedByOther returns the plate of another known car whose unpaid QR
// (or failed-barrier screen) is up at the exit lane this payment would open,
// or "". exitCam is the lane the paying car was seen at; without one, every
// exit lane of the branch that shares the barrier OpenForLane would pick.
func (s *paymentService) exitBlockedByOther(session *domain.ParkingSession, exitCam *domain.Camera, barrierID *uuid.UUID) (string, *domain.Camera) {
	if s.display == nil {
		return "", nil
	}
	other := func(cam *domain.Camera) string {
		if p := s.display.BlockedBy(cam); p != "" && p != session.PlateNumber {
			return p
		}
		return ""
	}
	if exitCam != nil {
		if p := other(exitCam); p != "" {
			return p, exitCam
		}
		return "", nil
	}
	target, err := s.barrierSvc.ResolveLaneBarrier(session.BranchID, domain.DirectionExit, barrierID)
	if err != nil || target == nil {
		return "", nil
	}
	cams, err := s.repos.Camera.ListByBranch(session.BranchID)
	if err != nil {
		return "", nil
	}
	for i := range cams {
		cam := &cams[i]
		if cam.Direction != domain.DirectionExit {
			continue
		}
		if b, err := s.barrierSvc.ResolveLaneBarrier(cam.BranchID, domain.DirectionExit, cam.BarrierID); err != nil || b == nil || b.ID != target.ID {
			continue
		}
		if p := other(cam); p != "" {
			return p, cam
		}
	}
	return "", nil
}
