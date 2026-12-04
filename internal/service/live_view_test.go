package service

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/smart-parking/parking-backend/internal/domain"
	"github.com/smart-parking/parking-backend/internal/pkg/agentproto"
)

// fakeFrames is an agent whose frames take a while.
type fakeFrames struct {
	took         time.Duration
	err          map[string]error // by camera code; "" = the agent cannot be reached
	calls        atomic.Int32
	busy, maxOne atomic.Int32
}

func (f *fakeFrames) Frame(_ context.Context, _ uuid.UUID, camera string) (agentproto.Message, error) {
	f.calls.Add(1)
	if n := f.busy.Add(1); n > f.maxOne.Load() {
		f.maxOne.Store(n)
	}
	defer f.busy.Add(-1)
	time.Sleep(f.took)
	if err := f.err[""]; err != nil {
		return agentproto.Message{}, err
	}
	if err := f.err[camera]; err != nil {
		return agentproto.Message{Type: agentproto.TypeResult}, err
	}
	return agentproto.Message{Type: agentproto.TypeResult, OK: true, JPEG: []byte(camera)}, nil
}

// newLiveViewEnv: an entry and an exit camera behind one agent.
func newLiveViewEnv(t *testing.T, src *fakeFrames) (v *LiveView, entry, exit uuid.UUID) {
	t.Helper()
	e := newExitEnv(t)
	agent := uuid.New()
	e.barrier.AgentID = &agent
	if err := e.repos.Barrier.Update(e.barrier); err != nil {
		t.Fatal(err)
	}
	e.cam.Source = domain.CameraSourceCapture
	in := &domain.Camera{ID: uuid.New(), Code: "cam-entry", Name: "Kirish", BranchID: e.cam.BranchID,
		Direction: domain.DirectionEntry, Source: domain.CameraSourceCapture}
	if err := e.repos.Camera.Update(e.cam); err != nil {
		t.Fatal(err)
	}
	if err := e.repos.Camera.Create(in); err != nil {
		t.Fatal(err)
	}
	return NewLiveView(e.repos.Camera, e.repos.Barrier, src), in.ID, e.cam.ID
}

// Frames share the socket with the barrier commands: one at a time per agent,
// and the uplink rests as long as the last frame took.
func TestLiveViewOneFrameAtATimePerAgent(t *testing.T) {
	src := &fakeFrames{took: 40 * time.Millisecond}
	v, entry, exit := newLiveViewEnv(t, src)

	start := time.Now()
	var wg sync.WaitGroup
	for i := 0; i < 5; i++ { // five viewers of each camera
		for _, id := range []uuid.UUID{entry, exit} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if _, err := v.Frame(id); err != nil {
					t.Error(err)
				}
			}()
		}
	}
	wg.Wait()
	if n := src.maxOne.Load(); n != 1 {
		t.Fatalf("%d frames at once", n)
	}
	if n := src.calls.Load(); n != 2 {
		t.Fatalf("viewers do not share frames: %d fetched", n)
	}
	if d := time.Since(start); d < 120*time.Millisecond {
		t.Fatalf("no rest between frames: %s", d)
	}
}

func TestLiveViewFailurePausesOnlyThatCamera(t *testing.T) {
	src := &fakeFrames{err: map[string]error{"cam-entry": errors.New("kameradan tasvir kelmayapti")}}
	v, entry, exit := newLiveViewEnv(t, src)
	for i := 0; i < 3; i++ {
		if _, err := v.Frame(entry); err == nil {
			t.Fatal("want the camera's error")
		}
	}
	if n := src.calls.Load(); n != 1 {
		t.Fatalf("a failing camera was asked %d times", n)
	}
	if jpeg, err := v.Frame(exit); err != nil || string(jpeg) != "cam-exit" {
		t.Fatalf("the other camera: %q %v", jpeg, err)
	}
}

func TestLiveViewUnreachableAgentIsPaused(t *testing.T) {
	src := &fakeFrames{err: map[string]error{"": ErrAgentTimeout}}
	v, entry, exit := newLiveViewEnv(t, src)
	_, _ = v.Frame(entry)
	if _, err := v.Frame(exit); !errors.Is(err, ErrAgentTimeout) {
		t.Fatalf("got %v", err)
	}
	if n := src.calls.Load(); n != 1 {
		t.Fatalf("a silent agent was asked %d times", n)
	}
}

func TestLiveViewOldAgent(t *testing.T) {
	src := &fakeFrames{err: map[string]error{"cam-exit": errors.New("noma'lum buyruq: frame")}}
	v, _, exit := newLiveViewEnv(t, src)
	if _, err := v.Frame(exit); err == nil || !strings.Contains(err.Error(), "yangilang") {
		t.Fatalf("got %v", err)
	}
}
