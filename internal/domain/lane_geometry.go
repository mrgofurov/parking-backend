package domain

import (
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
)

// Lane geometry drawn by the admin on a live frame of a lane camera.
//
// On 2026-12-08 the entry camera opened the barrier for a car passing on the
// road, for the camera's own OSD text and for cars that drove up to the
// barrier and turned back; the exit camera read cars that had just come in
// (and closed their sessions free) and a car parked far behind the exit. The
// capture-service now sends a plate only while the car stands in the lane's
// zone, and an entry camera's confirm line tells a car that came in from one
// that turned back.

// NormPoint is a point in a camera frame as a fraction of its width (X) and
// height (Y), 0..1, so it holds for the main stream, the sub-stream and the
// snapshot alike. JSON: [x, y].
type NormPoint struct {
	X float64
	Y float64
}

func (p NormPoint) MarshalJSON() ([]byte, error) {
	return json.Marshal([2]float64{p.X, p.Y})
}

func (p *NormPoint) UnmarshalJSON(b []byte) error {
	var xy [2]float64
	if err := json.Unmarshal(b, &xy); err != nil {
		return err
	}
	p.X, p.Y = xy[0], xy[1]
	return nil
}

// NormPoints is stored as a JSON text column; empty = not drawn.
type NormPoints []NormPoint

func (ps NormPoints) Value() (driver.Value, error) {
	if len(ps) == 0 {
		return nil, nil
	}
	b, err := json.Marshal([]NormPoint(ps))
	return string(b), err
}

func (ps *NormPoints) Scan(src any) error {
	var b []byte
	switch v := src.(type) {
	case nil:
		*ps = nil
		return nil
	case string:
		b = []byte(v)
	case []byte:
		b = v
	default:
		return fmt.Errorf("NormPoints: unexpected %T", src)
	}
	if len(b) == 0 {
		*ps = nil
		return nil
	}
	var out []NormPoint
	if err := json.Unmarshal(b, &out); err != nil {
		return err
	}
	*ps = out
	return nil
}

const (
	laneZoneMinPoints = 3
	laneZoneMaxPoints = 12
)

// ValidateLaneGeometry checks what the admin drew. Errors are shown to the
// admin as they are.
func ValidateLaneGeometry(direction DirectionType, zone, line NormPoints) error {
	for _, p := range append(append(NormPoints{}, zone...), line...) {
		if p.X < 0 || p.X > 1 || p.Y < 0 || p.Y > 1 {
			return errors.New("Nuqta kadrdan tashqarida")
		}
	}
	if n := len(zone); n != 0 && (n < laneZoneMinPoints || n > laneZoneMaxPoints) {
		return fmt.Errorf("Zona %d–%d nuqtadan iborat bo'lishi kerak", laneZoneMinPoints, laneZoneMaxPoints)
	}
	switch len(line) {
	case 0:
	case 2:
		if direction != DirectionEntry {
			return errors.New("Tasdiqlash chizig'i faqat kirish kamerasi uchun")
		}
		if line[0] == line[1] {
			return errors.New("Chiziqning ikki uchi bir joyda")
		}
	default:
		return errors.New("Chiziq 2 nuqtadan iborat bo'lishi kerak")
	}
	return nil
}
