package service

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log"
	"math/big"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/smart-parking/parking-backend/internal/config"
	"github.com/smart-parking/parking-backend/internal/domain"
	"github.com/smart-parking/parking-backend/internal/pkg/munis"
	"github.com/smart-parking/parking-backend/internal/repository"
)

const (
	QRModeLive = "live"
	QRModeMock = "mock"
	QRModeOff  = "off"

	ProviderMunis = "MUNIS"
	ProviderMock  = "MOCK"
	// ProviderClick: Munis is off, the request exists only so the driver can
	// pay it through Click (bill_number = Click transaction_param).
	ProviderClick = "CLICK"
)

var ErrQRDisabled = errors.New("QR to'lov (Munis) sozlanmagan")

// QRPaymentService issues Munis (UzQR) dynamic QR codes for exit payments and
// watches for the payment to arrive; on success the session is completed and
// the exit barrier opened via PaymentService.
type QRPaymentService interface {
	Mode() string
	// CanVerify: payments can be looked up in Munis (without it a paid QR is
	// never noticed and the barrier stays closed).
	CanVerify() bool
	// RequestForSession returns the pending QR for the session, creating one
	// when there is none (or the old one expired).
	RequestForSession(session *domain.ParkingSession, cameraID *uuid.UUID) (*domain.PaymentRequest, error)
	// Check asks Munis now. Unlike the background poll it also takes an
	// EXPIRED request (paid after its QR timed out): an operator is there.
	Check(id uuid.UUID) (*domain.PaymentRequest, error)
	MockPay(id uuid.UUID) (*domain.PaymentRequest, error)
	// DemoPay settles a MOCK request by its bill number (training QR scanned
	// with a phone). Only in mock mode.
	DemoPay(bill string) (*domain.PaymentRequest, error)
	// CompleteExternal settles a request paid through another channel
	// (Click). An EXPIRED request is still accepted: the money is real.
	CompleteExternal(id uuid.UUID, paid float64, ref, operatorName string) (*domain.PaymentRequest, error)
	Cancel(id uuid.UUID) (*domain.PaymentRequest, error)
	// IssueTest shows a real QR for amount on an exit lane's monitor, backed by
	// a throwaway session (plate TestPlate), to try the whole UzQR chain on
	// production with a small sum.
	IssueTest(cam *domain.Camera, amount float64, operatorName string) (*domain.PaymentRequest, error)
	List(status string, limit int) ([]domain.PaymentRequest, error)
	Run(ctx context.Context)
}

type qrPaymentService struct {
	repos      *repository.RepositoryContainer
	paymentSvc PaymentService
	display    *DisplayService
	client     *munis.Client
	mode       string
	// demoPayBase: mock mode training QR links here (cfg.DemoPayBaseURL)
	demoPayBase string
	clickOn     bool // Click can pay requests, so they are needed even with Munis off
	ttl         time.Duration
	poll        time.Duration
}

func NewQRPaymentService(cfg *config.Config, repos *repository.RepositoryContainer, paymentSvc PaymentService, display *DisplayService) QRPaymentService {
	client := munis.NewClient(munis.Config{
		ApiURL:      strings.TrimRight(cfg.MunisApiURL, "/"),
		Username:    cfg.MunisApiUsername,
		Password:    cfg.MunisApiPassword,
		QRApiURL:    strings.TrimRight(cfg.MunisQRApiURL, "/"),
		QRAuthToken: cfg.MunisQRAuthToken,
		OriginalQR:  cfg.MunisOriginalQR,
		ProxySecret: cfg.MunisProxySecret,
	})

	mode := strings.ToLower(strings.TrimSpace(cfg.MunisMode))
	switch mode {
	case QRModeMock, QRModeOff:
	case QRModeLive:
		if !client.CanGenerate() {
			log.Println("[QRPay] MUNIS_MODE=live, lekin MUNIS_QR_API_URL / MUNIS_QR_AUTH_TOKEN kiritilmagan — QR o'chirildi")
			mode = QRModeOff
		}
	default:
		if client.CanGenerate() {
			mode = QRModeLive
		} else {
			mode = QRModeOff
		}
	}
	if mode == QRModeLive && !client.CanVerify() {
		log.Println("[QRPay] OGOHLANTIRISH: MUNIS_API_URL / USERNAME / PASSWORD yo'q — to'lovni avtomatik tekshirib bo'lmaydi")
	}

	ttl := time.Duration(cfg.PaymentQRTTLMinutes) * time.Minute
	if ttl <= 0 {
		ttl = 15 * time.Minute
	}
	poll := time.Duration(cfg.PaymentPollSeconds) * time.Second
	if poll <= 0 {
		poll = 3 * time.Second
	}
	clickOn := ResolveClickMode(cfg) != ClickModeOff
	log.Printf("[QRPay] Rejim: %s, Click: %v (summa qotirilish muddati %s, tekshiruv har %s)\n", mode, clickOn, ttl, poll)
	if mode == QRModeMock && strings.TrimSpace(cfg.DemoPayBaseURL) != "" {
		log.Printf("[QRPay] Sinov QR: telefon %s/api/v1/demo-pay/<bill> havolasini ochsa to'lov qabul qilinadi\n", strings.TrimRight(cfg.DemoPayBaseURL, "/"))
	}

	return &qrPaymentService{
		repos:       repos,
		paymentSvc:  paymentSvc,
		display:     display,
		client:      client,
		mode:        mode,
		clickOn:     clickOn,
		demoPayBase: strings.TrimRight(strings.TrimSpace(cfg.DemoPayBaseURL), "/"),
		ttl:         ttl,
		poll:        poll,
	}
}

func (s *qrPaymentService) Mode() string { return s.mode }

func (s *qrPaymentService) CanVerify() bool { return s.mode == QRModeLive && s.client.CanVerify() }

const errVerifyNotConfigured = "To'lovni tekshirib bo'lmaydi: serverda MUNIS_API_USERNAME / MUNIS_API_PASSWORD kiritilmagan"

// newBillNumber: 15 digits (yyMMddHHmm + 5 random) — well under Munis' 25-char
// receiptNumber limit and numeric like magnitgo-crm's sale_number.
func newBillNumber() string {
	n, _ := rand.Int(rand.Reader, big.NewInt(100000))
	return fmt.Sprintf("%s%05d", time.Now().Format("0601021504"), n.Int64())
}

func (s *qrPaymentService) RequestForSession(session *domain.ParkingSession, cameraID *uuid.UUID) (*domain.PaymentRequest, error) {
	if s.mode == QRModeOff && !s.clickOn {
		return nil, ErrQRDisabled
	}
	amount := munis.ChargedSum(session.FinalFee)
	if amount <= 0 {
		return nil, errors.New("to'lov summasi 0")
	}

	// Reuse a still-valid QR: the amount is locked for its lifetime so a driver
	// who already scanned it is never asked for a different sum.
	if existing, err := s.repos.PaymentRequest.GetPendingBySession(session.ID); err == nil && existing != nil {
		if time.Now().Before(existing.ExpiresAt) {
			if cameraID != nil && (existing.CameraID == nil || *existing.CameraID != *cameraID) {
				existing.CameraID = cameraID
				existing.UpdatedAt = time.Now()
				_ = s.repos.PaymentRequest.Update(existing)
			}
			return existing, nil
		}
		// Expired: check one last time before replacing it.
		if checked, _ := s.checkOne(existing); checked != nil && checked.Status == domain.PaymentRequestPaid {
			return checked, nil
		}
		if _, err := s.repos.PaymentRequest.MarkStatus(existing.ID, domain.PaymentRequestPending, domain.PaymentRequestExpired); err != nil {
			log.Printf("[QRPay] %s: could not expire old QR %s: %v\n", session.PlateNumber, existing.BillNumber, err)
		}
	}

	now := time.Now()
	pr := &domain.PaymentRequest{
		ID:          uuid.New(),
		SessionID:   session.ID,
		BranchID:    session.BranchID,
		CameraID:    cameraID,
		PlateNumber: session.PlateNumber,
		BillNumber:  newBillNumber(),
		Amount:      amount,
		Status:      domain.PaymentRequestPending,
		ExpiresAt:   now.Add(s.ttl),
		CreatedAt:   now,
		UpdatedAt:   now,
	}

	switch s.mode {
	case QRModeOff: // Click only: no QR to show, the driver pays from the phone page
		pr.Provider = ProviderClick
	case QRModeMock:
		pr.Provider = ProviderMock
		pr.QRPayload = fmt.Sprintf("MOCK-UZQR|bill=%s|amount=%.0f|plate=%s", pr.BillNumber, amount, session.PlateNumber)
		if s.demoPayBase != "" {
			// Training: a phone camera opens this link and the bill is paid.
			pr.QRPayload = s.demoPayBase + "/api/v1/demo-pay/" + url.PathEscape(pr.BillNumber)
		}
	default:
		pr.Provider = ProviderMunis
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		qr, err := s.client.GenerateQR(ctx, amount, pr.BillNumber)
		if err != nil {
			return nil, fmt.Errorf("munis QR yaratilmadi: %w", err)
		}
		pr.QRPayload = qr
	}

	if err := s.repos.PaymentRequest.Create(pr); err != nil {
		return nil, fmt.Errorf("QR so'rovini saqlab bo'lmadi: %w", err)
	}
	log.Printf("[QRPay] %s: QR yaratildi bill=%s summa=%.0f (%s)\n", session.PlateNumber, pr.BillNumber, amount, pr.Provider)
	return pr, nil
}

// checkOne asks Munis whether the request was paid and completes it if so.
// Only PENDING requests unless allowExpired (manual check by an operator).
func (s *qrPaymentService) checkOne(pr *domain.PaymentRequest) (*domain.PaymentRequest, error) {
	return s.check(pr, false)
}

func (s *qrPaymentService) check(pr *domain.PaymentRequest, allowExpired bool) (*domain.PaymentRequest, error) {
	if pr.Provider != ProviderMunis {
		return pr, nil
	}
	if pr.Status != domain.PaymentRequestPending && !(allowExpired && pr.Status == domain.PaymentRequestExpired) {
		return pr, nil
	}
	now := time.Now()
	if !s.client.CanVerify() {
		if pr.LastError != errVerifyNotConfigured {
			pr.LastError = errVerifyNotConfigured
			pr.UpdatedAt = now
			_ = s.repos.PaymentRequest.Update(pr)
		}
		return pr, errors.New(errVerifyNotConfigured)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	pr.LastCheckedAt = &now
	res, err := s.client.GetPayment(ctx, pr.BillNumber)
	if err != nil {
		if pr.LastError != err.Error() {
			// Logged once per change, not on every 3-second poll.
			log.Printf("[QRPay] %s bill=%s: to'lovni tekshirib bo'lmadi: %v\n", pr.PlateNumber, pr.BillNumber, err)
		}
		pr.LastError = err.Error()
		pr.UpdatedAt = now
		_ = s.repos.PaymentRequest.Update(pr)
		return pr, err
	}
	if !res.Found() {
		pr.LastError = ""
		pr.UpdatedAt = now
		_ = s.repos.PaymentRequest.Update(pr)
		return pr, nil
	}

	paid := res.ResponseBody.PaidSum()
	ref := fmt.Sprintf("MUNIS:%d", res.ResponseBody.PaymentID)
	if pr.Status == domain.PaymentRequestExpired {
		// Paid after the QR timed out: the money is real, settle it.
		if won, _ := s.repos.PaymentRequest.MarkStatus(pr.ID, domain.PaymentRequestExpired, domain.PaymentRequestPending); !won {
			return s.repos.PaymentRequest.GetByID(pr.ID)
		}
		pr.Status = domain.PaymentRequestPending
		log.Printf("[QRPay] %s bill=%s: muddati o'tgan QR to'langan ekan, qabul qilinmoqda\n", pr.PlateNumber, pr.BillNumber)
	}
	if !munis.AmountMatches(paid, pr.Amount) {
		log.Printf("[QRPay] %s: summa mos emas bill=%s to'landi=%.2f kutilgan=%.0f\n", pr.PlateNumber, pr.BillNumber, paid, pr.Amount)
		pr.ExternalPaymentID = ref
		pr.PaidAmount = paid
		pr.LastError = fmt.Sprintf("to'langan summa (%.0f) kutilgan summaga (%.0f) mos emas", paid, pr.Amount)
		pr.UpdatedAt = now
		_ = s.repos.PaymentRequest.Update(pr)
		if won, _ := s.repos.PaymentRequest.MarkStatus(pr.ID, domain.PaymentRequestPending, domain.PaymentRequestFailed); won {
			pr.Status = domain.PaymentRequestFailed
			s.showError(pr, "To'lov summasi mos kelmadi. Operatorga murojaat qiling.")
		}
		return pr, nil
	}
	return s.complete(pr, paid, ref, "UzQR (Munis)")
}

func (s *qrPaymentService) complete(pr *domain.PaymentRequest, paid float64, ref, operatorName string) (*domain.PaymentRequest, error) {
	won, err := s.repos.PaymentRequest.MarkStatus(pr.ID, domain.PaymentRequestPending, domain.PaymentRequestPaid)
	if err != nil {
		return pr, err
	}
	if !won {
		return s.repos.PaymentRequest.GetByID(pr.ID)
	}

	now := time.Now()
	pr.Status = domain.PaymentRequestPaid
	pr.PaidAt = &now
	pr.PaidAmount = paid
	pr.ExternalPaymentID = ref
	pr.LastError = ""

	payment, err := s.paymentSvc.CompleteSessionPayment(pr.SessionID, CompletePaymentInput{
		Amount:           paid,
		Method:           domain.PaymentQR,
		TransactionRef:   ref,
		OperatorName:     operatorName,
		PaymentRequestID: &pr.ID,
	})
	if err != nil {
		// Money arrived but the session was already closed (e.g. operator took
		// cash). Keep the record so it can be refunded.
		log.Printf("[QRPay] DIQQAT: %s bill=%s to'lov keldi, lekin sessiya yopilmadi: %v\n", pr.PlateNumber, pr.BillNumber, err)
		pr.LastError = "to'lov keldi, lekin sessiya yopilmadi: " + err.Error()
	} else {
		pr.PaymentID = &payment.ID
	}
	pr.UpdatedAt = time.Now()
	_ = s.repos.PaymentRequest.Update(pr)
	return pr, nil
}

func (s *qrPaymentService) showError(pr *domain.PaymentRequest, msg string) {
	if s.display == nil || pr.CameraID == nil {
		return
	}
	cam, err := s.repos.Camera.GetByID(*pr.CameraID)
	if err != nil {
		return
	}
	// Not over another car's screen: that car stands at the barrier now.
	s.display.Update(cam, func(cur DisplayState) (DisplayState, bool) {
		atBarrier := blocks(&cur) && cur.PlateNumber == pr.PlateNumber
		// unpaid holds the lane: not for an old bill whose car is gone.
		return DisplayState{State: DisplayError, PlateNumber: pr.PlateNumber, Amount: pr.Amount, Message: msg, unpaid: atBarrier},
			atBarrier || !blocks(&cur)
	})
}

func (s *qrPaymentService) Check(id uuid.UUID) (*domain.PaymentRequest, error) {
	pr, err := s.repos.PaymentRequest.GetByID(id)
	if err != nil {
		return nil, errors.New("to'lov so'rovi topilmadi")
	}
	return s.check(pr, true)
}

func (s *qrPaymentService) MockPay(id uuid.UUID) (*domain.PaymentRequest, error) {
	pr, err := s.repos.PaymentRequest.GetByID(id)
	if err != nil {
		return nil, errors.New("to'lov so'rovi topilmadi")
	}
	if pr.Provider != ProviderMock {
		return nil, errors.New("faqat MOCK rejimidagi so'rovni sinov uchun to'lash mumkin")
	}
	if pr.Status != domain.PaymentRequestPending {
		return nil, fmt.Errorf("so'rov holati: %s", pr.Status)
	}
	return s.complete(pr, pr.Amount, "MOCK:"+pr.BillNumber, "UzQR (sinov)")
}

func (s *qrPaymentService) DemoPay(bill string) (*domain.PaymentRequest, error) {
	if s.mode != QRModeMock {
		return nil, errors.New("sinov to'lovi faqat MUNIS_MODE=mock rejimida ishlaydi")
	}
	pr, err := s.repos.PaymentRequest.GetByBillNumber(bill)
	if err != nil || pr == nil {
		return nil, errors.New("to'lov so'rovi topilmadi")
	}
	if pr.Status == domain.PaymentRequestPaid {
		return pr, nil // scanned twice
	}
	return s.MockPay(pr.ID)
}

func (s *qrPaymentService) CompleteExternal(id uuid.UUID, paid float64, ref, operatorName string) (*domain.PaymentRequest, error) {
	pr, err := s.repos.PaymentRequest.GetByID(id)
	if err != nil {
		return nil, errors.New("to'lov so'rovi topilmadi")
	}
	if pr.Status == domain.PaymentRequestExpired {
		if won, _ := s.repos.PaymentRequest.MarkStatus(pr.ID, domain.PaymentRequestExpired, domain.PaymentRequestPending); won {
			pr.Status = domain.PaymentRequestPending
		}
	}
	if pr.Status != domain.PaymentRequestPending {
		return pr, fmt.Errorf("so'rov holati: %s", pr.Status)
	}
	return s.complete(pr, paid, ref, operatorName)
}

func (s *qrPaymentService) Cancel(id uuid.UUID) (*domain.PaymentRequest, error) {
	pr, err := s.repos.PaymentRequest.GetByID(id)
	if err != nil {
		return nil, errors.New("to'lov so'rovi topilmadi")
	}
	if won, _ := s.repos.PaymentRequest.MarkStatus(id, domain.PaymentRequestPending, domain.PaymentRequestCancelled); !won {
		return nil, fmt.Errorf("so'rovni bekor qilib bo'lmaydi (holati: %s)", pr.Status)
	}
	pr.Status = domain.PaymentRequestCancelled
	return pr, nil
}

// TestPlate is the plate of the throwaway session behind a test QR.
const TestPlate = "SINOV"

// IssueTest: paying the test QR goes through the normal path, so the money is
// recorded as a QR payment of the SINOV session and the lane's exit barrier
// opens, exactly as for a real car. Pressing it again while the previous test
// QR (same lane, same sum) is still valid shows that one again instead of
// making a new one, since it may already have been scanned.
func (s *qrPaymentService) IssueTest(cam *domain.Camera, amount float64, operatorName string) (*domain.PaymentRequest, error) {
	if s.mode == QRModeOff {
		return nil, errors.New("UzQR o'chiq (MUNIS_MODE=off yoki Munis kalitlari kiritilmagan)")
	}
	if cam == nil || cam.Direction != domain.DirectionExit {
		return nil, errors.New("sinov QR faqat chiqish kamerasi monitoriga chiqariladi")
	}
	if s.display != nil {
		if p := s.display.BlockedBy(cam); p != "" {
			return nil, fmt.Errorf("yo'lakda %s to'lovni kutmoqda — sinov QR keyinroq chiqariladi", p)
		}
	}
	amount = munis.ChargedSum(amount)
	if amount <= 0 {
		return nil, errors.New("summa 0 dan katta bo'lishi kerak")
	}

	if old, err := s.repos.ParkingSession.FindActiveByPlate(TestPlate); err == nil && old != nil {
		pending, _ := s.repos.PaymentRequest.GetPendingBySession(old.ID)
		if pending != nil && time.Now().Before(pending.ExpiresAt) && pending.Amount == amount &&
			old.ExitCameraID != nil && *old.ExitCameraID == cam.ID {
			if !s.showTest(cam, old, pending) {
				return nil, errLaneBusyForTest
			}
			return pending, nil
		}
		if pending != nil {
			// Paid in the meantime? Then completion has already closed it.
			if checked, _ := s.checkOne(pending); checked != nil && checked.Status == domain.PaymentRequestPaid {
				return nil, errors.New("oldingi sinov QR hozirgina to'landi — qaytadan bosing")
			}
			_, _ = s.repos.PaymentRequest.MarkStatus(pending.ID, domain.PaymentRequestPending, domain.PaymentRequestCancelled)
		}
		old.Status = domain.SessionCancelled
		old.UpdatedAt = time.Now()
		_ = s.repos.ParkingSession.Update(old)
	}

	tariff, err := s.repos.Tariff.GetDefault()
	if err != nil {
		return nil, fmt.Errorf("tarif topilmadi: %w", err)
	}
	now := time.Now()
	camID := cam.ID
	session := &domain.ParkingSession{
		ID:            uuid.New(),
		SessionCode:   generateSessionCode(),
		BranchID:      cam.BranchID,
		PlateNumber:   TestPlate,
		EntryTime:     now,
		ExitTime:      &now,
		ExitCameraID:  &camID,
		TariffID:      tariff.ID,
		CalculatedFee: amount,
		FinalFee:      amount,
		Status:        domain.SessionActive,
		Notes:         "Sinov QR (UzQR): " + operatorName,
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	if err := s.repos.ParkingSession.Create(session); err != nil {
		return nil, fmt.Errorf("sinov sessiyasini saqlab bo'lmadi: %w", err)
	}

	pr, err := s.RequestForSession(session, &camID)
	if err != nil {
		session.Status = domain.SessionCancelled
		session.UpdatedAt = time.Now()
		_ = s.repos.ParkingSession.Update(session)
		return nil, err
	}
	log.Printf("[QRPay] Sinov QR: %s, %.0f so'm, bill=%s (%s)\n", cam.Code, amount, pr.BillNumber, operatorName)
	if !s.showTest(cam, session, pr) {
		// A real car got the screen during the Munis call: withdraw the test.
		if ok, _ := s.repos.PaymentRequest.MarkStatus(pr.ID, domain.PaymentRequestPending, domain.PaymentRequestCancelled); ok {
			session.Status = domain.SessionCancelled
			session.UpdatedAt = time.Now()
			_ = s.repos.ParkingSession.Update(session)
		}
		return nil, errLaneBusyForTest
	}
	return pr, nil
}

var errLaneBusyForTest = errors.New("yo'lakda mashina to'lovni kutmoqda — sinov QR keyinroq chiqariladi")

// showTest puts the test QR on the lane unless a real car's screen is up
// (checked atomically: the Munis call before it takes a while).
func (s *qrPaymentService) showTest(cam *domain.Camera, session *domain.ParkingSession, pr *domain.PaymentRequest) bool {
	if s.display == nil {
		return true
	}
	return s.display.SetIf(cam, func(cur DisplayState) bool { return !blocks(&cur) }, DisplayState{
		State:            DisplayPaymentRequired,
		PlateNumber:      session.PlateNumber,
		EntryTime:        &session.EntryTime,
		ExitTime:         session.ExitTime,
		Amount:           pr.Amount,
		CalculatedFee:    pr.Amount,
		Description:      "Sinov to'lovi",
		QRPayload:        pr.QRPayload,
		PaymentRequestID: &pr.ID,
		ExpiresAt:        &pr.ExpiresAt,
		Message:          "QR kodni skanerlab to'lang",
	})
}

func (s *qrPaymentService) List(status string, limit int) ([]domain.PaymentRequest, error) {
	return s.repos.PaymentRequest.List(status, limit)
}

// reissueIfDisplayed: the car is still standing at the exit looking at an
// expired QR — give it a fresh one for the same amount.
func (s *qrPaymentService) reissueIfDisplayed(old *domain.PaymentRequest) {
	if s.display == nil {
		return
	}
	camID, ok := s.display.FindByPaymentRequest(old.ID)
	if !ok {
		return
	}
	cam, err := s.repos.Camera.GetByID(camID)
	if err != nil {
		return
	}
	session, err := s.repos.ParkingSession.GetByID(old.SessionID)
	if err != nil || session.Status != domain.SessionActive {
		return
	}
	pr, err := s.RequestForSession(session, &cam.ID)
	// The Munis call takes a while: apply only if the lane still shows the
	// expired QR. Otherwise another car's screen would get this car's QR and
	// that driver would pay this car's bill.
	stillShown := func(cur DisplayState) bool {
		return cur.PaymentRequestID != nil && *cur.PaymentRequestID == old.ID
	}
	if err != nil {
		s.display.SetIf(cam, stillShown, DisplayState{State: DisplayError, PlateNumber: session.PlateNumber,
			Amount: session.FinalFee, Message: "QR muddati tugadi. Operatorga murojaat qiling.", unpaid: true})
		return
	}
	s.display.Update(cam, func(cur DisplayState) (DisplayState, bool) {
		if !stillShown(cur) {
			return cur, false
		}
		cur.QRPayload = pr.QRPayload
		cur.PaymentRequestID = &pr.ID
		cur.ExpiresAt = &pr.ExpiresAt
		cur.Amount = pr.Amount
		return cur, true
	})
}

// Run polls pending requests until ctx is cancelled.
func (s *qrPaymentService) Run(ctx context.Context) {
	if s.mode == QRModeOff && !s.clickOn {
		return
	}
	ticker := time.NewTicker(s.poll)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.pollOnce()
		}
	}
}

func (s *qrPaymentService) pollOnce() {
	pending, err := s.repos.PaymentRequest.ListPending()
	if err != nil {
		log.Printf("[QRPay] pending ro'yxatini o'qib bo'lmadi: %v\n", err)
		return
	}
	now := time.Now()
	for i := range pending {
		pr := &pending[i]
		checked, _ := s.checkOne(pr)
		if checked != nil && checked.Status == domain.PaymentRequestPending && now.After(pr.ExpiresAt) {
			if won, _ := s.repos.PaymentRequest.MarkStatus(pr.ID, domain.PaymentRequestPending, domain.PaymentRequestExpired); won {
				log.Printf("[QRPay] %s: QR muddati tugadi bill=%s\n", pr.PlateNumber, pr.BillNumber)
				s.reissueIfDisplayed(pr)
			}
		}
	}
}
