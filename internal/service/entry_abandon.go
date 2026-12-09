package service

import (
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/google/uuid"
	"github.com/smart-parking/parking-backend/internal/domain"
	"gorm.io/gorm"
)

// A car that drives up to the entry barrier and turns back gets a session
// all the same: the barrier opens on the plate read, before anyone can tell.
// On 2026-12-08 such sessions stayed ACTIVE all night. The capture-service
// watches the car against the confirm line drawn in the admin panel; when the
// car clearly drives back, it reports it here and the session is cancelled.
//
// A wrong cancel lets a real car out free ("entry not recorded"), so every
// doubt keeps the session: the report must be fresh, about the session the
// read created a moment ago, on the same camera, and the plate must not have
// been read at the entry again since (the car came back).

// abandonEntryWindow: the newest session an abandon report may still cancel
// (the watch itself lasts ENTRY_WATCH_SECONDS, 90 s by default).
const abandonEntryWindow = 10 * time.Minute

// reentryKeep: how long an entry read of an open session is remembered.
const reentryKeep = time.Hour

type AbandonEntryRequest struct {
	CameraID    string     `json:"camera_id"`
	SessionCode string     `json:"session_code"`
	PlateNumber string     `json:"plate_number"`
	At          *time.Time `json:"at,omitempty"`
}

type AbandonEntryResult struct {
	Cancelled bool   `json:"cancelled"`
	Reason    string `json:"reason,omitempty"`
}

func kept(reason string) *AbandonEntryResult {
	return &AbandonEntryResult{Reason: reason}
}

// AbandonEntry cancels the session of a car that turned back at the entry.
// Every case that does not apply is a result, not an error: the agent's
// offline queue stops replaying at the first failed call. Errors are
// database failures only.
func (s *anprService) AbandonEntry(req AbandonEntryRequest) (*AbandonEntryResult, error) {
	plate := NormalizePlate(req.PlateNumber)
	if plate == "" || req.SessionCode == "" || req.At == nil || req.At.IsZero() {
		return kept("so'rov to'liq emas"), nil
	}
	at := *req.At
	maxAge := abandonEntryWindow
	if s.cfg.StaleEventSeconds > 0 {
		// Same rule as a plate read: a report delivered late from a queue
		// may be about a car that has since come back.
		maxAge = time.Duration(s.cfg.StaleEventSeconds) * time.Second
	}
	if age := time.Since(at); age > maxAge || age < -time.Minute {
		log.Printf("[ANPR] %s: \"kirmadi\" xabari eskirgan (%s) — sessiya qoldirildi\n", plate, age.Round(time.Second))
		return kept("xabar eskirgan"), nil
	}
	cam, err := s.ResolveCamera(req.CameraID)
	if err != nil || cam == nil {
		return kept("kamera topilmadi"), nil
	}

	unlock := s.lockPlate(plate)
	defer unlock()

	ses, err := s.repos.ParkingSession.GetBySessionCode(req.SessionCode)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return kept("sessiya topilmadi"), nil
	}
	if err != nil {
		return nil, err
	}
	switch {
	case NormalizePlate(ses.PlateNumber) != plate:
		return kept("raqam mos emas"), nil
	case ses.EntryCameraID == nil || *ses.EntryCameraID != cam.ID:
		return kept("boshqa kamera"), nil
	case ses.Status != domain.SessionActive || ses.ExitTime != nil:
		return kept("sessiya ochiq emas"), nil
	case at.Sub(ses.EntryTime) > abandonEntryWindow || ses.EntryTime.Sub(at) > time.Minute:
		return kept("sessiya bu kirishniki emas"), nil
	case s.readAgainAtEntry(ses.ID):
		return kept("mashina kirishda qayta o'qilgan"), nil
	}

	note := fmt.Sprintf(" [Kirmadi — shlagbaumdan qaytib ketdi, %s]", at.Local().Format("15:04:05"))
	ok, err := s.repos.ParkingSession.CancelAbandonedEntry(ses.ID, note, time.Now())
	if err != nil {
		return nil, err
	}
	if !ok {
		return kept("sessiya o'zgargan"), nil
	}
	log.Printf("[ANPR] %s kirmadi (shlagbaumdan qaytib ketdi) — sessiya %s bekor qilindi\n", plate, ses.SessionCode)
	if branch, err := s.repos.Branch.GetByID(ses.BranchID); err == nil && branch != nil {
		s.broadcastOccupancy(branch)
	}
	return &AbandonEntryResult{Cancelled: true}, nil
}

// noteEntryReadAgain: an entry read hit a session that was already open (the
// car came back, or is still at the gate). An abandon report for it is then
// out of date.
func (s *anprService) noteEntryReadAgain(sessionID uuid.UUID) {
	now := time.Now()
	s.reentryMu.Lock()
	defer s.reentryMu.Unlock()
	if s.reentered == nil {
		s.reentered = make(map[uuid.UUID]time.Time)
	}
	for id, t := range s.reentered {
		if now.Sub(t) > reentryKeep {
			delete(s.reentered, id)
		}
	}
	s.reentered[sessionID] = now
}

func (s *anprService) readAgainAtEntry(sessionID uuid.UUID) bool {
	s.reentryMu.Lock()
	defer s.reentryMu.Unlock()
	_, ok := s.reentered[sessionID]
	return ok
}
