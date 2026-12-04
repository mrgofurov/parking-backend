package service

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/smart-parking/parking-backend/internal/domain"
	"github.com/smart-parking/parking-backend/internal/pkg/agentproto"
	"github.com/smart-parking/parking-backend/internal/repository"
)

var ErrCameraNotFound = errors.New("kamera topilmadi")

// FrameSource fetches one picture from a device-agent (AgentHub).
type FrameSource interface {
	Frame(ctx context.Context, agentID uuid.UUID, camera string) (agentproto.Message, error)
}

// LiveView shows branch cameras in the admin panel, one picture at a time.
//
// Pictures travel on the same WebSocket as the barrier commands. Measured on a
// 256 kbit/s uplink, unlimited frames delayed a barrier open by up to 17 s.
// So each agent sends one frame at a time and then rests for as long as that
// frame took: at least half of the uplink stays free.
type LiveView struct {
	cameras  repository.CameraRepository
	barriers repository.BarrierRepository
	source   FrameSource

	// FrameTimeout is the agent's own time, not the viewer's: a viewer who
	// leaves must not free the slot while the frame is still on its way.
	FrameTimeout time.Duration
	// RetryAfter: no new attempts for this long after a failure.
	RetryAfter time.Duration

	mu    sync.Mutex
	slots map[uuid.UUID]*frameSlot // by agent
}

type frameSlot struct {
	mu        sync.Mutex
	restUntil time.Time
	frames    map[uuid.UUID]liveFrame   // by camera
	failed    map[uuid.UUID]liveFailure // by camera; uuid.Nil = the agent itself
}

type liveFrame struct {
	jpeg []byte
	at   time.Time
}

type liveFailure struct {
	err   error
	until time.Time
}

func NewLiveView(cameras repository.CameraRepository, barriers repository.BarrierRepository, source FrameSource) *LiveView {
	return &LiveView{cameras: cameras, barriers: barriers, source: source,
		FrameTimeout: 10 * time.Second, RetryAfter: 10 * time.Second, slots: map[uuid.UUID]*frameSlot{}}
}

// Frame returns the camera's current picture (JPEG).
func (v *LiveView) Frame(cameraID uuid.UUID) ([]byte, error) {
	asked := time.Now()
	cam, err := v.cameras.GetByID(cameraID)
	if err != nil || cam == nil {
		return nil, ErrCameraNotFound
	}
	if cam.Source != domain.CameraSourceCapture {
		return nil, errors.New("bu kamera turi uchun jonli tasvir yo'q")
	}
	barriers, err := v.barriers.List()
	if err != nil {
		return nil, err
	}
	agentID := cameraAgent(cam, barriers)
	if agentID == nil {
		return nil, errors.New("kamera filialida device-agent ulanmagan")
	}

	slot := v.slot(*agentID)
	slot.mu.Lock()
	defer slot.mu.Unlock()
	// Someone else's frame that arrived while this viewer waited will do.
	if f, ok := slot.frames[cam.ID]; ok && f.at.After(asked) {
		return f.jpeg, nil
	}
	for _, id := range []uuid.UUID{uuid.Nil, cam.ID} {
		if f, ok := slot.failed[id]; ok && time.Now().Before(f.until) {
			return nil, f.err
		}
	}
	time.Sleep(time.Until(slot.restUntil))

	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), v.FrameTimeout)
	defer cancel()
	res, err := v.source.Frame(ctx, *agentID, cam.Code)
	slot.restUntil = time.Now().Add(time.Since(start))
	if err != nil {
		key := uuid.Nil
		if res.Type != "" { // the agent answered: only this camera has a problem
			key = cam.ID
			if strings.Contains(err.Error(), "noma'lum buyruq") {
				err = errors.New("parkovkadagi device-agent eski, uni yangilang")
			}
		}
		slot.failed[key] = liveFailure{err: err, until: time.Now().Add(v.RetryAfter)}
		return nil, err
	}
	delete(slot.failed, cam.ID)
	delete(slot.failed, uuid.Nil)
	slot.frames[cam.ID] = liveFrame{jpeg: res.JPEG, at: time.Now()}
	return res.JPEG, nil
}

func (v *LiveView) slot(agentID uuid.UUID) *frameSlot {
	v.mu.Lock()
	defer v.mu.Unlock()
	s := v.slots[agentID]
	if s == nil {
		s = &frameSlot{frames: map[uuid.UUID]liveFrame{}, failed: map[uuid.UUID]liveFailure{}}
		v.slots[agentID] = s
	}
	return s
}
