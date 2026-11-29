package tradealert

import (
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"vl/internal/ownerpush"
	"vl/store"
)

// Round-2 review pins (2026-11-28): the Enqueue lock under a panic, the 1 s
// spacing of trade sends (ops never delayed), and the worker restart.

// statsWithin calls Stats on its own goroutine: a mutex left locked by a
// recovered panic shows up as a timeout here instead of hanging the binary.
func statsWithin(t *testing.T, n *Notifier, d time.Duration) Stats {
	t.Helper()
	ch := make(chan Stats, 1)
	go func() { ch <- n.Stats() }()
	select {
	case s := <-ch:
		return s
	case <-time.After(d):
		t.Fatalf("Stats() did not return within %s — the notifier mutex was left LOCKED", d)
	}
	return Stats{}
}

// A panic inside Enqueue (here: the clock) is recovered AND releases the lock:
// the position write still returns nil, the counters stay readable, and the
// next fill is announced.
func TestTradeAlertEnqueuePanicReleasesTheLock(t *testing.T) {
	st := newStore(t)
	addTrader(t, st, "tr-p", "panic")
	var calls atomic.Int32
	f := &fakeSender{}
	n := newNotifier(t, st, f, func(c *Config) {
		c.Now = func() time.Time {
			if calls.Add(1) == 1 {
				panic("clock exploded")
			}
			return time.Now()
		}
	})
	row := openArmed(t, st, "tr-p", "sig-p", "LONG", 1, 25000, sessionBase) // Enqueue #1: Now panics
	if row.ID == 0 {
		t.Fatal("position write failed under a panicking Enqueue")
	}
	statsWithin(t, n, time.Second)
	n.Enqueue(store.PositionEvent{Kind: store.PositionAdded, PositionID: row.ID, Qty: 1, Price: 25001, QtyAfter: 2, Writer: "test"})
	flush(t, n)
	got := f.got()
	if len(got) != 1 || !strings.Contains(got[0], "ADDED") {
		t.Fatalf("the fill after the panic was not announced: %q", got)
	}
	if s := statsWithin(t, n, time.Second); s.EnqueuePanics != 1 {
		t.Fatalf("enqueue panic not counted: %+v", s)
	}
}

// Trade sends are spaced >= 1 s apart (the ops alerts use the same bot and
// chat), and an ops alert pushed while the trade worker is spacing goes out at
// once — the spacing lives in the trade worker only.
func TestTradeAlertTradeSendsAreSpacedOneSecondAndOpsIsNotDelayed(t *testing.T) {
	var opsMu sync.Mutex
	var opsAt []time.Time
	p := ownerpush.NewE(func(text string) error {
		opsMu.Lock()
		opsAt = append(opsAt, time.Now())
		opsMu.Unlock()
		return nil
	})
	p.SetEnabledForTest(func() bool { return true })
	defer ownerpush.Use(p)()

	st := newStore(t)
	addTrader(t, st, "tr-s", "spaced")
	var mu sync.Mutex
	var sentAt []time.Time
	send := func(string) error {
		mu.Lock()
		sentAt = append(sentAt, time.Now())
		mu.Unlock()
		return nil
	}
	// production default spacing (MinSendGap unset)
	n := New(Config{Store: st, Send: send, Enabled: func() bool { return true }})
	restore := st.Position().SetEventSink(n.Enqueue)
	t.Cleanup(func() { restore(); n.Close() })

	row := openArmed(t, st, "tr-s", "sig-s", "LONG", 1, 25000, sessionBase)
	n.Enqueue(store.PositionEvent{Kind: store.PositionAdded, PositionID: row.ID, Qty: 1, Price: 25001, QtyAfter: 2, Writer: "test"})
	n.Enqueue(store.PositionEvent{Kind: store.PositionAdded, PositionID: row.ID, Qty: 1, Price: 25002, QtyAfter: 3, Writer: "test"})
	time.Sleep(200 * time.Millisecond) // the trade worker is now inside its spacing wait
	pushed := time.Now()
	if !ownerpush.Push("feed-down|spacing", "ops: FEED DOWN") {
		t.Fatalf("ops alert refused: %+v", p.Stats())
	}
	p.Flush()
	opsMu.Lock()
	if len(opsAt) != 1 || opsAt[0].Sub(pushed) > 500*time.Millisecond {
		opsMu.Unlock()
		t.Fatalf("the ops alert waited on the trade spacing: %v after the push (%d sent)", func() time.Duration {
			if len(opsAt) == 0 {
				return -1
			}
			return opsAt[0].Sub(pushed)
		}(), len(opsAt))
	}
	opsMu.Unlock()
	if !n.Flush(10 * time.Second) {
		t.Fatal("notifier did not drain")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(sentAt) != 3 {
		t.Fatalf("sent %d trade messages, want 3", len(sentAt))
	}
	for i := 1; i < len(sentAt); i++ {
		if gap := sentAt[i].Sub(sentAt[i-1]); gap < 990*time.Millisecond {
			t.Fatalf("trade sends %d and %d only %s apart (want >= 1s)", i-1, i, gap)
		}
	}
}

// A panic in the worker's drain pass restarts the worker (counted, logged):
// the queued message is still delivered.
func TestTradeAlertWorkerRestartsAfterADrainPanic(t *testing.T) {
	st := newStore(t)
	addTrader(t, st, "tr-w", "worker")
	var left atomic.Int32
	left.Store(3)
	f := &fakeSender{}
	n := newNotifier(t, st, f, func(c *Config) {
		c.drainHook = func() {
			if left.Add(-1) >= 0 {
				panic("drain exploded")
			}
		}
		c.restartPause = 5 * time.Millisecond
	})
	openArmed(t, st, "tr-w", "sig-w", "LONG", 1, 25000, sessionBase)
	flush(t, n)
	if got := f.got(); len(got) != 1 || !strings.Contains(got[0], "IN") {
		t.Fatalf("message lost to a worker panic: %q", got)
	}
	if s := n.Stats(); s.WorkerRestarts != 3 || s.WorkerStopped {
		t.Fatalf("worker restarts not counted: %+v", s)
	}
}

// The restart is bounded: a worker that panics on every pass stops after
// workerRestartMax restarts (counted, ERROR logged) instead of spinning — and
// the position writes still never block.
func TestTradeAlertWorkerRestartIsBounded(t *testing.T) {
	st := newStore(t)
	addTrader(t, st, "tr-b2", "bounded")
	f := &fakeSender{}
	n := newNotifier(t, st, f, func(c *Config) {
		c.drainHook = func() { panic("always") }
		c.restartPause = time.Millisecond
	})
	openArmed(t, st, "tr-b2", "sig-b2", "LONG", 1, 25000, sessionBase)
	deadline := time.Now().Add(5 * time.Second)
	for !n.Stats().WorkerStopped && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	s := n.Stats()
	if !s.WorkerStopped || s.WorkerRestarts != workerRestartMax {
		t.Fatalf("restart not bounded: %+v (want stopped after %d restarts)", s, workerRestartMax)
	}
	start := time.Now()
	openArmed(t, st, "tr-b2", "sig-b3", "SHORT", 1, 25000, sessionBase)
	if d := time.Since(start); d > time.Second {
		t.Fatalf("a position write took %s after the worker stopped", d)
	}
	if len(f.got()) != 0 {
		t.Fatalf("a panicking worker sent: %q", f.got())
	}
}

// A reconcile-adopted position says what the reconcile actually checked (no
// open row of the bot's), never that "no order matched" — it reads no orders.
func TestTradeAlertReconcileAdoptionSaysWhatWasChecked(t *testing.T) {
	st := newStore(t)
	addTrader(t, st, "tr-r", "recon")
	f := &fakeSender{}
	n := newNotifier(t, st, f)
	row := &store.TraderPosition{TraderID: "tr-r", ExchangeType: "ninjatrader", ExchangePositionID: "reconcile_MNQ_LONG_1",
		Symbol: "MNQ", Side: "LONG", Quantity: 1, EntryQuantity: 1, EntryPrice: 25000, EntryTime: sessionBase.UnixMilli(),
		Leverage: 1, Status: "OPEN", Source: "reconcile", PlanID: store.PlanUnresolvable, Account: "Sim101"}
	if err := st.Position().CreateOpenPosition(row); err != nil {
		t.Fatal(err)
	}
	flush(t, n)
	got := f.got()
	if len(got) != 1 {
		t.Fatalf("want 1 message, got %q", got)
	}
	mustContain(t, got[0], "IN", "adopted from NT8 by the reconcile", "the bot had no open row for it")
	if strings.Contains(got[0], "no order") {
		t.Fatalf("reconcile adoption claims an order check it never made:\n%s", got[0])
	}
}
