package service

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/smart-parking/parking-backend/internal/config"
	"github.com/smart-parking/parking-backend/internal/domain"
	"github.com/smart-parking/parking-backend/internal/repository"
)

// Camera captures for debugging plate recognition (domain.CameraCapture).
//
// A read's capture points at its session snapshot and owns only its plate
// crop; an unread car's capture owns both its images. Owned files live in
// UPLOAD_DIR/captures/YYYY-MM-DD/<uuid>.jpg (no plate in the name: /uploads
// is public), so the cleanup removes old day folders without looking at
// sessions.

const (
	captureDir = "captures"
	// captureMaxImage: bigger is not a camera frame (capture-service sends
	// ~100-300 KB).
	captureMaxImage = 1536 * 1024
	captureMaxReads = 10
	captureMaxText  = 32
	captureMaxNote  = 200
)

// UnreadCaptureRequest: POST /api/v1/anpr/capture from capture-service — a
// car it saw but could not read.
type UnreadCaptureRequest struct {
	CameraID            string               `json:"camera_id"`
	At                  *time.Time           `json:"at,omitempty"`
	RawReads            []domain.CaptureRead `json:"raw_reads"`
	Reason              string               `json:"reason"`
	SnapshotBase64      string               `json:"snapshot_base64"`
	PlateSnapshotBase64 string               `json:"plate_snapshot_base64"`
}

type CaptureService interface {
	// RecordRead stores the capture of a plate read ProcessEvent handled.
	// Never fails the event: errors are logged.
	RecordRead(req *ANPREventRequest, ci *captureInfo, res *ANPRProcessResult, procErr error)
	// RecordUnread stores an unread car; nil, nil when it was not stored
	// (unknown camera, daily cap).
	RecordUnread(req UnreadCaptureRequest) (*domain.CameraCapture, error)
	List(f repository.CaptureFilter) ([]domain.CameraCapture, int64, error)
	// RunCleanup deletes captures older than CAPTURE_RETENTION_DAYS, now and
	// every `every`.
	RunCleanup(ctx context.Context, every time.Duration)
}

// captureInfo: what processEvent learned about a read, for its capture.
type captureInfo struct {
	cam          *domain.Camera
	branch       *domain.Branch
	direction    domain.DirectionType
	plate        string
	snapshotPath string // the session snapshot saved for the read
	// skipFrame: a duplicate / stale read — nothing new to look at, only
	// the plate crop is kept.
	skipFrame bool
}

type captureService struct {
	cfg       *config.Config
	repos     *repository.RepositoryContainer
	uploadDir string
	now       func() time.Time
}

func NewCaptureService(cfg *config.Config, repos *repository.RepositoryContainer) CaptureService {
	return &captureService{cfg: cfg, repos: repos, uploadDir: cfg.UploadDir, now: time.Now}
}

func (s *captureService) RecordRead(req *ANPREventRequest, ci *captureInfo, res *ANPRProcessResult, procErr error) {
	if req == nil || ci == nil {
		return
	}
	now := s.now()
	c := &domain.CameraCapture{ID: uuid.New(), Direction: ci.direction, PlateNumber: ci.plate, Read: true,
		Source: limit(req.Source, captureMaxText), CreatedAt: now}
	if c.PlateNumber == "" {
		c.PlateNumber = limit(NormalizePlate(req.PlateNumber), captureMaxText)
	}
	if ci.cam != nil {
		id := ci.cam.ID
		c.CameraID, c.CameraCode, c.BranchID = &id, ci.cam.Code, ci.cam.BranchID
	} else {
		c.CameraCode = limit(req.CameraID, captureMaxText)
	}
	if ci.branch != nil {
		c.BranchID = ci.branch.ID
	}
	if t := req.Timestamp; t != nil && !t.IsZero() && now.Sub(*t) < 10*time.Minute && t.Sub(now) < time.Minute {
		c.CapturedAt = t
	}
	switch {
	case procErr != nil:
		c.ResultMessage = limit("Xato: "+procErr.Error(), captureMaxNote)
	case res != nil:
		c.ResultMessage = limit(res.Message, captureMaxNote)
		if res.Session != nil {
			sid := res.Session.ID
			c.SessionID = &sid
		}
	}
	if p, err := s.saveImage(req.PlateSnapshotBase64, req.PlateSnapshotBytes, now); err == nil {
		c.PlateImageURL = p
	} else if !errors.Is(err, errNoImage) {
		log.Printf("[Capture] %s: raqam rasmi saqlanmadi: %v\n", c.PlateNumber, err)
	}
	switch {
	case strings.HasPrefix(ci.snapshotPath, "/uploads/"):
		c.ImageURL = ci.snapshotPath
	case !ci.skipFrame:
		if p, err := s.saveImage(req.SnapshotBase64, req.SnapshotBytes, now); err == nil {
			c.ImageURL = p
		} else if !errors.Is(err, errNoImage) {
			log.Printf("[Capture] %s: kadr saqlanmadi: %v\n", c.PlateNumber, err)
		}
	}
	if err := s.repos.Capture.Create(c); err != nil {
		log.Printf("[Capture] %s: yozuv saqlanmadi: %v\n", c.PlateNumber, err)
	}
}

func (s *captureService) RecordUnread(req UnreadCaptureRequest) (*domain.CameraCapture, error) {
	cam, err := resolveCamera(s.repos, req.CameraID)
	if err != nil || cam == nil {
		return nil, nil
	}
	now := s.now()
	if max := s.cfg.CaptureDailyLimit; max > 0 {
		day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
		if n, err := s.repos.Capture.CountUnreadSince(cam.ID, day); err != nil {
			return nil, err
		} else if n >= int64(max) {
			return nil, nil
		}
	}
	id := cam.ID
	c := &domain.CameraCapture{ID: uuid.New(), BranchID: cam.BranchID, CameraID: &id, CameraCode: cam.Code,
		Direction: cam.Direction, Reason: limit(req.Reason, captureMaxNote), Source: "capture-service", CreatedAt: now}
	if t := req.At; t != nil && !t.IsZero() && now.Sub(*t) < 10*time.Minute && t.Sub(now) < time.Minute {
		c.CapturedAt = t
	}
	for _, r := range req.RawReads {
		if len(c.RawReads) == captureMaxReads {
			break
		}
		if t := limit(NormalizePlate(r.Text), captureMaxText); t != "" {
			c.RawReads = append(c.RawReads, domain.CaptureRead{Text: t, Count: max(1, r.Count)})
		}
	}
	if p, err := s.saveImage(req.SnapshotBase64, nil, now); err == nil {
		c.ImageURL = p
	} else if !errors.Is(err, errNoImage) {
		log.Printf("[Capture] %s: o'qilmagan mashina kadri saqlanmadi: %v\n", cam.Code, err)
	}
	if p, err := s.saveImage(req.PlateSnapshotBase64, nil, now); err == nil {
		c.PlateImageURL = p
	}
	if err := s.repos.Capture.Create(c); err != nil {
		return nil, err
	}
	return c, nil
}

func (s *captureService) List(f repository.CaptureFilter) ([]domain.CameraCapture, int64, error) {
	return s.repos.Capture.List(f)
}

func (s *captureService) RunCleanup(ctx context.Context, every time.Duration) {
	if s.cfg.CaptureRetentionDays <= 0 || every <= 0 {
		return
	}
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		s.cleanup()
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (s *captureService) cleanup() {
	now := s.now()
	keepFrom := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location()).
		AddDate(0, 0, -s.cfg.CaptureRetentionDays)
	n, err := s.repos.Capture.DeleteBefore(keepFrom)
	if err != nil {
		log.Printf("[Capture] eski kadrlarni o'chirishda xato: %v\n", err)
		return
	}
	dirs, _ := os.ReadDir(filepath.Join(s.uploadDir, captureDir))
	removed := 0
	for _, d := range dirs {
		day, err := time.ParseInLocation("2006-01-02", d.Name(), now.Location())
		if err != nil || !d.IsDir() || !day.Before(keepFrom) {
			continue
		}
		if err := os.RemoveAll(filepath.Join(s.uploadDir, captureDir, d.Name())); err == nil {
			removed++
		}
	}
	if n > 0 || removed > 0 {
		log.Printf("[Capture] %d ta eski kadr va %d kunlik papka o'chirildi\n", n, removed)
	}
}

var errNoImage = errors.New("rasm yo'q")

// saveImage writes a JPEG (base64, or raw bytes from a trusted caller) to
// the captures folder of the day and returns its URL.
func (s *captureService) saveImage(b64 string, raw []byte, now time.Time) (string, error) {
	data := raw
	if len(data) == 0 {
		if b64 == "" {
			return "", errNoImage
		}
		if i := strings.IndexByte(b64, ','); i >= 0 && strings.HasPrefix(b64, "data:") {
			b64 = b64[i+1:]
		}
		if base64.StdEncoding.DecodedLen(len(b64)) > captureMaxImage {
			return "", fmt.Errorf("rasm juda katta")
		}
		d, err := base64.StdEncoding.DecodeString(b64)
		if err != nil {
			return "", fmt.Errorf("base64: %w", err)
		}
		data = d
	}
	if len(data) > captureMaxImage {
		return "", fmt.Errorf("rasm juda katta (%d bayt)", len(data))
	}
	if !bytes.HasPrefix(data, []byte{0xFF, 0xD8, 0xFF}) {
		return "", fmt.Errorf("JPEG emas")
	}
	day := now.Format("2006-01-02")
	dir := filepath.Join(s.uploadDir, captureDir, day)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return "", err
	}
	name := uuid.NewString() + ".jpg"
	if err := os.WriteFile(filepath.Join(dir, name), data, 0644); err != nil {
		return "", err
	}
	return "/uploads/" + captureDir + "/" + day + "/" + name, nil
}

func limit(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) > n {
		return s[:n]
	}
	return s
}

// resolveCamera: by UUID or code (as anprService.ResolveCamera).
func resolveCamera(repos *repository.RepositoryContainer, idOrCode string) (*domain.Camera, error) {
	if idOrCode == "" {
		return nil, errors.New("kamera ko'rsatilmagan")
	}
	if id, err := uuid.Parse(idOrCode); err == nil {
		return repos.Camera.GetByID(id)
	}
	return repos.Camera.GetByCode(idOrCode)
}
