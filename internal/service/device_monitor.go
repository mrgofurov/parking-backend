package service

import (
	"context"
	"fmt"
	"log"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/smart-parking/parking-backend/internal/domain"
	"github.com/smart-parking/parking-backend/internal/pkg/agentproto"
	"github.com/smart-parking/parking-backend/internal/pkg/barrierctl"
	"github.com/smart-parking/parking-backend/internal/repository"
)

// DeviceMonitor checks every camera and barrier on a timer and keeps the
// result in memory, the way AgentHub knows which agents are online. A
// device on a parking LAN is checked through the device-agent of its lane
// (the agent's existing "ping" command), so a backend on a cloud server can
// tell too.
//
//   - Barrier: the same check as the "Tekshirish" button (ISAPI login for
//     Hikvision, HTTP/TCP for a relay).
//   - Camera: its port answers (80 for Hikvision ANPR, the RTSP port for
//     capture-service cameras), or it sent an event / heartbeat recently.
type DeviceMonitor struct {
	cameras  repository.CameraRepository
	barriers repository.BarrierRepository
	agents   AgentExecutor

	Interval time.Duration
	// FailThreshold: consecutive failed checks before an ONLINE device is
	// reported OFFLINE, so one lost packet does not flap the status.
	FailThreshold int
	// HeartbeatFresh: a camera that sent an event / heartbeat this recently
	// is online even if its port check fails.
	HeartbeatFresh time.Duration
	CheckTimeout   time.Duration
	Concurrency    int

	// probe runs a check from the backend itself (replaced in tests).
	probe func(barrierctl.Spec) barrierctl.PingResult

	mu      sync.RWMutex
	health  map[uuid.UUID]domain.DeviceHealth
	fails   map[uuid.UUID]int
	cameraI map[uuid.UUID]bool // ids that are cameras (the rest are barriers)
}

func NewDeviceMonitor(cameras repository.CameraRepository, barriers repository.BarrierRepository, agents AgentExecutor, interval time.Duration) *DeviceMonitor {
	if interval <= 0 {
		interval = 30 * time.Second
	}
	return &DeviceMonitor{
		cameras:        cameras,
		barriers:       barriers,
		agents:         agents,
		Interval:       interval,
		FailThreshold:  2,
		HeartbeatFresh: 3 * time.Minute,
		CheckTimeout:   12 * time.Second,
		Concurrency:    8,
		probe:          barrierctl.Ping,
		health:         map[uuid.UUID]domain.DeviceHealth{},
		fails:          map[uuid.UUID]int{},
		cameraI:        map[uuid.UUID]bool{},
	}
}

// Run checks all devices now and then every Interval until ctx ends.
func (m *DeviceMonitor) Run(ctx context.Context) {
	m.CheckAll()
	t := time.NewTicker(m.Interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			m.CheckAll()
		}
	}
}

// CheckAll checks every camera and barrier once and waits for the results.
func (m *DeviceMonitor) CheckAll() {
	barriers, err := m.barriers.List()
	if err != nil {
		log.Printf("[Monitor] shlagbaumlar ro'yxati olinmadi: %v\n", err)
		return
	}
	cameras, err := m.cameras.List()
	if err != nil {
		log.Printf("[Monitor] kameralar ro'yxati olinmadi: %v\n", err)
		return
	}

	sem := make(chan struct{}, max(m.Concurrency, 1))
	var wg sync.WaitGroup
	run := func(f func()) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			f()
		}()
	}
	seen := map[uuid.UUID]bool{}
	for i := range barriers {
		b := &barriers[i]
		seen[b.ID] = true
		run(func() { m.record(b.ID, "Shlagbaum", b.Name, m.checkBarrier(b), nil) })
	}
	for i := range cameras {
		cam := &cameras[i]
		seen[cam.ID] = true
		run(func() { m.record(cam.ID, "Kamera", cam.Name, m.checkCamera(cam, barriers), cam) })
	}
	wg.Wait()

	// forget deleted devices
	m.mu.Lock()
	for id := range m.health {
		if !seen[id] {
			delete(m.health, id)
			delete(m.fails, id)
			delete(m.cameraI, id)
		}
	}
	m.mu.Unlock()
}

// CheckCamera checks one camera now (the camera "ping" button).
func (m *DeviceMonitor) CheckCamera(id uuid.UUID) (domain.DeviceHealth, error) {
	cam, err := m.cameras.GetByID(id)
	if err != nil {
		return domain.DeviceHealth{}, err
	}
	barriers, _ := m.barriers.List()
	h := m.checkCamera(cam, barriers)
	m.forceRecord(cam.ID, "Kamera", cam.Name, h, cam)
	return h, nil
}

// Get returns a device's last check.
func (m *DeviceMonitor) Get(id uuid.UUID) (domain.DeviceHealth, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	h, ok := m.health[id]
	return h, ok
}

// Snapshot returns every camera's and barrier's last check, keyed by id.
func (m *DeviceMonitor) Snapshot() (cameras, barriers map[uuid.UUID]domain.DeviceHealth) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	cameras = map[uuid.UUID]domain.DeviceHealth{}
	barriers = map[uuid.UUID]domain.DeviceHealth{}
	for id, h := range m.health {
		if m.cameraI[id] {
			cameras[id] = h
		} else {
			barriers[id] = h
		}
	}
	return cameras, barriers
}

// FillCameras / FillBarriers attach the last check to API responses.
func (m *DeviceMonitor) FillCameras(cams []domain.Camera) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for i := range cams {
		if h, ok := m.health[cams[i].ID]; ok {
			cams[i].Health = &h
		}
	}
}

func (m *DeviceMonitor) FillBarriers(bs []domain.Barrier) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for i := range bs {
		if h, ok := m.health[bs[i].ID]; ok {
			bs[i].Health = &h
		}
	}
}

// record stores a check result, keeping an ONLINE device online until it
// has failed FailThreshold checks in a row.
func (m *DeviceMonitor) record(id uuid.UUID, kind, name string, h domain.DeviceHealth, cam *domain.Camera) {
	m.mu.Lock()
	prev, had := m.health[id]
	if h.Status == domain.DeviceOffline {
		m.fails[id]++
		if had && prev.Online && m.fails[id] < m.FailThreshold {
			prev.CheckedAt = h.CheckedAt
			m.health[id] = prev
			m.mu.Unlock()
			return
		}
	} else {
		m.fails[id] = 0
	}
	m.mu.Unlock()
	m.forceRecord(id, kind, name, h, cam)
}

func (m *DeviceMonitor) forceRecord(id uuid.UUID, kind, name string, h domain.DeviceHealth, cam *domain.Camera) {
	m.mu.Lock()
	prev, had := m.health[id]
	changed := !had || prev.Status != h.Status
	if changed {
		h.Since = h.CheckedAt
	} else {
		h.Since = prev.Since
	}
	if h.Online {
		m.fails[id] = 0
	}
	m.health[id] = h
	if cam != nil {
		m.cameraI[id] = true
	}
	m.mu.Unlock()

	if !changed {
		return
	}
	if had || !h.Online {
		log.Printf("[Monitor] %s %q: %s — %s\n", kind, name, h.Status, h.Message)
	}
	if cam != nil && (h.Status == domain.DeviceOnline || h.Status == domain.DeviceOffline) {
		status := domain.CameraStatusOffline
		if h.Online {
			status = domain.CameraStatusOnline
		}
		if cam.Status != status {
			_ = m.cameras.SetStatus(cam.ID, status)
		}
	}
}

func (m *DeviceMonitor) checkBarrier(b *domain.Barrier) domain.DeviceHealth {
	now := time.Now()
	if b.ControlType == domain.BarrierControlNone {
		return domain.DeviceHealth{Status: domain.DeviceSoftware, Online: true, CheckedAt: now,
			Message: "Dasturiy rejim: qurilma ulanmagan"}
	}
	var agentID *uuid.UUID
	if b.AgentID != nil && *b.AgentID != uuid.Nil {
		agentID = b.AgentID
	}
	return m.ping(specFromBarrier(b), agentID, now)
}

func (m *DeviceMonitor) checkCamera(cam *domain.Camera, barriers []domain.Barrier) domain.DeviceHealth {
	now := time.Now()
	fresh := !cam.LastHeartbeat.IsZero() && now.Sub(cam.LastHeartbeat) < m.HeartbeatFresh

	target := cameraProbeAddress(cam)
	if target == "" {
		if fresh {
			return domain.DeviceHealth{Status: domain.DeviceOnline, Online: true, CheckedAt: now,
				Message: "Kameradan signal kelyapti (IP kiritilmagan)"}
		}
		return domain.DeviceHealth{Status: domain.DeviceNotConfigured, CheckedAt: now,
			Message: "IP manzil kiritilmagan va kameradan signal yo'q"}
	}

	// HTTP probe, then a plain TCP connect: any answer on the port is enough.
	spec := barrierctl.Spec{Name: cam.Name, Type: barrierctl.TypeHTTPRelay, RelayURL: "http://" + target + "/"}
	h := m.ping(spec, cameraAgent(cam, barriers), now)
	switch {
	case h.Online:
		h.Message = fmt.Sprintf("Kamera javob berdi (%s, %d ms)", target, h.PingMS)
	case fresh:
		h.Status, h.Online = domain.DeviceOnline, true
		h.Message = fmt.Sprintf("Kameradan signal kelyapti, lekin %s tekshiruvi o'tmadi", target)
	case h.Status == domain.DeviceOffline && !strings.Contains(h.Message, "agent"):
		h.Message = fmt.Sprintf("Kameraga ulanib bo'lmadi (%s)", target)
	}
	return h
}

// ping runs a check directly or on the given device-agent.
func (m *DeviceMonitor) ping(spec barrierctl.Spec, agentID *uuid.UUID, now time.Time) domain.DeviceHealth {
	var res barrierctl.PingResult
	viaAgent := agentID != nil && m.agents != nil
	if viaAgent {
		if !m.agents.IsOnline(*agentID) {
			return domain.DeviceHealth{Status: domain.DeviceOffline, ViaAgent: true, CheckedAt: now,
				Message: "Parkovkadagi device-agent oflayn, qurilmani tekshirib bo'lmaydi"}
		}
		ctx, cancel := context.WithTimeout(context.Background(), m.CheckTimeout)
		msg, err := m.agents.Execute(ctx, *agentID, agentproto.OpPing, spec)
		cancel()
		if err != nil || msg.Ping == nil {
			text := "agent javob bermadi"
			if err != nil {
				text = err.Error()
			}
			return domain.DeviceHealth{Status: domain.DeviceOffline, ViaAgent: true, CheckedAt: now,
				Message: "Agent orqali tekshirib bo'lmadi: " + text}
		}
		res = *msg.Ping
	} else {
		res = m.probe(spec)
	}

	h := domain.DeviceHealth{Message: res.Message, PingMS: res.PingMS, ViaAgent: viaAgent, CheckedAt: now}
	switch {
	case res.Status == "NO_URL":
		h.Status = domain.DeviceNotConfigured
	case res.Status == "SOFTWARE":
		h.Status, h.Online = domain.DeviceSoftware, true
	case res.Alive:
		h.Status, h.Online = domain.DeviceOnline, true
	default:
		h.Status = domain.DeviceOffline
	}
	return h
}

// cameraProbeAddress is "host:port" to check: the camera's web port for a
// Hikvision ANPR camera, its RTSP port for a capture-service camera. An
// address that already names a port is used as is.
func cameraProbeAddress(cam *domain.Camera) string {
	host := strings.TrimSpace(cam.IPAddress)
	host = strings.TrimPrefix(strings.TrimPrefix(host, "http://"), "https://")
	host = strings.TrimSuffix(host, "/")
	if host == "" {
		return ""
	}
	if _, _, err := net.SplitHostPort(host); err == nil {
		return host
	}
	port := 80
	if cam.Source == domain.CameraSourceCapture {
		port = cam.RTSPPort
		if port <= 0 {
			port = 554
		}
	}
	return net.JoinHostPort(host, strconv.Itoa(port))
}

// cameraAgent picks the device-agent that can reach the camera: the agent of
// its lane's barrier (bound, else same branch and direction), else any agent
// used in its branch. nil = check from the backend itself.
func cameraAgent(cam *domain.Camera, barriers []domain.Barrier) *uuid.UUID {
	has := func(b domain.Barrier) bool { return b.AgentID != nil && *b.AgentID != uuid.Nil }
	if cam.BarrierID != nil {
		for _, b := range barriers {
			if b.ID == *cam.BarrierID && has(b) {
				return b.AgentID
			}
		}
	}
	for _, b := range barriers {
		if b.BranchID == cam.BranchID && b.Direction == cam.Direction && has(b) {
			return b.AgentID
		}
	}
	for _, b := range barriers {
		if b.BranchID == cam.BranchID && has(b) {
			return b.AgentID
		}
	}
	return nil
}
