package domain

import (
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// CameraCapture: one frame a camera took of a car, for debugging plate
// recognition in the admin panel (user request 2026-12-10). Every plate read
// that reaches the backend is one (with the backend's answer), and so is a
// car the capture-service saw but could not read (one per car). Kept
// CAPTURE_RETENTION_DAYS, then deleted with the files it owns.
type CameraCapture struct {
	ID         uuid.UUID     `gorm:"type:uuid;primaryKey" json:"id"`
	BranchID   uuid.UUID     `gorm:"type:uuid;index" json:"branch_id"`
	CameraID   *uuid.UUID    `gorm:"type:uuid;index:idx_capture_camera_time,priority:1" json:"camera_id"`
	CameraCode string        `json:"camera_code"`
	Direction  DirectionType `json:"direction"`
	// PlateNumber: normalized; "" when the plate was not read.
	PlateNumber string `gorm:"index" json:"plate_number"`
	// Read: a plate read sent to the backend; false = car seen, plate not
	// confirmed.
	Read     bool        `gorm:"column:is_read;index:idx_capture_read_time,priority:1" json:"read"`
	RawReads CaptureText `gorm:"type:text" json:"raw_reads"`
	// Reason: why an unread car's plate was not sent (Uzbek), or "".
	Reason string `json:"reason"`
	// ResultMessage: the backend's answer to a read (Uzbek), or "".
	ResultMessage string     `json:"result_message"`
	SessionID     *uuid.UUID `gorm:"type:uuid" json:"session_id"`
	// ImageURL / PlateImageURL: "/uploads/..." or "". A read's full frame is
	// its session's snapshot (never deleted with the capture); files under
	// /uploads/captures/ belong to the capture.
	ImageURL      string     `json:"image_url"`
	PlateImageURL string     `json:"plate_image_url"`
	Source        string     `json:"source"`
	CapturedAt    *time.Time `json:"captured_at"`
	CreatedAt     time.Time  `gorm:"index;index:idx_capture_camera_time,priority:2;index:idx_capture_read_time,priority:2" json:"created_at"`
}

// CaptureRead: one OCR text seen on a car and how many frames gave it.
type CaptureRead struct {
	Text  string `json:"text"`
	Count int    `json:"count"`
}

// CaptureText: the OCR texts of a capture, stored as JSON text.
type CaptureText []CaptureRead

func (c CaptureText) Value() (driver.Value, error) {
	if len(c) == 0 {
		return nil, nil
	}
	b, err := json.Marshal(c)
	return string(b), err
}

func (c *CaptureText) Scan(v interface{}) error {
	var b []byte
	switch t := v.(type) {
	case nil:
		*c = nil
		return nil
	case string:
		b = []byte(t)
	case []byte:
		b = t
	default:
		return fmt.Errorf("CaptureText: unsupported type %T", v)
	}
	if len(b) == 0 {
		*c = nil
		return nil
	}
	return json.Unmarshal(b, c)
}
