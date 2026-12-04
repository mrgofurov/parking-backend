package agent

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"time"
)

// CaptureURL is the capture-service on this PC (docker-compose.edge.yml
// publishes it on localhost only). Replaced in tests.
var CaptureURL = "http://127.0.0.1:8086"

const (
	frameWidth = 640
	// Frames share the WebSocket with the barrier commands: a big one on a
	// slow uplink delays the barrier. Also catches an old capture-service
	// that ignores the width.
	frameMaxBytes = 100 << 10
)

var (
	cameraCode  = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	frameClient = &http.Client{Timeout: 4 * time.Second}
)

// captureFrame reads the current picture of a lane camera.
func captureFrame(camera string) ([]byte, error) {
	if !cameraCode.MatchString(camera) {
		return nil, errors.New("kamera kodi noto'g'ri")
	}
	resp, err := frameClient.Get(fmt.Sprintf("%s/api/v1/cameras/%s/snapshot?width=%d", CaptureURL, camera, frameWidth))
	if err != nil {
		return nil, errors.New("capture-service javob bermadi")
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return nil, errors.New("capture-service bu kamerani o'qimayapti")
	case http.StatusServiceUnavailable:
		return nil, errors.New("kameradan tasvir kelmayapti")
	default:
		return nil, fmt.Errorf("capture-service: HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, frameMaxBytes+1))
	if err != nil {
		return nil, errors.New("capture-service javobi uzilib qoldi")
	}
	if len(data) > frameMaxBytes {
		return nil, errors.New("tasvir juda katta, capture-service'ni yangilang")
	}
	return data, nil
}
