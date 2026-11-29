package trader

import (
	"sync"
	"testing"
	"time"

	"vl/internal/tradealert"
	ntwire "vl/provider/ninjatrader"
	"vl/store"
)

// "Never blocks" on the PRODUCTION wiring (tradealert.Wire: the real queue
// size, compose delay and send timeout) at the production call sites: the NT8
// order_update fill handler (onArmedOrderUpdate) and the NT8 exit receipt
// (store.ApplyNT8Exit), with the Telegram sender wedged and the trade queue
// full. Each write returns within wireWriteBudget and its event reaches the
// full queue (dropping the oldest, counted).

type wedgedTA struct {
	once    sync.Once
	entered chan struct{}
	release chan struct{}
}

func (w *wedgedTA) send(string) error {
	w.once.Do(func() { close(w.entered) })
	<-w.release
	return nil
}

// A fill write is a handful of SQLite statements (single-digit ms); a sink
// that waited on Telegram would take seconds.
const wireWriteBudget = 100 * time.Millisecond

func TestTradeAlertProductionFillAndExitNeverWaitOnTelegram(t *testing.T) {
	at, st := resetTrader(t, store.StrategyConfig{})
	if err := st.Trader().Create(&store.Trader{ID: at.id, UserID: "default", Name: "hoang", AIModelID: "m", ExchangeID: "x", InitialBalance: 1000}); err != nil {
		t.Fatal(err)
	}
	// a real row for the wedge (written before Wire: no event of its own)
	now := time.Now()
	wedge := &store.TraderPosition{TraderID: at.id, ExchangeType: "ninjatrader", ExchangePositionID: "wedge",
		Symbol: "MES", Side: "LONG", Quantity: 1, EntryQuantity: 1, EntryPrice: 6000, EntryTime: now.Add(-time.Hour).UnixMilli(),
		Leverage: 1, Status: "OPEN", Source: "armed_entry", Account: "Sim109"}
	if err := st.Position().CreateOpenPosition(wedge); err != nil {
		t.Fatal(err)
	}
	w := &wedgedTA{entered: make(chan struct{}), release: make(chan struct{})}
	n := tradealert.Wire(st, w.send)
	if n == nil {
		t.Fatal("Wire returned no notifier")
	}
	t.Cleanup(func() { close(w.release); n.Close(); st.Position().SetEventSink(nil) })

	// wedge the worker in send with that row's ADD (no compose delay)
	n.Enqueue(store.PositionEvent{Kind: store.PositionAdded, PositionID: wedge.ID, Qty: 1, Price: 6001, QtyAfter: 2, Writer: "test"})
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
			n.Enqueue(store.PositionEvent{Kind: store.PositionAdded, PositionID: wedge.ID, QtyAfter: float64(i + 3), Writer: "fill-the-queue"})
		}(i)
	}
	fill.Wait()
	before := n.Stats()
	if before.Queued != tradealert.QueueCapDefault {
		t.Fatalf("queue not full: %+v", before)
	}

	timed := func(what string, f func()) {
		t.Helper()
		start := time.Now()
		f()
		d := time.Since(start)
		t.Logf("%s returned in %s", what, d)
		if d > wireWriteBudget {
			// Errorf, not Fatalf: every write is timed and reported, not just the first
			t.Errorf("%s took %s with the trade-alert sender wedged and its queue full (budget %s) — the trading path waited on Telegram", what, d, wireWriteBudget)
		}
	}

	ledger := st.ArmedOrders()
	if err := ledger.UpsertArm(&store.ArmedOrderDB{TraderID: at.id, PlanID: "2026-11-25:NY:" + at.id, Version: 1, Session: "NY",
		Scenario: "isb-1600-1", Side: "long", EntryPx: 25447, StopPx: 25403.75, TargetPx: 25520, State: store.StateWorking,
		SignalID: "sig-wire", Condition: "ISB"}); err != nil {
		t.Fatal(err)
	}
	timed("onArmedOrderUpdate (entry fill, 2 MNQ)", func() {
		at.onArmedOrderUpdate(ntwire.OrderUpdatePayload{SignalID: "sig-wire", State: "filled", FillPrice: 25447, Quantity: 2, Symbol: "MNQ", Account: "Sim101"}, ledger)
	})
	pos, err := st.Position().GetOpenPositionBySymbol(at.id, at.futuresSymbol(), "LONG")
	if err != nil || pos == nil {
		t.Fatalf("the fill handler wrote no open row: %v", err)
	}
	exit := func(id string, qty, px float64, reason string) store.NT8ExitResult {
		var res store.NT8ExitResult
		var err error
		timed("ApplyNT8Exit ("+reason+")", func() {
			res, err = st.Position().ApplyNT8Exit(store.NT8ExitReceipt{ID: id, Account: "Sim101", Symbol: pos.Symbol, Side: "LONG",
				SignalID: "sig-wire", TraderID: at.id, ExchangeType: "ninjatrader", Reason: reason, Quantity: qty, Price: px,
				PointValue: 2, ExitMs: now.UnixMilli(), ReceivedMs: now.UnixMilli()})
		})
		if err != nil || !res.Applied {
			t.Fatalf("exit %s not applied: %+v %v", id, res, err)
		}
		return res
	}
	exit("rcpt-wire-1", 1, 25470, "tp")
	if res := exit("rcpt-wire-2", 1, 25420, "sl"); !res.Closed {
		t.Fatalf("second exit did not close the row: %+v", res)
	}
	after := n.Stats()
	// open + partial + close reached the full queue: three more drops, still full
	if after.DroppedQueueFull-before.DroppedQueueFull != 3 || after.Queued != tradealert.QueueCapDefault {
		t.Fatalf("the production writes did not reach the full queue: before %+v after %+v", before, after)
	}
}
