package service

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/smart-parking/parking-backend/internal/domain"
	"github.com/smart-parking/parking-backend/internal/repository"
)

// A tiny JPEG: only the magic bytes matter to saveImage.
var jpeg = append([]byte{0xFF, 0xD8, 0xFF, 0xE0}, []byte("fake-jpeg-body")...)

func jpegB64() string { return base64.StdEncoding.EncodeToString(jpeg) }

func newCaptureEnv(t *testing.T) (*exitEnv, *captureService, string) {
	t.Helper()
	e := newExitEnv(t)
	if err := e.db.AutoMigrate(&domain.CameraCapture{}); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	e.anpr.cfg.UploadDir, e.anpr.uploadDir = dir, dir
	e.anpr.cfg.CaptureRetentionDays, e.anpr.cfg.CaptureDailyLimit = 7, 2
	cs := NewCaptureService(e.anpr.cfg, e.repos).(*captureService)
	e.anpr.SetCaptureService(cs)
	return e, cs, dir
}

func captures(t *testing.T, e *exitEnv) []domain.CameraCapture {
	t.Helper()
	items, _, err := e.repos.Capture.List(repository.CaptureFilter{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	return items
}

// Every read is recorded with the backend's answer: its full frame is the
// session snapshot, its plate crop a file of its own (no plate in the name).
func TestCaptureOfARead(t *testing.T) {
	e, _, dir := newCaptureEnv(t)
	e.parked(t, "01A111AA", 5*time.Minute)
	res, err := e.anpr.ProcessEvent(&ANPREventRequest{PlateNumber: "01A111AA", CameraID: e.cam.Code, Confidence: 95,
		SnapshotBase64: jpegB64(), PlateSnapshotBase64: jpegB64(), Source: "capture-service"})
	if err != nil || !res.BarrierOpened {
		t.Fatalf("read: %+v %v", res, err)
	}
	got := captures(t, e)
	if len(got) != 1 {
		t.Fatalf("%d captures", len(got))
	}
	c := got[0]
	if !c.Read || c.PlateNumber != "01A111AA" || c.CameraID == nil || *c.CameraID != e.cam.ID || c.ResultMessage != res.Message ||
		c.SessionID == nil || c.Direction != domain.DirectionExit {
		t.Fatalf("capture: %+v", c)
	}
	if !strings.HasPrefix(c.ImageURL, "/uploads/01A111AA_") {
		t.Fatalf("full frame should be the session snapshot: %q", c.ImageURL)
	}
	if !strings.HasPrefix(c.PlateImageURL, "/uploads/captures/") || strings.Contains(c.PlateImageURL, "01A111AA") {
		t.Fatalf("plate crop: %q", c.PlateImageURL)
	}
	if _, err := os.Stat(filepath.Join(dir, strings.TrimPrefix(c.PlateImageURL, "/uploads/"))); err != nil {
		t.Fatal(err)
	}

	// A duplicate keeps only its plate crop.
	e.anpr.ProcessEvent(&ANPREventRequest{PlateNumber: "01A111AA", CameraID: e.cam.Code, Confidence: 95,
		SnapshotBase64: jpegB64(), PlateSnapshotBase64: jpegB64()})
	got = captures(t, e)
	if len(got) != 2 || got[0].ImageURL != "" || got[0].PlateImageURL == "" {
		t.Fatalf("duplicate: %+v", got[0])
	}
}

// A low-confidence read (no session snapshot) keeps its frame as its own file.
func TestCaptureOfAnIgnoredReadKeepsItsFrame(t *testing.T) {
	e, _, _ := newCaptureEnv(t)
	e.cam.MinConfidence = 80
	e.db.Save(e.cam)
	res, _ := e.anpr.ProcessEvent(&ANPREventRequest{PlateNumber: "01A111AA", CameraID: e.cam.Code, Confidence: 40,
		SnapshotBase64: jpegB64()})
	if !res.Ignored {
		t.Fatalf("not ignored: %+v", res)
	}
	c := captures(t, e)[0]
	if !strings.HasPrefix(c.ImageURL, "/uploads/captures/") || !strings.Contains(c.ResultMessage, "Aniqlik past") {
		t.Fatalf("capture: %+v", c)
	}
}

// An unread car: stored once with its OCR texts, capped per camera and day;
// anything that is not a JPEG is not written.
func TestCaptureOfAnUnreadCar(t *testing.T) {
	e, cs, _ := newCaptureEnv(t)
	req := UnreadCaptureRequest{CameraID: e.cam.Code, Reason: "mashina yaqinlashmayapti",
		RawReads:       []domain.CaptureRead{{Text: "cc20gb", Count: 3}, {Text: "X94238", Count: 1}},
		SnapshotBase64: jpegB64(), PlateSnapshotBase64: base64.StdEncoding.EncodeToString([]byte("<html>"))}
	c, err := cs.RecordUnread(req)
	if err != nil || c == nil {
		t.Fatalf("unread: %v %v", c, err)
	}
	if c.Read || c.PlateNumber != "" || len(c.RawReads) != 2 || c.RawReads[0].Text != "CC20GB" || c.ImageURL == "" || c.PlateImageURL != "" {
		t.Fatalf("capture: %+v", c)
	}
	if c, _ := cs.RecordUnread(req); c == nil {
		t.Fatal("second unread not stored")
	}
	if c, _ := cs.RecordUnread(req); c != nil {
		t.Fatal("daily cap ignored")
	}
	if c, _ := cs.RecordUnread(UnreadCaptureRequest{CameraID: "cam-nope"}); c != nil {
		t.Fatal("unknown camera stored")
	}
	f := false
	items, total, _ := e.repos.Capture.List(repository.CaptureFilter{Read: &f})
	if total != 2 || len(items) != 2 {
		t.Fatalf("unread list: %d", total)
	}
}

// Old captures go, with their day folders; today's stay.
func TestCaptureCleanup(t *testing.T) {
	e, cs, dir := newCaptureEnv(t)
	old := time.Now().AddDate(0, 0, -10)
	cs.now = func() time.Time { return old }
	if _, err := cs.RecordUnread(UnreadCaptureRequest{CameraID: e.cam.Code, SnapshotBase64: jpegB64()}); err != nil {
		t.Fatal(err)
	}
	cs.now = time.Now
	if _, err := cs.RecordUnread(UnreadCaptureRequest{CameraID: e.cam.Code, SnapshotBase64: jpegB64()}); err != nil {
		t.Fatal(err)
	}
	cs.cleanup()
	if got := captures(t, e); len(got) != 1 {
		t.Fatalf("%d captures left", len(got))
	}
	if _, err := os.Stat(filepath.Join(dir, captureDir, old.Format("2006-01-02"))); !os.IsNotExist(err) {
		t.Fatal("old day folder kept")
	}
	if _, err := os.Stat(filepath.Join(dir, captureDir, time.Now().Format("2006-01-02"))); err != nil {
		t.Fatal("today's folder removed")
	}
}
