package handler

import (
	"errors"
	"strings"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
	"github.com/smart-parking/parking-backend/internal/domain"
	"github.com/smart-parking/parking-backend/internal/pkg/response"
	"github.com/smart-parking/parking-backend/internal/repository"
	"github.com/smart-parking/parking-backend/internal/service"
)

type CameraHandler struct {
	repo       repository.CameraRepository
	branchRepo repository.BranchRepository
	devices    *service.DeviceMonitor
	live       *service.LiveView
}

func NewCameraHandler(repo repository.CameraRepository, branchRepo repository.BranchRepository, devices *service.DeviceMonitor, live *service.LiveView) *CameraHandler {
	return &CameraHandler{repo: repo, branchRepo: branchRepo, devices: devices, live: live}
}

func (h *CameraHandler) ListCameras(c *fiber.Ctx) error {
	var (
		cameras []domain.Camera
		err     error
	)
	if branchID := parseBranchIDFromCtx(c); branchID != nil {
		cameras, err = h.repo.ListByBranch(*branchID)
	} else {
		cameras, err = h.repo.List()
	}
	if err != nil {
		return response.Error(c, fiber.StatusInternalServerError, err.Error())
	}
	if h.devices != nil {
		h.devices.FillCameras(cameras)
	}
	return response.Success(c, cameras)
}

// DeviceStatus returns the last online / offline check of every camera and
// barrier, keyed by id. Cheap: it reads the monitor's memory only.
func (h *CameraHandler) DeviceStatus(c *fiber.Ctx) error {
	cameras := map[uuid.UUID]domain.DeviceHealth{}
	barriers := map[uuid.UUID]domain.DeviceHealth{}
	if h.devices != nil {
		cameras, barriers = h.devices.Snapshot()
	}
	return response.Success(c, fiber.Map{"cameras": cameras, "barriers": barriers})
}

type CameraDTO struct {
	Name          string               `json:"name"`
	Direction     domain.DirectionType `json:"direction"`
	Code          string               `json:"code"`
	Source        domain.CameraSource  `json:"source"`
	BarrierID     *uuid.UUID           `json:"barrier_id"`
	IPAddress     string               `json:"ip_address"`
	RTSPUrl       string               `json:"rtsp_url"`
	RTSPPort      int                  `json:"rtsp_port"`
	StreamChannel int                  `json:"stream_channel"`
	Username      string               `json:"username"`
	Password      string               `json:"password"` // empty on update = keep
	MinConfidence float64              `json:"min_confidence"`
	DisplayIP     string               `json:"display_ip"`
	DisplayRows   int                  `json:"display_rows"`
	BranchID      *uuid.UUID           `json:"branch_id"`
}

func defaultInt(v, def int) int {
	if v <= 0 {
		return def
	}
	return v
}

func normalizeSource(s domain.CameraSource) domain.CameraSource {
	if s == domain.CameraSourceCapture {
		return s
	}
	return domain.CameraSourceHikvision
}

func (h *CameraHandler) codeTaken(code string, self uuid.UUID) bool {
	if code == "" {
		return false
	}
	existing, err := h.repo.GetByCode(code)
	return err == nil && existing != nil && existing.ID != self
}

func (h *CameraHandler) CreateCamera(c *fiber.Ctx) error {
	var dto CameraDTO
	if err := c.BodyParser(&dto); err != nil {
		return response.Error(c, fiber.StatusBadRequest, "Ma'lumotlar formati noto'g'ri")
	}

	// BranchID ni header yoki body dan olish
	branchID := parseBranchIDFromCtx(c)
	if branchID == nil && dto.BranchID != nil {
		branchID = dto.BranchID
	}

	// Agar branchID yo'q bo'lsa, birinchi filialdan olish
	var finalBranchID uuid.UUID
	if branchID != nil {
		finalBranchID = *branchID
	} else {
		branch, err := h.branchRepo.GetFirst()
		if err != nil {
			return response.Error(c, fiber.StatusInternalServerError, "Filial topilmadi")
		}
		finalBranchID = branch.ID
	}

	if dto.Direction != domain.DirectionEntry && dto.Direction != domain.DirectionExit {
		return response.Error(c, fiber.StatusBadRequest, "Yo'nalish ENTRY yoki EXIT bo'lishi kerak")
	}
	newID := uuid.New()
	if h.codeTaken(dto.Code, newID) {
		return response.Error(c, fiber.StatusConflict, "Bu kod boshqa kameraga berilgan: "+dto.Code)
	}

	cam := &domain.Camera{
		ID:            newID,
		Name:          dto.Name,
		BranchID:      finalBranchID,
		Direction:     dto.Direction,
		Code:          dto.Code,
		Source:        normalizeSource(dto.Source),
		BarrierID:     dto.BarrierID,
		IPAddress:     dto.IPAddress,
		RTSPUrl:       strings.TrimSpace(dto.RTSPUrl),
		RTSPPort:      defaultInt(dto.RTSPPort, 554),
		StreamChannel: defaultInt(dto.StreamChannel, 102),
		Username:      strings.TrimSpace(dto.Username),
		Password:      dto.Password,
		HasPassword:   dto.Password != "",
		MinConfidence: dto.MinConfidence,
		DisplayIP:     strings.TrimSpace(dto.DisplayIP),
		DisplayRows:   service.NormalizeLEDRows(dto.DisplayRows),
		// unknown until the device monitor checks it
		Status:    domain.CameraStatusOffline,
		CreatedAt: time.Now(),
		UpdatedAt: time.Now(),
	}

	if err := h.repo.Create(cam); err != nil {
		return response.Error(c, fiber.StatusInternalServerError, err.Error())
	}

	return response.Created(c, cam, "Kamera qo'shildi")
}

func (h *CameraHandler) PingCamera(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return response.Error(c, fiber.StatusBadRequest, "Yaroqsiz ID")
	}

	if h.devices == nil {
		return response.Error(c, fiber.StatusServiceUnavailable, "Qurilma monitori ishlamayapti")
	}
	health, err := h.devices.CheckCamera(id)
	if err != nil {
		return response.Error(c, fiber.StatusNotFound, "Kamera topilmadi")
	}
	return response.Success(c, fiber.Map{
		"status": health.Status, "ping_ms": health.PingMS, "is_alive": health.Online,
		"via_agent": health.ViaAgent, "message": health.Message,
	}, health.Message)
}

// Frame returns the camera's current picture for the panel's live view.
func (h *CameraHandler) Frame(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return response.Error(c, fiber.StatusBadRequest, "Yaroqsiz ID")
	}
	if h.live == nil {
		return response.Error(c, fiber.StatusServiceUnavailable, "Jonli tasvir o'chirilgan")
	}
	jpeg, err := h.live.Frame(id)
	if errors.Is(err, service.ErrCameraNotFound) {
		return response.Error(c, fiber.StatusNotFound, "Kamera topilmadi")
	}
	if err != nil {
		return response.Error(c, fiber.StatusServiceUnavailable, err.Error())
	}
	c.Set(fiber.HeaderCacheControl, "no-store")
	c.Type("jpg")
	return c.Send(jpeg)
}

func (h *CameraHandler) UpdateCamera(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return response.Error(c, fiber.StatusBadRequest, "Yaroqsiz ID")
	}

	cam, err := h.repo.GetByID(id)
	if err != nil {
		return response.Error(c, fiber.StatusNotFound, "Kamera topilmadi")
	}

	var dto CameraDTO
	if err := c.BodyParser(&dto); err != nil {
		return response.Error(c, fiber.StatusBadRequest, "Ma'lumotlar formati noto'g'ri")
	}

	if dto.Name != "" {
		cam.Name = dto.Name
	}
	if dto.Direction == domain.DirectionEntry || dto.Direction == domain.DirectionExit {
		cam.Direction = dto.Direction
	}
	if h.codeTaken(dto.Code, cam.ID) {
		return response.Error(c, fiber.StatusConflict, "Bu kod boshqa kameraga berilgan: "+dto.Code)
	}
	cam.Code = dto.Code
	if dto.Source != "" {
		cam.Source = normalizeSource(dto.Source)
	}
	cam.BarrierID = dto.BarrierID
	if cam.BarrierID != nil && *cam.BarrierID == uuid.Nil {
		cam.BarrierID = nil
	}
	cam.IPAddress = dto.IPAddress
	cam.RTSPUrl = strings.TrimSpace(dto.RTSPUrl)
	cam.RTSPPort = defaultInt(dto.RTSPPort, defaultInt(cam.RTSPPort, 554))
	cam.StreamChannel = defaultInt(dto.StreamChannel, defaultInt(cam.StreamChannel, 102))
	cam.Username = strings.TrimSpace(dto.Username)
	if dto.Password != "" {
		cam.Password = dto.Password
	}
	cam.HasPassword = cam.Password != ""
	cam.MinConfidence = dto.MinConfidence
	cam.DisplayIP = strings.TrimSpace(dto.DisplayIP)
	cam.DisplayRows = service.NormalizeLEDRows(dto.DisplayRows)
	if dto.BranchID != nil {
		cam.BranchID = *dto.BranchID
	}
	cam.UpdatedAt = time.Now()

	if err := h.repo.Update(cam); err != nil {
		return response.Error(c, fiber.StatusInternalServerError, err.Error())
	}

	return response.Success(c, cam, "Kamera yangilandi")
}

func (h *CameraHandler) DeleteCamera(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return response.Error(c, fiber.StatusBadRequest, "Yaroqsiz ID")
	}

	if err := h.repo.Delete(id); err != nil {
		return response.Error(c, fiber.StatusInternalServerError, err.Error())
	}

	return response.Success(c, nil, "Kamera o'chirildi")
}

type laneGeometryDTO struct {
	LaneZone    domain.NormPoints `json:"lane_zone"`
	ConfirmLine domain.NormPoints `json:"confirm_line"`
}

// UpdateLaneGeometry stores the zone / confirm line drawn on a live frame.
// Kept apart from UpdateCamera, whose full-object form would wipe them.
func (h *CameraHandler) UpdateLaneGeometry(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return response.Error(c, fiber.StatusBadRequest, "Yaroqsiz ID")
	}
	cam, err := h.repo.GetByID(id)
	if err != nil {
		return response.Error(c, fiber.StatusNotFound, "Kamera topilmadi")
	}
	var dto laneGeometryDTO
	if err := c.BodyParser(&dto); err != nil {
		return response.Error(c, fiber.StatusBadRequest, "Ma'lumotlar formati noto'g'ri")
	}
	if err := domain.ValidateLaneGeometry(cam.Direction, dto.LaneZone, dto.ConfirmLine); err != nil {
		return response.Error(c, fiber.StatusBadRequest, err.Error())
	}
	if err := h.repo.UpdateLaneGeometry(cam.ID, dto.LaneZone, dto.ConfirmLine); err != nil {
		return response.Error(c, fiber.StatusInternalServerError, err.Error())
	}
	cam.LaneZone, cam.ConfirmLine = dto.LaneZone, dto.ConfirmLine
	return response.Success(c, cam, "Zona saqlandi")
}
