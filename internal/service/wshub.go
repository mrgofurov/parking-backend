package service

import (
	"encoding/json"
	"log"
	"sync"
	"time"

	"github.com/gofiber/websocket/v2"
)

type WSEventType string

const (
	WSEventEntry           WSEventType = "VEHICLE_ENTRY"
	WSEventExit            WSEventType = "VEHICLE_EXIT"
	WSEventBarrierChange   WSEventType = "BARRIER_STATUS"
	WSEventPayment         WSEventType = "PAYMENT_SUCCESS"
	WSEventOccupancyUpdate WSEventType = "OCCUPANCY_UPDATE"
	WSEventExitUnknown     WSEventType = "VEHICLE_EXIT_UNKNOWN"
	// A payment was recorded but the exit barrier was kept closed because
	// another unpaid car stands at it.
	WSEventBarrierHeld WSEventType = "EXIT_BARRIER_HELD"
)

type WSMessage struct {
	Type    WSEventType `json:"type"`
	Payload any         `json:"payload"`
}

// wsConn is the part of a WebSocket connection the hub uses (fakeable in tests).
type wsConn interface {
	WriteMessage(messageType int, data []byte) error
	WriteControl(messageType int, data []byte, deadline time.Time) error
	SetWriteDeadline(t time.Time) error
	SetReadDeadline(t time.Time) error
	SetPongHandler(h func(appData string) error)
	Close() error
}

// Defaults for the panel / monitor sockets.
const (
	wsWriteWait  = 5 * time.Second
	wsPingPeriod = 30 * time.Second
	wsPongWait   = 70 * time.Second
	// Room for a burst (a queue of stale ANPR events replayed at once was
	// 150+ in a second); only a client that stopped reading fills it.
	wsSendBuffer = 256
)

type wsClient struct {
	conn wsConn
	send chan []byte
	stop chan struct{} // closed by unregister: the writer must stop
	done chan struct{} // closed when the writer has returned
	once sync.Once
	drop sync.Once
}

// WebSocketHub fans events out to the admin panels and lane monitors.
//
// Broadcast never blocks. On 2026-12-07 one dead browser connection made the
// old hub's single write loop hang for ~14 min (until the kernel gave up on the
// TCP connection); every Broadcast behind it blocked, an exit request stuck in
// one held the exit lane, and no exit barrier opened by ANPR in that time. Now
// every client has its own buffered queue and writer with a write deadline, a
// client that cannot keep up is dropped, and pings find dead connections.
type WebSocketHub struct {
	mu      sync.RWMutex
	clients map[wsConn]*wsClient

	writeWait  time.Duration
	pingPeriod time.Duration
	pongWait   time.Duration
	sendBuffer int
}

func NewWebSocketHub() *WebSocketHub {
	return &WebSocketHub{
		clients:    make(map[wsConn]*wsClient),
		writeWait:  wsWriteWait,
		pingPeriod: wsPingPeriod,
		pongWait:   wsPongWait,
		sendBuffer: wsSendBuffer,
	}
}

// Register starts delivering events to c. Call it from the connection's
// handler before its read loop; the read loop keeps the read deadline fresh
// through the pong handler.
func (h *WebSocketHub) Register(c *websocket.Conn) { h.register(c) }

// Unregister stops delivery to c and waits for its writer to stop, so the
// connection is not written to after the handler returns.
func (h *WebSocketHub) Unregister(c *websocket.Conn) { h.unregister(c) }

func (h *WebSocketHub) register(conn wsConn) {
	cl := &wsClient{
		conn: conn,
		send: make(chan []byte, h.sendBuffer),
		stop: make(chan struct{}),
		done: make(chan struct{}),
	}
	_ = conn.SetReadDeadline(time.Now().Add(h.pongWait))
	conn.SetPongHandler(func(string) error {
		return conn.SetReadDeadline(time.Now().Add(h.pongWait))
	})

	h.mu.Lock()
	h.clients[conn] = cl
	n := len(h.clients)
	h.mu.Unlock()
	log.Println("[WebSocket] Client connected. Total clients:", n)

	go h.writer(cl)
}

func (h *WebSocketHub) unregister(conn wsConn) {
	h.mu.Lock()
	cl, ok := h.clients[conn]
	delete(h.clients, conn)
	n := len(h.clients)
	h.mu.Unlock()
	if !ok {
		return
	}
	cl.once.Do(func() { close(cl.stop) })
	<-cl.done // at most writeWait: every write has a deadline
	log.Println("[WebSocket] Client disconnected. Total clients:", n)
}

// drop disconnects a client that failed a write or fell behind: its writer
// stops and the connection is closed, which ends the handler's read loop. The
// client stays in the map until that handler calls unregister — so unregister
// always finds it and waits for the writer. (gofiber reuses the connection
// object for the next /ws client once the handler returns; a writer still
// running then would write into someone else's socket.)
func (h *WebSocketHub) drop(cl *wsClient, why string) {
	cl.drop.Do(func() {
		log.Printf("[WebSocket] Client uzildi: %s\n", why)
		cl.once.Do(func() { close(cl.stop) })
		_ = cl.conn.Close()
	})
}

func (h *WebSocketHub) writer(cl *wsClient) {
	defer close(cl.done)
	ping := time.NewTicker(h.pingPeriod)
	defer ping.Stop()
	for {
		select {
		case <-cl.stop:
			return
		case data := <-cl.send:
			_ = cl.conn.SetWriteDeadline(time.Now().Add(h.writeWait))
			if err := cl.conn.WriteMessage(websocket.TextMessage, data); err != nil {
				h.drop(cl, "yozib bo'lmadi: "+err.Error())
				return
			}
		case <-ping.C:
			if err := cl.conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(h.writeWait)); err != nil {
				h.drop(cl, "ping yuborilmadi: "+err.Error())
				return
			}
		}
	}
}

// Broadcast queues the event for every client and returns at once.
func (h *WebSocketHub) Broadcast(eventType WSEventType, payload any) {
	data, err := json.Marshal(WSMessage{Type: eventType, Payload: payload})
	if err != nil {
		log.Printf("[WebSocket] %s xabarini JSON qilib bo'lmadi: %v\n", eventType, err)
		return
	}

	var slow []*wsClient
	h.mu.RLock()
	for _, cl := range h.clients {
		select {
		case cl.send <- data:
		default:
			slow = append(slow, cl)
		}
	}
	h.mu.RUnlock()

	for _, cl := range slow {
		h.drop(cl, "navbati to'lib qoldi (javob bermayapti)")
	}
}
