package ninjatrader

import (
	"context"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"vl/internal/tradealert"
	ntwire "vl/provider/ninjatrader"
	"vl/store"
)

// ── P2-D (live audit 2026-12-07): reconcile overwrote the entry price after a
// partial exit ──────────────────────────────────────────────────────────────
//
// reconcilePositions' "entry truth" anchor replaced the row's entry with
// NT8's Position.AveragePrice on every pass. After a partial exit NT8's average
// is the FIFO average of the contracts STILL HELD, not the average of the whole
// entry, so the second leg's P&L was computed from a different entry than the
// first leg's — 17 live rows (1922 … 2039) booked a P&L NT8 never paid (row
// 1923: DB +$233.40, NT8 +$233.00), and the OUT alert said the wrong figure.
//
// The replays below are the LIVE trades: entry executions, exit receipts and
// NT8 executions are copied from NinjaTrader.sqlite and nt8_exit_receipts
// (12-06 / 12-07). Every step runs the production call: the entry path's store
// writes (CreateOpenPosition / SetPositionQuantityAndPrice, the calls
// materializeArmedEntry / growMaterializedEntry make), the armed ledger's fill
// stamps, reconcilePositions on the positions snapshot NT8 sent, and
// recordCloseOrdered (→ store.ApplyNT8Exit) for every exit receipt.

type p2dFill struct {
	qty int
	px  float64
}

type p2dLeg struct {
	reason string
	qty    int
	px     float64 // the receipt's price (the AddOn's average for the leg)
}

type p2dTrade struct {
	row     int64 // the live row id this replays
	side    string
	entries []p2dFill // NT8 entry executions, in time order
	legs    []p2dLeg  // the exit receipts the AddOn sent, in order
	nt8Exit []p2dFill // NT8 exit executions (the broker's own math)
}

func p2dLive() []p2dTrade {
	return []p2dTrade{
		{1923, "SHORT", []p2dFill{{1, 26807.5}, {1, 26807.5}, {3, 26807.75}},
			[]p2dLeg{{"tp", 3, 26790.5}, {"sl", 2, 26775.125}},
			[]p2dFill{{1, 26790.5}, {1, 26790.5}, {1, 26790.5}, {1, 26775.0}, {1, 26775.25}}},
		{1928, "SHORT", []p2dFill{{1, 26757.0}, {1, 26757.0}, {3, 26757.5}},
			[]p2dLeg{{"tp", 4, 26742.0}, {"sl", 1, 26742.5}},
			[]p2dFill{{4, 26742.0}, {1, 26742.5}}},
		{1992, "SHORT", []p2dFill{{1, 26642.75}, {1, 26643.0}, {1, 26642.75}},
			[]p2dLeg{{"tp", 2, 26639.0}, {"sl", 1, 26641.0}},
			[]p2dFill{{2, 26639.0}, {1, 26641.0}}},
		{1994, "SHORT", []p2dFill{{1, 26669.25}, {2, 26669.5}},
			[]p2dLeg{{"tp", 2, 26645.5}, {"sl", 1, 26659.25}},
			[]p2dFill{{1, 26645.5}, {1, 26645.5}, {1, 26659.25}}},
		{2004, "SHORT", []p2dFill{{3, 26603.0}, {2, 26603.5}},
			[]p2dLeg{{"tp", 3, 26587.25}, {"sl", 2, 26595.25}},
			[]p2dFill{{3, 26587.25}, {2, 26595.25}}},
		{2012, "LONG", []p2dFill{{1, 26418.5}, {4, 26418.25}},
			[]p2dLeg{{"tp", 3, 26434.0}, {"sl", 2, 26428.0}},
			[]p2dFill{{2, 26434.0}, {1, 26434.0}, {2, 26428.0}}},
		{2024, "SHORT", []p2dFill{{1, 26491.0}, {1, 26491.0}, {1, 26491.0}, {1, 26491.0}, {1, 26492.0}},
			[]p2dLeg{{"tp", 3, (26486.5 + 26486.75 + 26486.75) / 3}, {"tp", 2, 26467.0}},
			[]p2dFill{{1, 26486.5}, {1, 26486.75}, {1, 26486.75}, {1, 26467.0}, {1, 26467.0}}},
		{2030, "SHORT", []p2dFill{{1, 26461.25}, {1, 26461.25}, {1, 26461.5}, {1, 26461.25}, {1, 26461.25}},
			[]p2dLeg{{"tp", 3, 26460.5}, {"sl", 2, 26460.25}},
			[]p2dFill{{3, 26460.5}, {2, 26460.25}}},
		{2031, "SHORT", []p2dFill{{1, 26461.25}, {1, 26461.25}, {1, 26461.5}, {1, 26461.25}, {1, 26461.25}},
			[]p2dLeg{{"tp", 3, 26460.5}, {"sl", 2, 26460.375}},
			[]p2dFill{{3, 26460.5}, {1, 26460.25}, {1, 26460.5}}},
		{2038, "LONG", []p2dFill{{1, 26646.0}, {1, 26645.75}, {3, 26645.75}},
			[]p2dLeg{{"tp", 3, 26647.0}, {"sl", 2, 26651.25}},
			[]p2dFill{{3, 26647.0}, {2, 26651.25}}},
	}
}

// nt8PnL is NinjaTrader's own figure for a round trip: Σ exits − Σ entries,
// signed by side, × the MNQ point value ($2). It is what NT8's Executions show.
func nt8PnL(side string, entries, exits []p2dFill) float64 {
	var in, out float64
	for _, f := range entries {
		in += float64(f.qty) * f.px
	}
	for _, f := range exits {
		out += float64(f.qty) * f.px
	}
	pnl := (out - in) * 2
	if side == "SHORT" {
		pnl = -pnl
	}
	return math.Round(pnl*100) / 100
}

// fifoAvg is NT8's Position.AveragePrice after `exited` contracts left FIFO:
// the average of the contracts still held.
func fifoAvg(entries []p2dFill, exited int) (float64, int) {
	var held, sum float64
	skip := exited
	for _, f := range entries {
		q := f.qty
		if skip > 0 {
			d := q
			if d > skip {
				d = skip
			}
			q -= d
			skip -= d
		}
		held += float64(q)
		sum += float64(q) * f.px
	}
	if held == 0 {
		return 0, 0
	}
	return sum / held, int(held)
}

type p2dWire struct {
	st *store.Store
	s  *ntwire.TCPServer
	tr *TCPTrader
}

func newP2DWire(t *testing.T, name string) *p2dWire {
	t.Helper()
	st := taStore(t, name)
	s := ntwire.NewTCPServer(nil)
	s.SetAddrForTest("127.0.0.1:0")
	ctx, cancel := context.WithCancel(context.Background())
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Stop(); cancel() })
	ResetPricedCloseCacheForTest()
	return &p2dWire{st: st, s: s, tr: NewTCPTrader(s, "MNQ", "Sim101")}
}

func (w *p2dWire) reconcile() { w.tr.reconcilePositions("t1", "ex", "ninjatrader", w.st) }

func (w *p2dWire) holds(side string, qty int, avg float64) {
	ps := []ntwire.OpenPosition{}
	if qty > 0 {
		ps = append(ps, ntwire.OpenPosition{Symbol: "MNQ", Side: strings.ToLower(side), Quantity: qty, AvgPrice: avg})
	}
	w.s.SeedPositionsForTest("Sim101", ps)
}

func (w *p2dWire) row(t *testing.T, id int64) store.TraderPosition {
	t.Helper()
	var r store.TraderPosition
	if err := w.st.GormDB().First(&r, id).Error; err != nil {
		t.Fatal(err)
	}
	return r
}

// enter replays the entry executions through the entry path's store writes:
// the first fill materializes the row, every later fill grows it to the
// broker's cumulative quantity at the broker's running average, and the armed
// ledger carries the same cumulative fill (fill_quantity / fill_price).
func (w *p2dWire) enter(t *testing.T, sig, side string, entries []p2dFill, at time.Time) (*store.TraderPosition, float64) {
	t.Helper()
	arm := &store.ArmedOrderDB{TraderID: "t1", PlanID: "mentor:" + sig, Scenario: "isb-" + sig, Version: 1,
		State: "armed", Side: strings.ToLower(side), EntryPx: entries[0].px, StopPx: entries[0].px - 20, TargetPx: entries[0].px + 20}
	if err := w.st.ArmedOrders().UpsertArm(arm); err != nil {
		t.Fatal(err)
	}
	if err := w.st.ArmedOrders().BeginPlacement(arm.ID, sig); err != nil {
		t.Fatal(err)
	}
	var row *store.TraderPosition
	cum, notional := 0, 0.0
	for i, f := range entries {
		cum += f.qty
		notional += float64(f.qty) * f.px
		avg := notional / float64(cum)
		if i == 0 {
			row = &store.TraderPosition{TraderID: "t1", ExchangeType: "ninjatrader", ExchangePositionID: "armed_" + sig,
				Symbol: "MNQ", Side: side, Quantity: float64(cum), EntryQuantity: float64(cum), EntryPrice: avg,
				EntryTime: at.UnixMilli(), EntryOrderID: sig, Leverage: 1, Status: "OPEN", Source: "armed_entry",
				Account: "Sim101", CreatedAt: at.UnixMilli(), UpdatedAt: at.UnixMilli()}
			if err := w.st.Position().CreateOpenPosition(row); err != nil {
				t.Fatal(err)
			}
		} else if err := w.st.Position().SetPositionQuantityAndPrice(row.ID, float64(cum), avg); err != nil {
			t.Fatal(err)
		}
		if err := w.st.ArmedOrders().SetFillQuantity(arm.ID, cum); err != nil {
			t.Fatal(err)
		}
		if err := w.st.ArmedOrders().SetFillPrice(arm.ID, avg); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.st.ArmedOrders().SetState(arm.ID, store.StateFilled, "fill"); err != nil {
		t.Fatal(err)
	}
	return row, notional / float64(cum)
}

func (w *p2dWire) exit(sig, side string, leg int, l p2dLeg, at time.Time) {
	w.tr.recordCloseOrdered("t1", "ex", "ninjatrader", w.st, ntwire.PositionClosePayload{
		SignalID: sig, Symbol: "MNQ", PositionSide: strings.ToLower(side), Account: "Sim101",
		Quantity: l.qty, ExitPrice: l.px, ExitReason: l.reason, ExitTime: at.UTC().Format(time.RFC3339), Leg: leg})
}

// replay runs one live trade end to end and returns the closed row.
func (w *p2dWire) replay(t *testing.T, tr p2dTrade) store.TraderPosition {
	t.Helper()
	sig := fmt.Sprintf("sig-%d", tr.row)
	entered := time.Now().Add(-30 * time.Minute).Truncate(time.Second)
	row, vwap := w.enter(t, sig, tr.side, tr.entries, entered)
	total := 0
	for _, f := range tr.entries {
		total += f.qty
	}

	// NT8 holds the whole entry at its average: reconcile has nothing to fix.
	w.holds(tr.side, total, vwap)
	w.reconcile()
	if got := w.row(t, row.ID).EntryPrice; math.Abs(got-vwap) > 1e-9 {
		t.Fatalf("row %d: before any exit the entry must stay the fill average %.4f, got %.4f", tr.row, vwap, got)
	}

	exited := 0
	for i, l := range tr.legs {
		w.exit(sig, tr.side, i+1, l, entered.Add(time.Duration(i+1)*time.Minute))
		exited += l.qty
		if i == len(tr.legs)-1 {
			break
		}
		// The positions snapshot NT8 sends after the partial: the contracts
		// still held, at THEIR FIFO average — the live 12-06 22:11:12 frame.
		avg, held := fifoAvg(tr.entries, exited)
		w.holds(tr.side, held, avg)
		w.reconcile()
		w.reconcile() // a second 20 s pass on the same snapshot changes nothing either
		after := w.row(t, row.ID)
		if math.Abs(after.EntryPrice-vwap) > 1e-9 {
			t.Fatalf("row %d: reconcile REWROTE the entry after a partial exit: %.4f (the fill average) → %.4f (NT8's FIFO average of the %d contracts still held). Every later leg is then booked against a price the first leg never used.",
				tr.row, vwap, after.EntryPrice, held)
		}
	}
	closed := w.row(t, row.ID)
	if closed.Status != "CLOSED" {
		t.Fatalf("row %d: the final receipt must close the row, got status %s qty %.0f", tr.row, closed.Status, closed.Quantity)
	}
	return closed
}

// TestP2DLiveScaledTradesBookNT8sPnL replays the ten distinct live trades
// behind the 17 affected rows (1922/1923, 1928/1929, 1992, 1993, 1994,
// 2004/2005, 2012/2013, 2024/2025, 2030, 2031, 2038/2039) and requires the
// booked P&L to be NinjaTrader's own figure, to the cent.
func TestP2DLiveScaledTradesBookNT8sPnL(t *testing.T) {
	for _, tr := range p2dLive() {
		tr := tr
		t.Run(fmt.Sprintf("row%d", tr.row), func(t *testing.T) {
			w := newP2DWire(t, fmt.Sprintf("p2d-%d.db", tr.row))
			closed := w.replay(t, tr)
			want := nt8PnL(tr.side, tr.entries, tr.nt8Exit)
			got, ok := closed.CorrectedPnL()
			if !ok {
				t.Fatalf("row %d: pnl_corrected is NULL after a fully receipted close", tr.row)
			}
			if math.Abs(got-want) >= 0.005 {
				t.Fatalf("row %d: pnl_corrected %+.2f, NT8 executions say %+.2f (Δ %+.2f) — note %q",
					tr.row, got, want, got-want, closed.PnlCorrectionNote)
			}
			if math.Abs(closed.RealizedPnL-want) >= 0.005 {
				t.Fatalf("row %d: realized_pnl %+.2f, NT8 executions say %+.2f", tr.row, closed.RealizedPnL, want)
			}
		})
	}
}

// TestP2DScaledTradeAlertSaysNT8sPnL — the 5 / 3 / 2 trade of row 1923 with the
// trade-alert notifier on the store's event sink (the production wiring): the
// OUT message carries NinjaTrader's +$233.00, never the +$233.40 the live
// alert (log line 16213) sent.
func TestP2DScaledTradeAlertSaysNT8sPnL(t *testing.T) {
	w := newP2DWire(t, "p2d-alert.db")
	rec := &taRecorder{}
	n := tradealert.New(tradealert.Config{Store: w.st, Send: rec.send, Enabled: func() bool { return true }, MinSendGap: -1})
	restore := w.st.Position().SetEventSink(n.Enqueue)
	t.Cleanup(func() { restore(); n.Close() })

	w.replay(t, p2dLive()[0])
	if !n.Flush(15 * time.Second) {
		t.Fatal("notifier did not drain")
	}
	var out string
	for _, m := range rec.got() {
		if strings.Contains(m, "OUT") {
			out = m
		}
	}
	if out == "" {
		t.Fatalf("no OUT alert was sent: %q", rec.got())
	}
	if !strings.Contains(out, "P&L +$233.00") {
		t.Fatalf("the OUT alert must carry NT8's P&L +$233.00:\n%s", out)
	}
	t.Logf("OUT alert:\n%s", out)
}

// TestP2DReconcileNeverAnchorsWhileNT8HoldsADifferentCount — the snapshot can
// beat the receipt: NT8 already shows the 2 contracts left after the partial
// while the row still holds 5 (the receipt is a beat behind). NT8's average is
// then about 2 contracts, not the row's 5 — the anchor must wait.
func TestP2DReconcileNeverAnchorsWhileNT8HoldsADifferentCount(t *testing.T) {
	w := newP2DWire(t, "p2d-race.db")
	tr := p2dLive()[0]
	row, vwap := w.enter(t, "sig-race", tr.side, tr.entries, time.Now().Add(-10*time.Minute))
	avg, held := fifoAvg(tr.entries, 3)
	w.holds(tr.side, held, avg)
	w.reconcile()
	if got := w.row(t, row.ID).EntryPrice; math.Abs(got-vwap) > 1e-9 {
		t.Fatalf("NT8 holds %d but the row %d: reconcile anchored the entry %.4f → %.4f on a snapshot about other contracts", held, 5, vwap, got)
	}
}

// TestP2DReconcileStillAnchorsAStaleEntryBeforeAnyExit — the anchor's own job
// is kept: an AI row written with the decision-time reference price, NT8
// holding exactly the row's contracts at its real fill average, no exit yet →
// the entry becomes NT8's average (single contract, and a 3-lot).
func TestP2DReconcileStillAnchorsAStaleEntryBeforeAnyExit(t *testing.T) {
	for _, qty := range []int{1, 3} {
		qty := qty
		t.Run(fmt.Sprintf("qty%d", qty), func(t *testing.T) {
			w := newP2DWire(t, fmt.Sprintf("p2d-anchor-%d.db", qty))
			at := time.Now().Add(-10 * time.Minute).UnixMilli()
			row := &store.TraderPosition{TraderID: "t1", ExchangeType: "ninjatrader", Symbol: "MNQ", Side: "LONG",
				Quantity: float64(qty), EntryQuantity: float64(qty), EntryPrice: 25000, EntryTime: at, EntryOrderID: "sig-ai",
				Leverage: 1, Status: "OPEN", Source: "system", Account: "Sim101", CreatedAt: at, UpdatedAt: at}
			if err := w.st.Position().CreateOpenPosition(row); err != nil {
				t.Fatal(err)
			}
			w.holds("LONG", qty, 25003.25)
			w.reconcile()
			if got := w.row(t, row.ID).EntryPrice; got != 25003.25 {
				t.Fatalf("a stale decision-time entry with no exit must anchor to NT8's average 25003.25, got %.2f", got)
			}
		})
	}
}

// TestP2DNT8MathFixtureIsTheLiveFigures pins the fixture itself against the
// figures read from NinjaTrader.sqlite for the 17 rows, so a typo in the
// replay table cannot make the replay agree with a wrong number.
func TestP2DNT8MathFixtureIsTheLiveFigures(t *testing.T) {
	want := map[int64]float64{1923: 233.00, 1928: 152.00, 1992: 19.00, 1994: 116.00, 2004: 127.50,
		2012: 133.00, 2024: 124.00, 2030: 9.00, 2031: 8.50, 2038: 29.00}
	for _, tr := range p2dLive() {
		if got := nt8PnL(tr.side, tr.entries, tr.nt8Exit); math.Abs(got-want[tr.row]) >= 0.005 {
			t.Fatalf("row %d: fixture NT8 P&L %+.2f, NinjaTrader.sqlite says %+.2f", tr.row, got, want[tr.row])
		}
		var q, legs int
		for _, f := range tr.entries {
			q += f.qty
		}
		for _, l := range tr.legs {
			legs += l.qty
		}
		if q != legs {
			t.Fatalf("row %d: %d contracts in, %d out", tr.row, q, legs)
		}
	}
}
