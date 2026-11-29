package handler

import (
	"fmt"
	"html"

	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
	"github.com/smart-parking/parking-backend/internal/domain"
	"github.com/smart-parking/parking-backend/internal/pkg/response"
	"github.com/smart-parking/parking-backend/internal/repository"
	"github.com/smart-parking/parking-backend/internal/service"
)

// DisplayHandler serves the customer-facing lane monitor (public: the screen
// at the gate has no operator login) and QR payment management (protected).
type DisplayHandler struct {
	anprSvc  service.ANPRService
	display  *service.DisplayService
	qrSvc    service.QRPaymentService
	camRepo  repository.CameraRepository
	branches repository.BranchRepository
}

func NewDisplayHandler(anprSvc service.ANPRService, display *service.DisplayService, qrSvc service.QRPaymentService,
	camRepo repository.CameraRepository, branches repository.BranchRepository) *DisplayHandler {
	return &DisplayHandler{anprSvc: anprSvc, display: display, qrSvc: qrSvc, camRepo: camRepo, branches: branches}
}

type displayResponse struct {
	service.DisplayState
	BranchName string `json:"branch_name"`
	QRMode     string `json:"qr_mode"`
}

// GetLaneState: GET /api/v1/display/:camera (camera UUID or code).
func (h *DisplayHandler) GetLaneState(c *fiber.Ctx) error {
	cam, err := h.anprSvc.ResolveCamera(c.Params("camera"))
	if err != nil || cam == nil {
		return response.Error(c, fiber.StatusNotFound, "Kamera topilmadi")
	}
	out := displayResponse{DisplayState: h.display.Get(cam), QRMode: h.qrSvc.Mode()}
	if b, err := h.branches.GetByID(cam.BranchID); err == nil {
		out.BranchName = b.Name
	}
	return response.Success(c, out)
}

// ListLanes: GET /api/v1/display — cameras a display can be bound to.
func (h *DisplayHandler) ListLanes(c *fiber.Ctx) error {
	cams, err := h.camRepo.List()
	if err != nil {
		return response.Error(c, fiber.StatusInternalServerError, err.Error())
	}
	type lane struct {
		ID        uuid.UUID            `json:"id"`
		Code      string               `json:"code"`
		Name      string               `json:"name"`
		Direction domain.DirectionType `json:"direction"`
		BranchID  uuid.UUID            `json:"branch_id"`
	}
	out := make([]lane, 0, len(cams))
	for _, cam := range cams {
		out = append(out, lane{cam.ID, cam.Code, cam.Name, cam.Direction, cam.BranchID})
	}
	return response.Success(c, out)
}

// ---- QR payment requests (protected) ----

func (h *DisplayHandler) ListPaymentRequests(c *fiber.Ctx) error {
	list, err := h.qrSvc.List(c.Query("status"), c.QueryInt("limit", 100))
	if err != nil {
		return response.Error(c, fiber.StatusInternalServerError, err.Error())
	}
	return response.Success(c, fiber.Map{"mode": h.qrSvc.Mode(), "items": list})
}

func (h *DisplayHandler) CheckPaymentRequest(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return response.Error(c, fiber.StatusBadRequest, "Yaroqsiz ID")
	}
	pr, err := h.qrSvc.Check(id)
	if err != nil && pr == nil {
		return response.Error(c, fiber.StatusBadRequest, err.Error())
	}
	return response.Success(c, pr, "Tekshirildi")
}

func (h *DisplayHandler) MockPayPaymentRequest(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return response.Error(c, fiber.StatusBadRequest, "Yaroqsiz ID")
	}
	pr, err := h.qrSvc.MockPay(id)
	if err != nil {
		return response.Error(c, fiber.StatusBadRequest, err.Error())
	}
	return response.Success(c, pr, "Sinov to'lovi qabul qilindi")
}

// DemoPay is what the training QR (MUNIS_MODE=mock + DEMO_PAY_BASE_URL)
// opens on a phone: the bill is "paid" and the exit barrier opens. Public,
// but works only in mock mode and needs the bill number from the QR.
func (h *DisplayHandler) DemoPay(c *fiber.Ctx) error {
	pr, err := h.qrSvc.DemoPay(c.Params("bill"))
	c.Set(fiber.HeaderContentType, fiber.MIMETextHTMLCharsetUTF8)
	if err != nil {
		return c.Status(fiber.StatusBadRequest).SendString(demoPage("To'lov amalga oshmadi", html.EscapeString(err.Error()), "#d93025"))
	}
	return c.SendString(demoPage("To'lov qabul qilindi ✅",
		fmt.Sprintf("%s — %.0f so'm (sinov to'lovi). Shlagbaum ochilmoqda.", html.EscapeString(pr.PlateNumber), pr.Amount), "#188038"))
}

func demoPage(title, text, color string) string {
	return `<!doctype html><html lang="uz"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">` +
		`<title>` + title + `</title></head><body style="font-family:system-ui,sans-serif;display:flex;min-height:90vh;align-items:center;justify-content:center;text-align:center;padding:24px">` +
		`<div><h1 style="color:` + color + `;font-size:28px">` + title + `</h1><p style="font-size:20px">` + text + `</p>` +
		`<p style="color:#888;font-size:14px">Smart Parking — o'quv rejimi (MUNIS_MODE=mock)</p></div></body></html>`
}

func (h *DisplayHandler) CancelPaymentRequest(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return response.Error(c, fiber.StatusBadRequest, "Yaroqsiz ID")
	}
	pr, err := h.qrSvc.Cancel(id)
	if err != nil {
		return response.Error(c, fiber.StatusBadRequest, err.Error())
	}
	return response.Success(c, pr, "QR bekor qilindi")
}
