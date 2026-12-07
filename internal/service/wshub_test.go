package service

import (
	"errors"
	"sync"
	"testing"
	"time"
)

// fakeWS records writes. A "hung" one blocks every write until its write
// deadline, like a peer that stopped reading.
type fakeWS struct {
	mu       sync.Mutex
	hung     bool
	closed   bool
	deadline time.Time
	got      [][]byte
	writing  int // writes in progress
	afterEnd int // writes started after end() was called
	ended    bool
}

func (f *fakeWS) WriteMessage(_ int, data []byte) error {
	f.mu.Lock()
	hung, closed, dl := f.hung, f.closed, f.deadline
	if f.ended {
		f.afterEnd++
	}
	f.writing++
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		f.writing--
		f.mu.Unlock()
	}()
	if closed {
		return errors.New("closed")
	}
	if hung { // until the deadline, or Close (as a real socket does)
		for time.Now().Before(dl) && !f.isClosed() {
			time.Sleep(time.Millisecond)
		}
		return errors.New("i/o timeout")
	}
	f.mu.Lock()
	f.got = append(f.got, append([]byte(nil), data...))
	f.mu.Unlock()
	return nil
}
func (f *fakeWS) WriteControl(int, []byte, time.Time) error { return nil }
func (f *fakeWS) SetWriteDeadline(t time.Time) error {
	f.mu.Lock()
	f.deadline = t
	f.mu.Unlock()
	return nil
}
func (f *fakeWS) SetReadDeadline(time.Time) error   { return nil }
func (f *fakeWS) SetPongHandler(func(string) error) {}
func (f *fakeWS) Close() error {
	f.mu.Lock()
	f.closed = true
	f.mu.Unlock()
	return nil
}
func (f *fakeWS) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.got)
}
func (f *fakeWS) isClosed() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.closed
}

// end marks the handler as returned: from now on the connection object may
// belong to another client, so any write is a bug.
func (f *fakeWS) end() (writing int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ended = true
	return f.writing
}

func testHub() *WebSocketHub {
	h := NewWebSocketHub()
	h.writeWait = 100 * time.Millisecond
	h.pingPeriod = time.Hour
	h.sendBuffer = 16
	return h
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A client that stopped reading must not hold up Broadcast or other clients
// (the 2026-12-07 exit-barrier outage).
func TestHubHungClientDoesNotBlockBroadcast(t *testing.T) {
	h := testHub()
	good := &fakeWS{}
	hung := &fakeWS{hung: true}
	h.register(good)
	h.register(hung)

	start := time.Now()
	for i := range 10 { // a burst that fits the queue
		h.Broadcast(WSEventEntry, i)
	}
	waitFor(t, "good client got the burst", func() bool { return good.count() == 10 })
	for i := range 10 { // the hung client's queue overflows now
		h.Broadcast(WSEventEntry, i)
	}
	if took := time.Since(start); took > 500*time.Millisecond {
		t.Fatalf("Broadcast blocked for %v", took)
	}

	waitFor(t, "hung client dropped", hung.isClosed)
	waitFor(t, "good client got every event", func() bool { return good.count() == 20 })
	if good.isClosed() {
		t.Fatal("healthy client was dropped")
	}

	h.unregister(hung) // the handler's read loop ends after Close
	h.unregister(good)
	if n := len(h.clients); n != 0 {
		t.Fatalf("clients left: %d", n)
	}
}

// Unregister returns only after the writer has stopped, so a connection is
// never written to after its handler returned.
func TestHubUnregisterStopsWriter(t *testing.T) {
	h := testHub()
	c := &fakeWS{}
	h.register(c)
	h.Broadcast(WSEventExit, "a")
	waitFor(t, "first event", func() bool { return c.count() == 1 })

	h.unregister(c)
	h.Broadcast(WSEventExit, "b")
	time.Sleep(20 * time.Millisecond)
	if c.count() != 1 {
		t.Fatalf("written after unregister: %d messages", c.count())
	}
	h.unregister(c) // twice is harmless
}

// A client dropped for a full queue stays registered until its handler
// unregisters it, and unregister waits for its writer: gofiber hands the
// connection object to the next /ws client once the handler returns.
func TestHubDroppedClientWriterStopsBeforeUnregisterReturns(t *testing.T) {
	h := testHub()
	h.writeWait = 300 * time.Millisecond
	h.sendBuffer = 1
	c := &fakeWS{hung: true}
	h.register(c)
	for i := range 5 {
		h.Broadcast(WSEventEntry, i)
	}
	waitFor(t, "client dropped", c.isClosed)

	h.mu.RLock()
	_, still := h.clients[c]
	h.mu.RUnlock()
	if !still {
		t.Fatal("drop removed the client; unregister would not wait for its writer")
	}

	h.unregister(c) // the handler's read loop ended after Close
	if n := c.end(); n != 0 {
		t.Fatalf("%d write(s) still running after unregister returned", n)
	}
	h.Broadcast(WSEventEntry, "late")
	time.Sleep(20 * time.Millisecond)
	c.mu.Lock()
	after := c.afterEnd
	c.mu.Unlock()
	if after != 0 {
		t.Fatalf("%d write(s) after the handler returned", after)
	}
}
