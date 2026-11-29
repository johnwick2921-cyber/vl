package ninjatrader

import (
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"vl/internal/tradealert"
	"vl/kernel"
	ntwire "vl/provider/ninjatrader"
	"vl/store"
)

// Trade alerts (2026-11-28) at the NT8 close call sites.

type taRecorder struct {
	mu   sync.Mutex
	msgs []string
}

func (r *taRecorder) send(text string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.msgs = append(r.msgs, text)
	return nil
}

func (r *taRecorder) got() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.msgs...)
}

func taStore(t *testing.T, name string) *store.Store {
	t.Helper()
	st, err := store.New(filepath.Join(t.TempDir(), name))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Trader().Create(&store.Trader{ID: "t1", UserID: "default", Name: "hoang", AIModelID: "m", ExchangeID: "x", InitialBalance: 1000}); err != nil {
		t.Fatal(err)
	}
	return st
}

func taOpenRow(t *testing.T, st *store.Store, acct, sig string, entryMs int64) *store.TraderPosition {
	t.Helper()
	row := &store.TraderPosition{
		TraderID: "t1", ExchangeType: "ninjatrader", ExchangePositionID: "armed_" + sig,
		Symbol: "MNQ", Side: "LONG", Quantity: 1, EntryQuantity: 1, EntryPrice: 25000,
		EntryTime: entryMs, EntryOrderID: sig, Leverage: 1, Status: "OPEN",
		Source: "armed_entry", Account: acct, CreatedAt: entryMs, UpdatedAt: entryMs,
	}
	if err := st.Position().CreateOpenPosition(row); err != nil {
		t.Fatal(err)
	}
	return row
}

// The LEGACY close path (recordClose -> PositionBuilder -> ClosePositionFully,
// then StampPnlCorrectedOnClose a few statements later) announces the STAMPED
// P&L, not "not verified": a non-ApplyNT8Exit close waits the compose delay
// and re-reads the row at compose time. The message's clock is the EXIT time
// from the frame, not the wall time of the write.
//
// The sink holds the close path 300 ms after the event (as a slow fill record
// or hook would) so a compose that does not wait reads the row BEFORE the
// stamp — deterministically, not by luck of scheduling.
func TestTradeAlertLegacyRecordCloseSaysTheStampedPnLAtTheExitTime(t *testing.T) {
	st := taStore(t, "legacy.db")
	exitAt := time.Date(2026, 11, 25, 14, 7, 0, 0, kernel.CTLocation())
	taOpenRow(t, st, "Sim101", "sig-legacy", exitAt.Add(-10*time.Minute).UnixMilli())

	rec := &taRecorder{}
	n := tradealert.New(tradealert.Config{Store: st, Send: rec.send, Enabled: func() bool { return true },
		ComposeDelay: tradealert.ComposeDelayDefault})
	restore := st.Position().SetEventSink(func(ev store.PositionEvent) {
		n.Enqueue(ev)
		time.Sleep(300 * time.Millisecond)
	})
	t.Cleanup(func() { restore(); n.Close() })

	tr := NewTCPTrader(ntwire.NewTCPServer(nil), "MNQ", "Sim101")
	tr.recordClose("t1", "ex", "ninjatrader", st, store.NewPositionBuilder(st.Position()), ntwire.PositionClosePayload{
		SignalID: "sig-legacy", Symbol: "MNQ", PositionSide: "long", Account: "Sim101",
		Quantity: 1, ExitPrice: 25010, ExitReason: "tp", ExitTime: exitAt.UTC().Format(time.RFC3339),
	})
	if !n.Flush(15 * time.Second) {
		t.Fatal("notifier did not drain")
	}
	got := rec.got()
	if len(got) != 1 {
		t.Fatalf("legacy close sent %d messages, want 1: %q", len(got), got)
	}
	msg := got[0]
	for _, p := range []string{"OUT", "hoang", "@ 25010.00", "target", "P&L +$20.00", kernel.ClockCT(exitAt)} {
		if !strings.Contains(msg, p) {
			t.Fatalf("legacy close message lacks %q:\n%s", p, msg)
		}
	}
	if strings.Contains(msg, "not verified") {
		t.Fatalf("legacy close announced before its pnl_corrected stamp:\n%s", msg)
	}
	t.Logf("legacy-path close message:\n%s", msg)
}

// ── never blocks, on the production wiring ─────────────────────────────────

type wedgedSender struct {
	once    sync.Once
	entered chan struct{}
	release chan struct{}
}

func (w *wedgedSender) send(string) error {
	w.once.Do(func() { close(w.entered) })
	<-w.release
	return nil
}

// writeBudget is the most a position write may take with the trade-alert
// sender wedged and the queue full. A write here is a few SQLite statements
// (single-digit ms); a sink that waited on Telegram would take seconds.
const writeBudget = 100 * time.Millisecond

func timed(t *testing.T, what string, f func()) {
	t.Helper()
	start := time.Now()
	f()
	d := time.Since(start)
	t.Logf("%s returned in %s", what, d)
	if d > writeBudget {
		// Errorf, not Fatalf: every write is timed and reported, not just the first
		t.Errorf("%s took %s with the trade-alert sender wedged and its queue full (budget %s) — the close path waited on Telegram", what, d, writeBudget)
	}
}

// The PRODUCTION wiring (tradealert.Wire: the real queue size, compose delay
// and send timeout) with the Telegram sender wedged and the queue full: the
// legacy close (recordClose) and the ordered close (recordCloseOrdered ->
// store.ApplyNT8Exit) each return within writeBudget, and their events reach
// the full queue (dropping the oldest, counted).
func TestTradeAlertProductionClosePathsNeverWaitOnTelegram(t *testing.T) {
	st := taStore(t, "wedge.db")
	now := time.Now()
	wedgeRow := taOpenRow(t, st, "Sim109", "sig-wedge", now.Add(-time.Hour).UnixMilli()) // before Wire: no event
	w := &wedgedSender{entered: make(chan struct{}), release: make(chan struct{})}
	n := tradealert.Wire(st, w.send)
	if n == nil {
		t.Fatal("Wire returned no notifier")
	}
	t.Cleanup(func() { close(w.release); n.Close(); st.Position().SetEventSink(nil) })

	// an ADD has no compose delay: the worker composes it and wedges in send
	n.Enqueue(store.PositionEvent{Kind: store.PositionAdded, PositionID: wedgeRow.ID, Qty: 1, Price: 25001, QtyAfter: 2, Writer: "test"})
	select {
	case <-w.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the worker never reached the sender")
	}
	// fill the queue from parallel goroutines and wait for it to be full, so
	// the setup stays seconds long even under a mutant whose Enqueue sleeps
	var fill sync.WaitGroup
	for i := 0; i < tradealert.QueueCapDefault+50; i++ {
		fill.Add(1)
		go func(i int) {
			defer fill.Done()
			n.Enqueue(store.PositionEvent{Kind: store.PositionAdded, PositionID: wedgeRow.ID, QtyAfter: float64(i + 3), Writer: "fill-the-queue"})
		}(i)
	}
	fill.Wait()
	before := n.Stats()
	if before.Queued != tradealert.QueueCapDefault {
		t.Fatalf("queue not full: %+v", before)
	}

	var legacy, ordered *store.TraderPosition
	timed(t, "CreateOpenPosition (legacy row)", func() { legacy = taOpenRow(t, st, "Sim101", "sig-l", now.Add(-2*time.Minute).UnixMilli()) })
	timed(t, "CreateOpenPosition (ordered row)", func() { ordered = taOpenRow(t, st, "Sim102", "sig-o", now.Add(-2*time.Minute).UnixMilli()) })

	trL := NewTCPTrader(ntwire.NewTCPServer(nil), "MNQ", "Sim101")
	timed(t, "recordClose (legacy close)", func() {
		trL.recordClose("t1", "ex", "ninjatrader", st, store.NewPositionBuilder(st.Position()), ntwire.PositionClosePayload{
			SignalID: "sig-l", Symbol: "MNQ", PositionSide: "long", Account: "Sim101",
			Quantity: 1, ExitPrice: 25004, ExitReason: "sl", ExitTime: now.UTC().Format(time.RFC3339),
		})
	})
	trO := NewTCPTrader(ntwire.NewTCPServer(nil), "MNQ", "Sim102")
	timed(t, "recordCloseOrdered (ApplyNT8Exit)", func() {
		trO.recordCloseOrdered("t1", "ex", "ninjatrader", st, ntwire.PositionClosePayload{
			SignalID: "sig-o", Symbol: "MNQ", PositionSide: "long", Account: "Sim102",
			Quantity: 1, ExitPrice: 25006, ExitReason: "tp", Seq: 7, ExitTime: now.UTC().Format(time.RFC3339),
		})
	})

	for _, id := range []int64{legacy.ID, ordered.ID} {
		row, err := st.Position().ByID(id)
		if err != nil || row == nil || row.Status != "CLOSED" {
			t.Fatalf("row %d not closed by its production writer: %+v %v", id, row, err)
		}
	}
	after := n.Stats()
	// two opens + two closes reached the full queue: four more drops, queue still full
	if after.DroppedQueueFull-before.DroppedQueueFull != 4 || after.Queued != tradealert.QueueCapDefault {
		t.Fatalf("the production writes did not reach the full queue: before %+v after %+v", before, after)
	}
}
