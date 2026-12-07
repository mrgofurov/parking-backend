package service

import (
	"testing"
	"time"
)

// 2026-12-07: a session closed by hand in the panel kept its QR on the exit
// monitor (refresh included) until the 15 min fallback. Now the QR goes, the
// driver is asked to wait for the barrier, and the car behind keeps waiting
// until the operator lets this one out.
func TestManualCloseWithdrawsTheQRAndKeepsTheLane(t *testing.T) {
	e := newExitEnv(t)
	a := e.parked(t, "01A110WA", 8*time.Hour)
	e.parked(t, "01B222BB", 3*time.Hour)
	if res := e.read(t, "01A110WA"); !res.RequiresPayment {
		t.Fatalf("must pay: %+v", res)
	}
	e.screen(t, DisplayPaymentRequired, "01A110WA")
	if res := e.read(t, "01B222BB"); !res.Queued {
		t.Fatalf("B must wait behind A: %+v", res)
	}

	sessions := NewSessionService(e.repos, e.anpr.tariffSvc, e.barriers, e.anpr.hub, e.display)
	if err := sessions.ManualClose(a.ID, "test"); err != nil {
		t.Fatal(err)
	}
	st := e.display.Get(e.cam)
	if st.PlateNumber != "01A110WA" || st.PaymentRequestID != nil || st.QRPayload != "" || st.Message != waitForBarrierMsg {
		t.Fatalf("monitor after manual close: %s %s qr=%v %q", st.State, st.PlateNumber, st.PaymentRequestID != nil, st.Message)
	}
	e.stays(t, st.State, "01A110WA") // B does not jump the queue

	if err := e.barriers.OpenByOperator(e.barrier.ID, "test"); err != nil {
		t.Fatal(err)
	}
	e.screen(t, DisplayPaymentRequired, "01B222BB")
}

// The operator's "clear screen": the car in front left unnoticed. The screen
// goes home, the barrier stays closed, and the car queued behind gets its turn.
func TestOperatorClearsLaneAndQueueMovesOn(t *testing.T) {
	e := newExitEnv(t)
	e.parked(t, "01A111AA", 2*time.Hour)
	e.parked(t, "01B222BB", 3*time.Hour)
	e.read(t, "01A111AA")
	e.screen(t, DisplayPaymentRequired, "01A111AA")
	if res := e.read(t, "01B222BB"); !res.Queued {
		t.Fatalf("B must wait behind A: %+v", res)
	}

	cleared, err := e.anpr.ClearLaneByOperator(e.cam.Code, "operator1")
	if err != nil || !cleared {
		t.Fatalf("clear: %v %v", cleared, err)
	}
	if st := e.barrierStatus(t); st != "CLOSED" {
		t.Fatalf("barrier %s: clearing the screen must not open it", st)
	}
	e.screen(t, DisplayPaymentRequired, "01B222BB")

	// Nothing waiting on an idle lane: reported, not an error.
	e2 := newExitEnv(t)
	if cleared, err := e2.anpr.ClearLaneByOperator(e2.cam.Code, "operator1"); err != nil || cleared {
		t.Fatalf("idle lane: %v %v", cleared, err)
	}
	if _, err := e2.anpr.ClearLaneByOperator("no-such-camera", "operator1"); err == nil {
		t.Fatal("unknown camera: want an error")
	}
}
