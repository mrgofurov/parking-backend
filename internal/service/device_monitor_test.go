package service

import (
	"context"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/google/uuid"
	"github.com/smart-parking/parking-backend/internal/domain"
	"github.com/smart-parking/parking-backend/internal/pkg/agentproto"
	"github.com/smart-parking/parking-backend/internal/pkg/barrierctl"
	"github.com/smart-parking/parking-backend/internal/repository"
	"gorm.io/gorm"
)

type fakeAgents struct {
	mu     sync.Mutex // the monitor calls Execute from several goroutines
	online bool
	alive  bool
	specs  []barrierctl.Spec
}

func (f *fakeAgents) IsOnline(uuid.UUID) bool { return f.online }
func (f *fakeAgents) Execute(_ context.Context, _ uuid.UUID, op string, spec barrierctl.Spec) (agentproto.Message, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.specs = append(f.specs, spec)
	p := barrierctl.PingResult{Status: "OFFLINE", Message: "no answer"}
	if f.alive {
		p = barrierctl.PingResult{Status: "ONLINE", Alive: true, PingMS: 3}
	}
	return agentproto.Message{OK: true, Ping: &p}, nil
}

type monEnv struct {
	db  *gorm.DB
	mon *DeviceMonitor
}

func newMonEnv(t *testing.T, agents AgentExecutor) *monEnv {
	t.Helper()
	db, err := gorm.Open(sqlite.Open("file:"+uuid.NewString()+"?mode=memory&cache=shared"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&domain.Camera{}, &domain.Barrier{}); err != nil {
		t.Fatal(err)
	}
	mon := NewDeviceMonitor(repository.NewCameraRepository(db), repository.NewBarrierRepository(db), agents, time.Minute)
	return &monEnv{db: db, mon: mon}
}

func (e *monEnv) health(t *testing.T, id uuid.UUID) domain.DeviceHealth {
	t.Helper()
	h, ok := e.mon.Get(id)
	if !ok {
		t.Fatalf("no health for %s", id)
	}
	return h
}

func TestMonitorBarrierHysteresis(t *testing.T) {
	e := newMonEnv(t, nil)
	alive := true
	e.mon.probe = func(barrierctl.Spec) barrierctl.PingResult {
		if alive {
			return barrierctl.PingResult{Status: "ONLINE", Alive: true}
		}
		return barrierctl.PingResult{Status: "OFFLINE", Message: "timeout"}
	}
	b := domain.Barrier{ID: uuid.New(), Name: "Kirish", Direction: domain.DirectionEntry,
		ControlType: domain.BarrierControlHikvisionGate, DeviceHost: "10.0.0.5"}
	soft := domain.Barrier{ID: uuid.New(), Name: "Soft", Direction: domain.DirectionExit, ControlType: domain.BarrierControlNone}
	e.db.Create(&b)
	e.db.Create(&soft)

	e.mon.CheckAll()
	if h := e.health(t, b.ID); h.Status != domain.DeviceOnline {
		t.Fatalf("want ONLINE, got %+v", h)
	}
	if h := e.health(t, soft.ID); h.Status != domain.DeviceSoftware || !h.Online {
		t.Fatalf("software barrier: %+v", h)
	}

	alive = false
	e.mon.CheckAll()
	if h := e.health(t, b.ID); h.Status != domain.DeviceOnline {
		t.Fatalf("one failed check must not flip to OFFLINE: %+v", h)
	}
	e.mon.CheckAll()
	if h := e.health(t, b.ID); h.Status != domain.DeviceOffline || h.Message != "timeout" {
		t.Fatalf("want OFFLINE after 2 failures, got %+v", h)
	}
	alive = true
	e.mon.CheckAll()
	if h := e.health(t, b.ID); h.Status != domain.DeviceOnline {
		t.Fatalf("one success must bring it back ONLINE: %+v", h)
	}
}

func TestMonitorCameraViaLaneAgent(t *testing.T) {
	agents := &fakeAgents{online: true, alive: true}
	e := newMonEnv(t, agents)
	e.mon.probe = func(barrierctl.Spec) barrierctl.PingResult {
		t.Fatal("camera behind an agent must not be probed from the backend")
		return barrierctl.PingResult{}
	}
	branch, agentID := uuid.New(), uuid.New()
	b := domain.Barrier{ID: uuid.New(), Name: "Kirish", BranchID: branch, Direction: domain.DirectionEntry,
		ControlType: domain.BarrierControlHikvisionGate, DeviceHost: "192.168.1.64", AgentID: &agentID}
	cam := domain.Camera{ID: uuid.New(), Name: "Kirish kamera", BranchID: branch, Direction: domain.DirectionEntry,
		Source: domain.CameraSourceHikvision, IPAddress: "192.168.1.64", Status: domain.CameraStatusOffline}
	e.db.Create(&b)
	e.db.Create(&cam)

	e.mon.CheckAll()
	h := e.health(t, cam.ID)
	if !h.Online || !h.ViaAgent {
		t.Fatalf("want ONLINE via agent, got %+v", h)
	}
	var found bool
	for _, s := range agents.specs {
		if s.RelayURL == "http://192.168.1.64:80/" {
			found = true
		}
	}
	if !found {
		t.Fatalf("camera port 80 was not probed via the agent: %+v", agents.specs)
	}
	var stored domain.Camera
	e.db.First(&stored, "id = ?", cam.ID)
	if stored.Status != domain.CameraStatusOnline {
		t.Fatalf("camera status not saved: %s", stored.Status)
	}

	agents.online = false
	e.mon.CheckAll()
	e.mon.CheckAll()
	if h := e.health(t, cam.ID); h.Online || !strings.Contains(h.Message, "agent") {
		t.Fatalf("want OFFLINE because the agent is offline, got %+v", h)
	}
}

func TestMonitorCameraHeartbeatAndRealProbe(t *testing.T) {
	e := newMonEnv(t, nil)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	closed, _ := net.Listen("tcp", "127.0.0.1:0")
	closedAddr := closed.Addr().String()
	closed.Close()

	up := domain.Camera{ID: uuid.New(), Name: "up", Direction: domain.DirectionEntry,
		Source: domain.CameraSourceCapture, IPAddress: ln.Addr().String()}
	down := domain.Camera{ID: uuid.New(), Name: "down", Direction: domain.DirectionExit,
		Source: domain.CameraSourceCapture, IPAddress: closedAddr}
	beating := domain.Camera{ID: uuid.New(), Name: "beating", Direction: domain.DirectionExit,
		Source: domain.CameraSourceCapture, IPAddress: closedAddr, LastHeartbeat: time.Now()}
	noIP := domain.Camera{ID: uuid.New(), Name: "noip", Direction: domain.DirectionExit}
	for _, c := range []*domain.Camera{&up, &down, &beating, &noIP} {
		e.db.Create(c)
	}

	e.mon.CheckAll()
	if h := e.health(t, up.ID); !h.Online {
		t.Fatalf("open port: want ONLINE, got %+v", h)
	}
	if h := e.health(t, down.ID); h.Online || h.Status != domain.DeviceOffline {
		t.Fatalf("closed port: want OFFLINE, got %+v", h)
	}
	if h := e.health(t, beating.ID); !h.Online {
		t.Fatalf("recent heartbeat: want ONLINE, got %+v", h)
	}
	if h := e.health(t, noIP.ID); h.Status != domain.DeviceNotConfigured {
		t.Fatalf("no IP: want NOT_CONFIGURED, got %+v", h)
	}
	cams, bars := e.mon.Snapshot()
	if len(cams) != 4 || len(bars) != 0 {
		t.Fatalf("snapshot split wrong: %d cameras, %d barriers", len(cams), len(bars))
	}
}

func TestCameraProbeAddress(t *testing.T) {
	cases := []struct {
		cam  domain.Camera
		want string
	}{
		{domain.Camera{IPAddress: "192.168.1.64", Source: domain.CameraSourceHikvision}, "192.168.1.64:80"},
		{domain.Camera{IPAddress: "192.168.1.64", Source: domain.CameraSourceCapture}, "192.168.1.64:554"},
		{domain.Camera{IPAddress: "192.168.1.64", Source: domain.CameraSourceCapture, RTSPPort: 8554}, "192.168.1.64:8554"},
		{domain.Camera{IPAddress: "http://10.0.0.2:8080/", Source: domain.CameraSourceHikvision}, "10.0.0.2:8080"},
		{domain.Camera{IPAddress: " "}, ""},
	}
	for _, c := range cases {
		if got := cameraProbeAddress(&c.cam); got != c.want {
			t.Errorf("%q: got %q, want %q", c.cam.IPAddress, got, c.want)
		}
	}
}
