package service

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/smart-parking/parking-backend/internal/domain"
)

// entryEnv: the exit test env plus an entry camera and barrier.
type entryEnv struct {
	*exitEnv
	entryCam *domain.Camera
}

func newEntryEnv(t *testing.T) *entryEnv {
	t.Helper()
	e := newExitEnv(t)
	e.anpr.cfg.StaleEventSeconds = 60
	barrier := &domain.Barrier{ID: uuid.New(), Name: "Kirish", BranchID: e.cam.BranchID, Direction: domain.DirectionEntry,
		ControlType: domain.BarrierControlNone, Status: domain.BarrierClosed}
	cam := &domain.Camera{ID: uuid.New(), Code: "cam-entry", Name: "Kirish", BranchID: e.cam.BranchID,
		Direction: domain.DirectionEntry, BarrierID: &barrier.ID}
	for _, v := range []interface{}{barrier, cam} {
		if err := e.db.Create(v).Error; err != nil {
			t.Fatal(err)
		}
	}
	return &entryEnv{exitEnv: e, entryCam: cam}
}

func (e *entryEnv) enter(t *testing.T, plate string) *ANPRProcessResult {
	t.Helper()
	e.anpr.recentEvents = map[string]time.Time{}
	res, err := e.anpr.ProcessEvent(&ANPREventRequest{PlateNumber: plate, CameraID: e.entryCam.Code, Confidence: 95})
	if err != nil {
		t.Fatalf("enter %s: %v", plate, err)
	}
	return res
}

func (e *entryEnv) abandon(t *testing.T, cam, code, plate string, at time.Time) *AbandonEntryResult {
	t.Helper()
	res, err := e.anpr.AbandonEntry(AbandonEntryRequest{CameraID: cam, SessionCode: code, PlateNumber: plate, At: &at})
	if err != nil {
		t.Fatalf("abandon: %v", err)
	}
	return res
}

func (e *entryEnv) status(t *testing.T, id uuid.UUID) *domain.ParkingSession {
	t.Helper()
	s, err := e.repos.ParkingSession.GetByID(id)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// A car that turned back at the entry barrier: its new session is cancelled
// and is not counted inside any more.
func TestAbandonEntryCancelsTheNewSession(t *testing.T) {
	e := newEntryEnv(t)
	res := e.enter(t, "01A123BC")
	if !res.NewSession || res.Session == nil {
		t.Fatalf("entry: %+v", res)
	}
	got := e.abandon(t, "cam-entry", res.Session.SessionCode, "01A123BC", time.Now())
	if !got.Cancelled {
		t.Fatalf("not cancelled: %+v", got)
	}
	s := e.status(t, res.Session.ID)
	if s.Status != domain.SessionCancelled || !strings.Contains(s.Notes, "Kirmadi") || s.AutoCancelledAt != nil {
		t.Fatalf("session: %s %q %v", s.Status, s.Notes, s.AutoCancelledAt)
	}
	if n, _ := e.repos.ParkingSession.CountActiveByBranch(&e.cam.BranchID); n != 0 {
		t.Fatalf("still inside: %d", n)
	}
	// It is not revived at the exit (the user chose a free exit instead).
	e.anpr.cfg.ExitOpenUnknown = true
	if out := e.read(t, "01A123BC"); !out.BarrierOpened || out.RequiresPayment {
		t.Fatalf("exit after abandon: %+v", out)
	}
}

// Every doubt keeps the session.
func TestAbandonEntryKeepsSessionWhenInDoubt(t *testing.T) {
	cases := []struct {
		name string
		run  func(t *testing.T, e *entryEnv, s *domain.ParkingSession) *AbandonEntryResult
	}{
		{"late report from a queue", func(t *testing.T, e *entryEnv, s *domain.ParkingSession) *AbandonEntryResult {
			return e.abandon(t, "cam-entry", s.SessionCode, s.PlateNumber, time.Now().Add(-2*time.Minute))
		}},
		{"report from the future", func(t *testing.T, e *entryEnv, s *domain.ParkingSession) *AbandonEntryResult {
			return e.abandon(t, "cam-entry", s.SessionCode, s.PlateNumber, time.Now().Add(5*time.Minute))
		}},
		{"other camera", func(t *testing.T, e *entryEnv, s *domain.ParkingSession) *AbandonEntryResult {
			return e.abandon(t, "cam-exit", s.SessionCode, s.PlateNumber, time.Now())
		}},
		{"other plate", func(t *testing.T, e *entryEnv, s *domain.ParkingSession) *AbandonEntryResult {
			return e.abandon(t, "cam-entry", s.SessionCode, "01A999ZZ", time.Now())
		}},
		{"unknown code", func(t *testing.T, e *entryEnv, s *domain.ParkingSession) *AbandonEntryResult {
			return e.abandon(t, "cam-entry", "PK-NOPE", s.PlateNumber, time.Now())
		}},
		{"unknown camera", func(t *testing.T, e *entryEnv, s *domain.ParkingSession) *AbandonEntryResult {
			return e.abandon(t, "cam-nope", s.SessionCode, s.PlateNumber, time.Now())
		}},
		{"read at the entry again (came back)", func(t *testing.T, e *entryEnv, s *domain.ParkingSession) *AbandonEntryResult {
			e.enter(t, s.PlateNumber)
			return e.abandon(t, "cam-entry", s.SessionCode, s.PlateNumber, time.Now())
		}},
		{"old session (re-entry of a car already inside)", func(t *testing.T, e *entryEnv, s *domain.ParkingSession) *AbandonEntryResult {
			e.db.Model(&domain.ParkingSession{}).Where("id = ?", s.ID).Update("entry_time", time.Now().Add(-time.Hour))
			return e.abandon(t, "cam-entry", s.SessionCode, s.PlateNumber, time.Now())
		}},
		{"already exited", func(t *testing.T, e *entryEnv, s *domain.ParkingSession) *AbandonEntryResult {
			now := time.Now()
			e.db.Model(&domain.ParkingSession{}).Where("id = ?", s.ID).Update("exit_time", &now)
			return e.abandon(t, "cam-entry", s.SessionCode, s.PlateNumber, time.Now())
		}},
		{"pending QR", func(t *testing.T, e *entryEnv, s *domain.ParkingSession) *AbandonEntryResult {
			pr := &domain.PaymentRequest{ID: uuid.New(), SessionID: s.ID, BranchID: s.BranchID, PlateNumber: s.PlateNumber,
				Provider: "MOCK", BillNumber: uuid.NewString(), Amount: 5000, Status: domain.PaymentRequestPending,
				ExpiresAt: time.Now().Add(time.Hour)}
			if err := e.db.Create(pr).Error; err != nil {
				t.Fatal(err)
			}
			return e.abandon(t, "cam-entry", s.SessionCode, s.PlateNumber, time.Now())
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newEntryEnv(t)
			res := e.enter(t, "01A123BC")
			before := e.status(t, res.Session.ID)
			got := c.run(t, e, res.Session)
			if got.Cancelled {
				t.Fatalf("cancelled: %+v", got)
			}
			if s := e.status(t, res.Session.ID); s.Status != before.Status {
				t.Fatalf("status changed: %s -> %s", before.Status, s.Status)
			}
		})
	}
}

// A car already inside read at the entry again is not a new session, so the
// capture-service does not watch it.
func TestEntryReadOfCarInsideIsNotNewSession(t *testing.T) {
	e := newEntryEnv(t)
	s := e.parked(t, "01A123BC", 3*time.Hour)
	res := e.enter(t, "01A123BC")
	if res.NewSession || res.Session == nil || res.Session.ID != s.ID {
		t.Fatalf("re-entry: %+v", res)
	}
}

// The camera form must not overwrite a zone drawn meanwhile.
func TestCameraFormKeepsLaneGeometry(t *testing.T) {
	e := newEntryEnv(t)
	zone := domain.NormPoints{{X: 0.1, Y: 0.5}, {X: 0.9, Y: 0.5}, {X: 0.9, Y: 1}, {X: 0.1, Y: 1}}
	line := domain.NormPoints{{X: 0, Y: 0.95}, {X: 1, Y: 0.9}}
	stale, _ := e.repos.Camera.GetByID(e.entryCam.ID)
	if err := e.repos.Camera.UpdateLaneGeometry(e.entryCam.ID, zone, line); err != nil {
		t.Fatal(err)
	}
	stale.Name = "Kirish 1"
	if err := e.repos.Camera.Update(stale); err != nil {
		t.Fatal(err)
	}
	got, _ := e.repos.Camera.GetByID(e.entryCam.ID)
	if got.Name != "Kirish 1" || len(got.LaneZone) != 4 || got.LaneZone[2] != zone[2] || len(got.ConfirmLine) != 2 {
		t.Fatalf("camera: %q zone %v line %v", got.Name, got.LaneZone, got.ConfirmLine)
	}
	// Cleared: stored as NULL, read back empty.
	if err := e.repos.Camera.UpdateLaneGeometry(e.entryCam.ID, nil, domain.NormPoints{}); err != nil {
		t.Fatal(err)
	}
	got, _ = e.repos.Camera.GetByID(e.entryCam.ID)
	if len(got.LaneZone) != 0 || len(got.ConfirmLine) != 0 {
		t.Fatalf("cleared: %v %v", got.LaneZone, got.ConfirmLine)
	}
}
