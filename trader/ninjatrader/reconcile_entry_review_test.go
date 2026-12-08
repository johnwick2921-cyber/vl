package ninjatrader

import (
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"vl/store"
)

// ── P2-D review round (2026-12-08) ──────────────────────────────────────────
//
// P2: the "has a contract exited?" guard read entry_quantity != quantity, and
// growMaterializedEntry (SetPositionQuantityAndPrice — the rest of an entry
// filling AFTER a partial exit; live rows 1773/1774, 11-24) resets
// entry_quantity to the residual. Then (a) reconcile anchored the entry to
// NT8's FIFO average of what is left, and (b) on the final exit closedBefore
// was 0, Σ receipts (5) != exited (3), so pnl_corrected fell back to the leg
// sum with the false note "not every exited contract has a receipt".
// Replay: SHORT 3@26807.50, 2 out @26790.50, the remaining 2 fill @26808.50
// (cumulative 5 @26807.90), last 3 out @26775.00. NT8 = +267.00.

func (w *p2dWire) growAfterExit(t *testing.T, row *store.TraderPosition, sig string, residualAfter int, cumQty int, cumAvg float64) {
	t.Helper()
	// growMaterializedEntry: SetPositionQuantityAndPrice(pos, residual+delta, AverageFillPrice)
	if err := w.st.Position().SetPositionQuantityAndPrice(row.ID, float64(residualAfter), cumAvg); err != nil {
		t.Fatal(err)
	}
	var arm store.ArmedOrderDB
	if err := w.st.GormDB().Where("signal_id = ?", sig).First(&arm).Error; err != nil {
		t.Fatal(err)
	}
	if err := w.st.ArmedOrders().SetFillQuantity(arm.ID, cumQty); err != nil {
		t.Fatal(err)
	}
	if err := w.st.ArmedOrders().SetFillPrice(arm.ID, cumAvg); err != nil {
		t.Fatal(err)
	}
}

func TestP2DReviewGrowAfterPartialExitBooksNT8sPnL(t *testing.T) {
	entries := []p2dFill{{3, 26807.5}, {2, 26808.5}}
	nt8 := nt8PnL("SHORT", entries, []p2dFill{{2, 26790.5}, {3, 26775.0}})
	if nt8 != 267.00 {
		t.Fatalf("fixture: NT8 = %.2f, want 267.00", nt8)
	}
	for _, withPass := range []bool{false, true} {
		withPass := withPass
		t.Run(fmt.Sprintf("reconcile_pass=%v", withPass), func(t *testing.T) {
			w := newP2DWire(t, fmt.Sprintf("p2d-grow-%v.db", withPass))
			sig := "sig-grow"
			at := time.Now().Add(-30 * time.Minute).Truncate(time.Second)
			row, _ := w.enter(t, sig, "SHORT", entries[:1], at) // 3 @ 26807.50
			w.exit(sig, "SHORT", 1, p2dLeg{"tp", 2, 26790.5}, at.Add(time.Minute))
			// the rest of the entry fills: cumulative 5 @ 26807.90; the row's residual 1 → 3
			w.growAfterExit(t, row, sig, 3, 5, 26807.9)
			if withPass {
				avg, held := fifoAvg(entries, 2) // NT8's FIFO average of the 3 left
				w.holds("SHORT", held, avg)
				w.reconcile()
				if got := w.row(t, row.ID).EntryPrice; math.Abs(got-26807.9) > 1e-9 {
					t.Fatalf("a contract has exited (receipt applied, realized P&L booked): reconcile must NOT anchor the entry to NT8's FIFO average %.4f, got %.4f", avg, got)
				}
			}
			w.exit(sig, "SHORT", 2, p2dLeg{"sl", 3, 26775.0}, at.Add(2*time.Minute))
			got := w.row(t, row.ID)
			v, ok := got.CorrectedPnL()
			if got.Status != "CLOSED" || !ok || math.Abs(v-nt8) >= 0.005 {
				t.Fatalf("pnl_corrected %.2f ok=%v status=%s, want NinjaTrader's %+.2f (note %q)", v, ok, got.Status, nt8, got.PnlCorrectionNote)
			}
			if strings.Contains(got.PnlCorrectionNote, "not every exited contract has a receipt") {
				t.Fatalf("every exited contract HAS a receipt; the note must not say otherwise: %q", got.PnlCorrectionNote)
			}
		})
	}
}

// R-M1 — NT8 holds MORE than the row (a netted foreign position, or an entry
// fill not yet grown onto the row): never anchored. (The `<` mutant survived.)
func TestP2DReviewNeverAnchorsWhileNT8HoldsMore(t *testing.T) {
	w := newP2DWire(t, "p2d-more.db")
	row, vwap := w.enter(t, "sig-more", "SHORT", []p2dFill{{2, 26800.0}}, time.Now().Add(-10*time.Minute))
	w.holds("SHORT", 5, 26810.0)
	w.reconcile()
	if got := w.row(t, row.ID).EntryPrice; math.Abs(got-vwap) > 1e-9 {
		t.Fatalf("NT8 holds 5, the row 2: the entry must stay %.4f, got %.4f", vwap, got)
	}
}

// R-M3 — two trades back to back in ONE DB: the second trade's receipt total
// never counts the first trade's receipts.
func TestP2DReviewReceiptsAreScopedToTheirOwnRow(t *testing.T) {
	w := newP2DWire(t, "p2d-two.db")
	at := time.Now().Add(-50 * time.Minute).Truncate(time.Second)
	tr := p2dLive()[0] // row 1923
	first := w.replay(t, tr)
	if v, _ := first.CorrectedPnL(); math.Abs(v-nt8PnL(tr.side, tr.entries, tr.nt8Exit)) >= 0.005 {
		t.Fatalf("first trade %.2f", v)
	}
	sig := "sig-second"
	row, _ := w.enter(t, sig, "SHORT", []p2dFill{{2, 26700.0}}, at.Add(40*time.Minute))
	w.holds("SHORT", 2, 26700.0)
	w.exit(sig, "SHORT", 1, p2dLeg{"tp", 1, 26690.0}, at.Add(41*time.Minute))
	w.holds("SHORT", 1, 26700.0)
	w.exit(sig, "SHORT", 2, p2dLeg{"sl", 1, 26695.0}, at.Add(42*time.Minute))
	got := w.row(t, row.ID)
	want := nt8PnL("SHORT", []p2dFill{{2, 26700.0}}, []p2dFill{{1, 26690.0}, {1, 26695.0}}) // +30.00
	if v, ok := got.CorrectedPnL(); !ok || math.Abs(v-want) >= 0.005 || !strings.Contains(got.PnlCorrectionNote, "entry fill") {
		t.Fatalf("second trade pnl_corrected %.2f ok=%v note %q, want %+.2f from ITS OWN receipts", v, ok, got.PnlCorrectionNote, want)
	}
}

// R-M4 — a 2-lot entered at two prices, ONE contract exits, then a reconcile
// pass on NT8's FIFO average of the one left: the entry is kept and the final
// P&L equals NT8's. (The exited guard used to be exercised only by ≥ 2-contract
// first legs.)
func TestP2DReviewTwoLotOneOutKeepsTheEntry(t *testing.T) {
	w := newP2DWire(t, "p2d-2lot.db")
	entries := []p2dFill{{1, 26500.0}, {1, 26501.0}}
	sig := "sig-2lot"
	at := time.Now().Add(-20 * time.Minute).Truncate(time.Second)
	row, vwap := w.enter(t, sig, "LONG", entries, at)
	w.exit(sig, "LONG", 1, p2dLeg{"tp", 1, 26510.0}, at.Add(time.Minute))
	avg, held := fifoAvg(entries, 1) // 26501.00
	w.holds("LONG", held, avg)
	w.reconcile()
	if got := w.row(t, row.ID).EntryPrice; math.Abs(got-vwap) > 1e-9 {
		t.Fatalf("one of two contracts exited: the entry must stay %.4f, got %.4f", vwap, got)
	}
	w.exit(sig, "LONG", 2, p2dLeg{"sl", 1, 26505.0}, at.Add(2*time.Minute))
	want := nt8PnL("LONG", entries, []p2dFill{{1, 26510.0}, {1, 26505.0}})
	fin := w.row(t, row.ID)
	if v, ok := fin.CorrectedPnL(); !ok || math.Abs(v-want) >= 0.005 {
		t.Fatalf("pnl_corrected %.2f ok=%v, want NT8 %+.2f", v, ok, want)
	}
}
