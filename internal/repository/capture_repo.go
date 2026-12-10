package repository

import (
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/smart-parking/parking-backend/internal/domain"
	"gorm.io/gorm"
)

type CaptureFilter struct {
	CameraID  *uuid.UUID
	Plate     string // substring of the normalized plate
	Read      *bool
	StartDate *time.Time
	EndDate   *time.Time
	Page      int
	Limit     int
}

type CaptureRepository interface {
	Create(c *domain.CameraCapture) error
	List(f CaptureFilter) ([]domain.CameraCapture, int64, error)
	// CountUnreadSince: unread captures of a camera since t (daily cap).
	CountUnreadSince(cameraID uuid.UUID, since time.Time) (int64, error)
	// DeleteBefore removes captures created before t.
	DeleteBefore(t time.Time) (int64, error)
}

type captureRepo struct{ db *gorm.DB }

func NewCaptureRepository(db *gorm.DB) CaptureRepository { return &captureRepo{db: db} }

func (r *captureRepo) Create(c *domain.CameraCapture) error { return r.db.Create(c).Error }

func (r *captureRepo) List(f CaptureFilter) ([]domain.CameraCapture, int64, error) {
	q := r.db.Model(&domain.CameraCapture{})
	if f.CameraID != nil {
		q = q.Where("camera_id = ?", *f.CameraID)
	}
	if p := strings.ToUpper(strings.TrimSpace(f.Plate)); p != "" {
		q = q.Where("plate_number LIKE ?", "%"+p+"%")
	}
	if f.Read != nil {
		q = q.Where("is_read = ?", *f.Read)
	}
	if f.StartDate != nil {
		q = q.Where("created_at >= ?", *f.StartDate)
	}
	if f.EndDate != nil {
		q = q.Where("created_at < ?", *f.EndDate)
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	if f.Limit <= 0 || f.Limit > 100 {
		f.Limit = 50
	}
	if f.Page < 1 {
		f.Page = 1
	}
	var out []domain.CameraCapture
	err := q.Order("created_at desc").Offset((f.Page - 1) * f.Limit).Limit(f.Limit).Find(&out).Error
	return out, total, err
}

func (r *captureRepo) CountUnreadSince(cameraID uuid.UUID, since time.Time) (int64, error) {
	var n int64
	err := r.db.Model(&domain.CameraCapture{}).
		Where("camera_id = ? AND is_read = ? AND created_at >= ?", cameraID, false, since).Count(&n).Error
	return n, err
}

func (r *captureRepo) DeleteBefore(t time.Time) (int64, error) {
	res := r.db.Where("created_at < ?", t).Delete(&domain.CameraCapture{})
	return res.RowsAffected, res.Error
}
