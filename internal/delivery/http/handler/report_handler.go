package handler

import (
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
	"github.com/smart-parking/parking-backend/internal/domain"
	"github.com/smart-parking/parking-backend/internal/pkg/response"
	"github.com/smart-parking/parking-backend/internal/repository"
	"github.com/smart-parking/parking-backend/internal/service"
)

type ReportHandler struct {
	reportSvc  service.ReportService
	branchRepo repository.BranchRepository
}

func NewReportHandler(reportSvc service.ReportService, branchRepo repository.BranchRepository) *ReportHandler {
	return &ReportHandler{reportSvc: reportSvc, branchRepo: branchRepo}
}

// parseBranchID - X-Branch-ID headeridan yoki ?branch_id= query dan UUID olish
func parseBranchIDFromCtx(c *fiber.Ctx) *uuid.UUID {
	rawID := c.Get("X-Branch-ID", c.Query("branch_id", ""))
	if rawID == "" {
		return nil
	}
	parsed, err := uuid.Parse(rawID)
	if err != nil {
		return nil
	}
	return &parsed
}

func (h *ReportHandler) GetDashboardStats(c *fiber.Ctx) error {
	branchID := parseBranchIDFromCtx(c)
	stats, err := h.reportSvc.GetDashboardStats(branchID)
	if err != nil {
		return response.Error(c, fiber.StatusInternalServerError, err.Error())
	}
	return response.Success(c, stats)
}

func (h *ReportHandler) GetRevenueTrends(c *fiber.Ctx) error {
	days, _ := strconv.Atoi(c.Query("days", "7"))
	branchID := parseBranchIDFromCtx(c)
	trends, err := h.reportSvc.GetRevenueTrends(branchID, days)
	if err != nil {
		return response.Error(c, fiber.StatusInternalServerError, err.Error())
	}
	return response.Success(c, trends)
}

// =============================================
//  BRANCH SETTINGS (backward compat)
// =============================================

func (h *ReportHandler) GetBranchSettings(c *fiber.Ctx) error {
	branch, err := h.branchRepo.GetFirst()
	if err != nil {
		return response.Error(c, fiber.StatusNotFound, "Filial topilmadi")
	}
	return response.Success(c, branch)
}

type UpdateBranchDTO struct {
	Name        string `json:"name"`
	Address     string `json:"address"`
	TotalSpaces int    `json:"total_spaces"`
	// OperatorPhone: nil = leave as is, "" = remove.
	OperatorPhone *string `json:"operator_phone"`
}

func (h *ReportHandler) UpdateBranchSettings(c *fiber.Ctx) error {
	branch, err := h.branchRepo.GetFirst()
	if err != nil {
		return response.Error(c, fiber.StatusNotFound, "Filial topilmadi")
	}

	var dto UpdateBranchDTO
	if err := c.BodyParser(&dto); err != nil {
		return response.Error(c, fiber.StatusBadRequest, "Noto'g'ri ma'lumotlar")
	}

	if dto.Name != "" {
		branch.Name = dto.Name
	}
	if dto.Address != "" {
		branch.Address = dto.Address
	}
	if dto.TotalSpaces > 0 {
		branch.TotalSpaces = dto.TotalSpaces
	}
	if dto.OperatorPhone != nil {
		phone, err := cleanOperatorPhone(*dto.OperatorPhone)
		if err != nil {
			return response.Error(c, fiber.StatusBadRequest, err.Error())
		}
		branch.OperatorPhone = phone
	}

	if err := h.branchRepo.Update(branch); err != nil {
		return response.Error(c, fiber.StatusInternalServerError, err.Error())
	}

	return response.Success(c, branch, "Filial sozlamalari yangilandi")
}

// =============================================
//  BRANCHES CRUD (Multi-Branch)
// =============================================

func (h *ReportHandler) ListBranches(c *fiber.Ctx) error {
	branches, err := h.branchRepo.List()
	if err != nil {
		return response.Error(c, fiber.StatusInternalServerError, err.Error())
	}
	return response.Success(c, branches)
}

func (h *ReportHandler) GetBranch(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return response.Error(c, fiber.StatusBadRequest, "Yaroqsiz filial ID")
	}
	branch, err := h.branchRepo.GetByID(id)
	if err != nil {
		return response.Error(c, fiber.StatusNotFound, "Filial topilmadi")
	}
	return response.Success(c, branch)
}

type CreateBranchDTO struct {
	Name        string `json:"name"`
	Address     string `json:"address"`
	TotalSpaces int    `json:"total_spaces"`
	// OperatorPhone: shown on the exit monitor; nil or "" = none.
	OperatorPhone *string `json:"operator_phone"`
}

func (h *ReportHandler) CreateBranch(c *fiber.Ctx) error {
	var dto CreateBranchDTO
	if err := c.BodyParser(&dto); err != nil {
		return response.Error(c, fiber.StatusBadRequest, "Noto'g'ri ma'lumotlar")
	}

	if dto.Name == "" {
		return response.Error(c, fiber.StatusBadRequest, "Filial nomi kiritilishi shart")
	}

	spaces := dto.TotalSpaces
	if spaces <= 0 {
		spaces = 100
	}
	var phone string
	if dto.OperatorPhone != nil {
		var err error
		if phone, err = cleanOperatorPhone(*dto.OperatorPhone); err != nil {
			return response.Error(c, fiber.StatusBadRequest, err.Error())
		}
	}

	branch := &domain.Branch{
		ID:            uuid.New(),
		Name:          dto.Name,
		Address:       dto.Address,
		TotalSpaces:   spaces,
		OperatorPhone: phone,
		CreatedAt:     time.Now(),
		UpdatedAt:     time.Now(),
	}

	if err := h.branchRepo.Create(branch); err != nil {
		return response.Error(c, fiber.StatusInternalServerError, err.Error())
	}

	return response.Created(c, branch, "Yangi filial yaratildi")
}

func (h *ReportHandler) UpdateBranch(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return response.Error(c, fiber.StatusBadRequest, "Yaroqsiz filial ID")
	}

	branch, err := h.branchRepo.GetByID(id)
	if err != nil {
		return response.Error(c, fiber.StatusNotFound, "Filial topilmadi")
	}

	var dto UpdateBranchDTO
	if err := c.BodyParser(&dto); err != nil {
		return response.Error(c, fiber.StatusBadRequest, "Noto'g'ri ma'lumotlar")
	}

	if dto.Name != "" {
		branch.Name = dto.Name
	}
	if dto.Address != "" {
		branch.Address = dto.Address
	}
	if dto.TotalSpaces > 0 {
		branch.TotalSpaces = dto.TotalSpaces
	}
	if dto.OperatorPhone != nil {
		phone, err := cleanOperatorPhone(*dto.OperatorPhone)
		if err != nil {
			return response.Error(c, fiber.StatusBadRequest, err.Error())
		}
		branch.OperatorPhone = phone
	}
	branch.UpdatedAt = time.Now()

	if err := h.branchRepo.Update(branch); err != nil {
		return response.Error(c, fiber.StatusInternalServerError, err.Error())
	}

	return response.Success(c, branch, "Filial yangilandi")
}

func (h *ReportHandler) DeleteBranch(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return response.Error(c, fiber.StatusBadRequest, "Yaroqsiz filial ID")
	}

	// Birinchi filial o'chirilmasin (default)
	branches, _ := h.branchRepo.List()
	if len(branches) <= 1 {
		return response.Error(c, fiber.StatusBadRequest, "Kamida bitta filial qolishi shart")
	}

	if err := h.branchRepo.Delete(id); err != nil {
		return response.Error(c, fiber.StatusInternalServerError, err.Error())
	}

	return response.Success(c, nil, "Filial o'chirildi")
}

// cleanOperatorPhone trims the phone shown on the exit monitor and rejects
// anything that is not a phone number (digits, spaces, + ( ) -).
func cleanOperatorPhone(raw string) (string, error) {
	phone := strings.Join(strings.Fields(raw), " ")
	if phone == "" {
		return "", nil
	}
	digits := 0
	for _, r := range phone {
		switch {
		case r >= '0' && r <= '9':
			digits++
		case strings.ContainsRune(" +()-", r):
		default:
			return "", errors.New("Telefon raqamida faqat raqamlar, bo'sh joy va + ( ) - bo'lishi mumkin")
		}
	}
	if digits < 3 || len(phone) > 32 {
		return "", errors.New("Telefon raqami noto'g'ri")
	}
	return phone, nil
}
