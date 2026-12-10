package service

import (
	"errors"
	"log"
	"time"

	"github.com/smart-parking/parking-backend/internal/domain"
	"gorm.io/gorm"
)

// Matching a misread exit plate to the car's open session.
//
// On 2026-12-08 most exit cars left stuck at the barrier were read with one
// character or the region code wrong at one of the two gates: entry 01L730OC /
// exit 01L730QC, entry 01Z238TB / exit 30Z238TB. The exact lookup found no
// session, the monitor said "entry not recorded" and the barrier stayed shut
// until an operator came.
//
// An exit read with no open session, nothing closed recently and no held
// payment is matched against the branch's open sessions. It is taken only
// when exactly one session is close and every other one is clearly farther,
// so a car with a similar plate parked inside never gets charged instead.

// plateLookalikes: characters the plate OCR mixes up on Uzbek plates. Both
// sides map to one symbol, so such a swap costs nothing.
var plateLookalikes = map[byte]byte{
	'O': '0', 'Q': '0', 'D': '0',
	'I': '1',
	'B': '8',
	'S': '5',
	'Z': '2',
	'G': '6',
}

const (
	// A read shorter than this is too little to go on (a fragment, OSD text).
	plateMatchMinLen = 6
	// Largest accepted cost: one character changed, missing or extra, or the
	// region code alone wrong / dropped.
	plateMatchMaxCost = 1
)

func canonPlate(p string) string {
	b := []byte(p)
	for i, c := range b {
		if r, ok := plateLookalikes[c]; ok {
			b[i] = r
		}
	}
	return string(b)
}

// splitRegion: Uzbek plates start with a two-digit region code ("01", "30").
// A read without it (the code's boxed frame was cut off) has region "". In a
// full-length read (8+) a lookalike letter there is the digit ("O1" → "01").
func splitRegion(p string) (region, body string) {
	if len(p) >= 8 {
		p = canonPlate(p[:2]) + p[2:]
	}
	if len(p) >= 2 && isDigit(p[0]) && isDigit(p[1]) {
		return p[:2], p[2:]
	}
	return "", p
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

// plateMatchCost: how far a read is from a stored plate. Lookalike characters
// cost nothing; each other edit in the part after the region costs 1; a
// different or missing region costs 1 (the boxed region code is misread far
// more often than the rest, and as a whole).
func plateMatchCost(read, stored string) int {
	rr, rb := splitRegion(read)
	sr, sb := splitRegion(stored)
	cost := plateDistance(canonPlate(rb), canonPlate(sb))
	if rr != sr {
		cost++
	}
	return cost
}

// plateDistance is the Levenshtein distance of a and b.
func plateDistance(a, b string) int {
	row := make([]int, len(b)+1)
	for j := range row {
		row[j] = j
	}
	for i := 1; i <= len(a); i++ {
		diag := row[0]
		row[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			diag, row[j] = row[j], min(diag+cost, row[j]+1, row[j-1]+1)
		}
	}
	return row[len(b)]
}

// bestPlateMatch returns the one session whose plate is within
// plateMatchMaxCost of read while every other plate — open sessions and the
// `others` (cars that paid and are driving out) — is at least two steps
// farther than it, or nil.
func bestPlateMatch(read string, sessions []domain.ParkingSession, others ...string) *domain.ParkingSession {
	if len(read) < plateMatchMinLen {
		return nil
	}
	var best *domain.ParkingSession
	bestCost, second := 1<<30, 1<<30
	for i := range sessions {
		p := NormalizePlate(sessions[i].PlateNumber)
		if p == read {
			return nil // the exact lookup should have found it: don't guess
		}
		c := plateMatchCost(read, p)
		switch {
		case c < bestCost:
			second, bestCost, best = bestCost, c, &sessions[i]
		case c < second:
			second = c
		}
	}
	// A paid car seen again while driving out must not become a parked car
	// that looks like it: that car's QR would hold the lane, or a free one
	// would open the barrier for whoever is behind.
	for _, o := range others {
		if c := plateMatchCost(read, NormalizePlate(o)); c < second {
			second = c
		}
	}
	if best == nil || bestCost > plateMatchMaxCost || second <= bestCost+1 {
		return nil
	}
	return best
}

// resolveExitPlate returns the plate of the open session an exit read most
// likely belongs to, or plate itself. Only a read that finds nothing by its
// own plate is changed: no open session, no session closed within
// max(REOPEN_GUARD_SECONDS, EXIT_GRACE_MINUTES) (a paid car driving out) and
// no held payment.
func (s *anprService) resolveExitPlate(plate string, branch *domain.Branch, cam *domain.Camera) string {
	if branch == nil {
		return plate
	}
	if _, err := s.activeOrRevived(plate); !errors.Is(err, gorm.ErrRecordNotFound) {
		return plate // found, or the database failed: nothing to correct
	}
	if s.display.HasHeldPayment(cam, plate) {
		return plate
	}
	window := max(time.Duration(s.cfg.ReopenGuardSeconds)*time.Second, time.Duration(s.cfg.ExitGraceMinutes)*time.Minute)
	if _, err := s.repos.ParkingSession.FindRecentlyClosedByPlate(plate, time.Now().Add(-window)); !errors.Is(err, gorm.ErrRecordNotFound) {
		return plate
	}
	sessions, err := s.repos.ParkingSession.ListActivePlates(branch.ID)
	if err != nil {
		return plate
	}
	closed, err := s.repos.ParkingSession.ListRecentlyClosedPlates(branch.ID, time.Now().Add(-window-heldPaymentTTL))
	if err != nil {
		return plate
	}
	others := s.display.HeldPaymentPlates(cam)
	for _, c := range closed {
		others = append(others, c.PlateNumber)
	}
	m := bestPlateMatch(plate, sessions, others...)
	if m == nil {
		return plate
	}
	matched := NormalizePlate(m.PlateNumber)
	log.Printf("[ANPR] chiqish: %s sessiyasi yo'q — %s (kirish %s) deb olindi, xato o'qilgan\n",
		plate, matched, m.EntryTime.Format("02.01 15:04"))
	return matched
}

// reviveWindow: how long after the stale sweep cancelled a session its car
// is still recognised at an exit.
const reviveWindow = 30 * 24 * time.Hour

// activeOrRevived is FindActiveByPlate, except that a session the stale sweep
// cancelled (open longer than STALE_SESSION_HOURS) is reopened when the car
// turns up at an exit, so the exit is recorded on it instead of "entry not
// recorded". It is not billed: handleExit lets a session that old out free
// (business rule 2026-12-10).
func (s *anprService) activeOrRevived(plate string) (*domain.ParkingSession, error) {
	ses, err := s.repos.ParkingSession.FindActiveByPlate(plate)
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return ses, err
	}
	ok, rerr := s.repos.ParkingSession.ReviveAutoCancelled(plate, time.Now().Add(-reviveWindow))
	if rerr != nil {
		log.Printf("[ANPR] %s: avtomatik bekor qilingan sessiyani tiklab bo'lmadi: %v\n", plate, rerr)
		return nil, err
	}
	if !ok {
		return nil, err
	}
	log.Printf("[ANPR] %s: avtomatik bekor qilingan sessiya chiqishda qayta ochildi\n", plate)
	return s.repos.ParkingSession.FindActiveByPlate(plate)
}
