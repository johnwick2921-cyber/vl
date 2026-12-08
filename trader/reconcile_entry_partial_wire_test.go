package trader

import (
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	"vl/internal/tradealert"
	"vl/store"
)

// ── P2-D (live audit 2026-12-07) over the AddOn wire ─────────────────────────
//
// Row 1923, 12-06 22:04 → 22:15 CT, end to end through the production code:
// the AddOn's frames go over TCP into the server, the ordered-execution worker
// applies the entry order updates (onArmedOrderUpdate → materializeArmedEntry /
// growMaterializedEntry) and the exit receipts (recordCloseOrdered →
// store.ApplyNT8Exit); reconcilePositions reads the positions frames NT8 sent;
// the trade-alert notifier sits on the store's event sink.
//
//	22:04:22  entry fills 2 @ 26807.50, then cumulative 5 @ 26807.65
//	22:11:12  target leg: 3 @ 26790.50                  (receipt, row stays OPEN)
//	22:11:12  positions: Short 2 @ 26807.75             (NT8's FIFO average)
//	          → reconcile rewrote the entry 26807.65 → 26807.75 (THE BUG)
//	22:15:04  stop leg: 2 @ 26775.125                   (receipt, row CLOSED)
//
// NinjaTrader's executions: in 1@26807.50 1@26807.50 3@26807.75, out
// 3@26790.50 1@26775.00 1@26775.25 → (134038.25 − 133921.75) × $2 = +$233.00.
// Live the row booked +$233.40 and the OUT alert said +$233.40.
func TestP2DScaledTradeOverTheWireBooksNT8sPnL(t *testing.T) {
	const sig = "fc736fc4-9c5d-4806-b254-2e02d2851497"
	w := newLookWire(t, "p2d-wire", time.Now())

	rec := &alertRecorder{}
	n := tradealert.New(tradealert.Config{Store: w.st, Send: rec.send, Enabled: func() bool { return true }, MinSendGap: -1})
	restore := w.st.Position().SetEventSink(n.Enqueue)
	t.Cleanup(func() { restore(); n.Close() })

	arm := &store.ArmedOrderDB{TraderID: w.at.id, PlanID: "mentor:p2d", Scenario: "isb-p2d", Version: 1,
		State: store.StateArmed, Side: "short", EntryPx: 26807.5, StopPx: 26824, TargetPx: 26790.5,
		Contracts: store.IntPtr(5)}
	if err := w.st.ArmedOrders().UpsertArm(arm); err != nil {
		t.Fatal(err)
	}
	if err := w.st.ArmedOrders().BeginPlacement(arm.ID, sig); err != nil {
		t.Fatal(err)
	}

	// Entry: the AddOn's cumulative fill frames.
	w.orderUpdate(sig, "partial", 26807.50, 2)
	w.orderUpdate(sig, "filled", 26807.65, 5)
	w.sync()
	row := p2dWaitOpenRow(t, w, 5)
	if row.Quantity != 5 || math.Abs(row.EntryPrice-26807.65) > 1e-9 {
		t.Fatalf("entry: row must be 5 @ 26807.65 (the broker's cumulative average), got %.0f @ %.4f", row.Quantity, row.EntryPrice)
	}
	w.positions(short(5, 26807.65))
	w.sync()
	w.nt.ReconcilePassForTest(w.at.id, "ex", "ninjatrader", w.st)

	// Target leg 3 @ 26790.50, then NT8's positions frame: Short 2 @ 26807.75.
	w.closeFrame(sig, "short", "tp", 26790.50, 3, 1, time.Now())
	w.sync()
	w.receipts(1, true)
	w.positions(short(2, 26807.75))
	w.sync()
	w.nt.ReconcilePassForTest(w.at.id, "ex", "ninjatrader", w.st)
	if got := p2dOpenRow(t, w).EntryPrice; math.Abs(got-26807.65) > 1e-9 {
		t.Fatalf("after the target leg the reconcile rewrote the entry 26807.65 → %.4f (NT8's FIFO average of the 2 left) — the 12-06 22:11:12 overwrite", got)
	}

	// Stop leg 2 @ 26775.125 (1 @ 26775.00 + 1 @ 26775.25).
	w.closeFrame(sig, "short", "sl", 26775.125, 2, 2, time.Now().Add(time.Second))
	w.sync()
	w.receipts(2, true)
	var closed store.TraderPosition
	if err := w.st.GormDB().First(&closed, row.ID).Error; err != nil {
		t.Fatal(err)
	}
	if closed.Status != "CLOSED" {
		t.Fatalf("the stop leg must close the row, got %s", closed.Status)
	}
	v, ok := closed.CorrectedPnL()
	if !ok || math.Abs(v-233.00) >= 0.005 {
		t.Fatalf("pnl_corrected %v (ok=%v), NinjaTrader's executions say +233.00 (live booked +233.40)", v, ok)
	}

	if !n.Flush(15 * time.Second) {
		t.Fatal("notifier did not drain")
	}
	var out string
	for _, m := range rec.all() {
		if strings.Contains(m, "OUT") {
			out = m
		}
	}
	if !strings.Contains(out, "P&L +$233.00") {
		t.Fatalf("the OUT alert must say NinjaTrader's P&L +$233.00, got:\n%s\n(all: %q)", out, rec.all())
	}
	t.Logf("OUT alert:\n%s", out)
}

// p2dWaitOpenRow waits (bounded) for the ordered worker to have applied the
// entry frames: the read loop answering a heartbeat does not mean the worker
// has drained.
func p2dWaitOpenRow(t *testing.T, w *lookWire, qty float64) *store.TraderPosition {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if rows, err := w.st.Position().GetOpenPositions(w.at.id); err == nil && len(rows) == 1 && rows[0].Quantity == qty {
			return rows[0]
		}
	}
	return p2dOpenRow(t, w)
}

func p2dOpenRow(t *testing.T, w *lookWire) *store.TraderPosition {
	t.Helper()
	rows, err := w.st.Position().GetOpenPositions(w.at.id)
	if err != nil || len(rows) != 1 {
		t.Fatalf("want exactly one open row, got %d (%v)", len(rows), err)
	}
	return rows[0]
}

type alertRecorder struct {
	mu   sync.Mutex
	msgs []string
}

func (r *alertRecorder) send(text string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.msgs = append(r.msgs, text)
	return nil
}

func (r *alertRecorder) all() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.msgs...)
}
