package store

import (
	"math"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// ── P2-D (live audit 2026-12-07) — pnl_corrected is computed from the RECEIPTS:
// the entry fill (the armed ledger's cumulative fill average) and every exit
// receipt of the row, never from a per-leg sum that trusts whatever entry the
// row held when each leg landed. Row 1923: the entry was rewritten between the
// two legs (reconcile, NT8's FIFO average), so the leg sum booked +$233.40 while
// NinjaTrader's executions say +$233.00, and the note claimed "NT8 execution
// receipts". ────────────────────────────────────────────────────────────────

func p2dStore(t *testing.T, name string) *Store {
	t.Helper()
	st, err := New(filepath.Join(t.TempDir(), name))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

// p2dRow1923 opens row 1923 as the entry path left it: SHORT 5 @ 26807.65 (the
// broker's cumulative AverageFillPrice of 1@26807.50, 1@26807.50, 3@26807.75),
// with the armed ledger's fill stamped (fill_quantity 5, fill_price 26807.65)
// when armed is true.
func p2dRow1923(t *testing.T, st *Store, armed bool) *TraderPosition {
	t.Helper()
	at := time.Now().Add(-20 * time.Minute).UnixMilli()
	sig := "fc736fc4-9c5d-4806-b254-2e02d2851497"
	if armed {
		arm := &ArmedOrderDB{TraderID: "t1", PlanID: "mentor:1923", Scenario: "isb-1923", Version: 1,
			State: StateArmed, Side: "short", EntryPx: 26807.5, StopPx: 26824, TargetPx: 26790.5}
		if err := st.ArmedOrders().UpsertArm(arm); err != nil {
			t.Fatal(err)
		}
		if err := st.ArmedOrders().BeginPlacement(arm.ID, sig); err != nil {
			t.Fatal(err)
		}
		if err := st.ArmedOrders().SetFillQuantity(arm.ID, 5); err != nil {
			t.Fatal(err)
		}
		if err := st.ArmedOrders().SetFillPrice(arm.ID, 26807.65); err != nil {
			t.Fatal(err)
		}
	}
	row := &TraderPosition{TraderID: "t1", ExchangeType: "ninjatrader", ExchangePositionID: "armed_1923",
		Symbol: "MNQ", Side: "SHORT", Quantity: 5, EntryQuantity: 5, EntryPrice: 26807.65, EntryTime: at,
		EntryOrderID: sig, Leverage: 1, Status: "OPEN", Source: "armed_entry", Account: "Sim101", CreatedAt: at, UpdatedAt: at}
	if err := st.Position().CreateOpenPosition(row); err != nil {
		t.Fatal(err)
	}
	return row
}

func p2dLeg(row *TraderPosition, id, reason string, qty, px float64, atMs int64) NT8ExitReceipt {
	return NT8ExitReceipt{ID: id, Account: row.Account, Symbol: row.Symbol, Side: row.Side, SignalID: row.EntryOrderID,
		TraderID: row.TraderID, ExchangeType: row.ExchangeType, Reason: reason, Quantity: qty, Price: px,
		PointValue: 2, ExitMs: atMs, ReceivedMs: atMs}
}

func p2dGet(t *testing.T, st *Store, id int64) TraderPosition {
	t.Helper()
	var r TraderPosition
	if err := st.GormDB().First(&r, id).Error; err != nil {
		t.Fatal(err)
	}
	return r
}

// The live row-1923 sequence, entry rewritten between the legs (what reconcile
// did on 12-06 22:11:12): pnl_corrected must still be NinjaTrader's +$233.00,
// from the entry fill receipt and the two exit receipts.
func TestApplyNT8ExitPnlCorrectedFromEntryAndExitReceipts(t *testing.T) {
	st := p2dStore(t, "p2d-receipts.db")
	row := p2dRow1923(t, st, true)
	t0 := row.EntryTime
	if _, err := st.Position().ApplyNT8Exit(p2dLeg(row, "r1", "tp", 3, 26790.5, t0+410_000)); err != nil {
		t.Fatal(err)
	}
	mid := p2dGet(t, st, row.ID)
	if v, ok := mid.CorrectedPnL(); !ok || math.Abs(v-102.90) >= 0.005 {
		t.Fatalf("partial: pnl_corrected must be the realized leg +102.90, got %v ok=%v", v, ok)
	}
	// 22:11:12 — the overwrite a pre-fix reconcile made (or any other writer).
	if err := st.Position().UpdateEntryPrice(row.ID, 26807.75); err != nil {
		t.Fatal(err)
	}
	out, err := st.Position().ApplyNT8Exit(p2dLeg(row, "r2", "sl", 2, 26775.125, t0+642_000))
	if err != nil || !out.Closed {
		t.Fatalf("final leg must close: %+v %v", out, err)
	}
	got := p2dGet(t, st, row.ID)
	v, ok := got.CorrectedPnL()
	if !ok || math.Abs(v-233.00) >= 0.005 {
		t.Fatalf("pnl_corrected %v (ok=%v) — NT8 executions say +233.00; the leg sum with a moved entry is +233.40. note=%q", v, ok, got.PnlCorrectionNote)
	}
	if math.Abs(got.RealizedPnL-233.00) >= 0.005 {
		t.Fatalf("realized_pnl %.2f must equal the receipt total +233.00", got.RealizedPnL)
	}
	if !strings.Contains(got.PnlCorrectionNote, "entry fill") {
		t.Fatalf("the note must say the entry came from the entry fill receipt, got %q", got.PnlCorrectionNote)
	}
}

// No armed ledger row (an AI entry): the entry receipt is the row's own entry
// average, and with the entry unchanged the receipt total equals the leg sum.
func TestApplyNT8ExitPnlCorrectedNoArmedRowUsesTheRowsEntry(t *testing.T) {
	st := p2dStore(t, "p2d-noarm.db")
	row := p2dRow1923(t, st, false)
	t0 := row.EntryTime
	if _, err := st.Position().ApplyNT8Exit(p2dLeg(row, "r1", "tp", 3, 26790.5, t0+410_000)); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Position().ApplyNT8Exit(p2dLeg(row, "r2", "sl", 2, 26775.125, t0+642_000)); err != nil {
		t.Fatal(err)
	}
	got := p2dGet(t, st, row.ID)
	if v, ok := got.CorrectedPnL(); !ok || math.Abs(v-233.00) >= 0.005 {
		t.Fatalf("pnl_corrected %v ok=%v, want +233.00", v, ok)
	}
}

// An armed ledger row that does NOT cover the whole entry (fill_quantity 3 of
// a 5-lot row) is not the entry receipt of this row — the row's entry is used.
func TestApplyNT8ExitPnlCorrectedIgnoresAPartialArmedFill(t *testing.T) {
	st := p2dStore(t, "p2d-partarm.db")
	row := p2dRow1923(t, st, true)
	if err := st.ArmedOrders().DB().Model(&ArmedOrderDB{}).Where("signal_id = ?", row.EntryOrderID).
		Updates(map[string]any{"fill_quantity": 3, "fill_price": 26700.0}).Error; err != nil {
		t.Fatal(err)
	}
	t0 := row.EntryTime
	if _, err := st.Position().ApplyNT8Exit(p2dLeg(row, "r1", "tp", 3, 26790.5, t0+410_000)); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Position().ApplyNT8Exit(p2dLeg(row, "r2", "sl", 2, 26775.125, t0+642_000)); err != nil {
		t.Fatal(err)
	}
	got := p2dGet(t, st, row.ID)
	if v, ok := got.CorrectedPnL(); !ok || math.Abs(v-233.00) >= 0.005 {
		t.Fatalf("pnl_corrected %v ok=%v, want +233.00 from the row's own entry (the 3-lot arm fill is not this row's entry)", v, ok)
	}
}

// A leg that did not come through a receipt (a legacy close path booked it)
// leaves the receipts short of the row's contracts: the receipt total cannot be
// formed, so the booked leg sum stands and the note says so — never a total
// built from only some of the contracts.
func TestApplyNT8ExitPnlCorrectedFallsBackWhenAContractHasNoReceipt(t *testing.T) {
	st := p2dStore(t, "p2d-legacy.db")
	row := p2dRow1923(t, st, true)
	// 3 contracts out through a non-receipt writer: residual 2, realized +102.90.
	if err := st.GormDB().Model(&TraderPosition{}).Where("id = ?", row.ID).
		Updates(map[string]any{"quantity": 2, "realized_pnl": 102.90, "exit_price": 26790.5}).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := st.Position().ApplyNT8Exit(p2dLeg(row, "r2", "sl", 2, 26775.125, row.EntryTime+642_000)); err != nil {
		t.Fatal(err)
	}
	got := p2dGet(t, st, row.ID)
	v, ok := got.CorrectedPnL()
	if !ok || math.Abs(v-233.00) >= 0.005 { // 102.90 + (26807.65−26775.125)×2×2 = 102.90 + 130.10
		t.Fatalf("pnl_corrected %v ok=%v, want the booked leg sum +233.00", v, ok)
	}
	if strings.Contains(got.PnlCorrectionNote, "entry fill") {
		t.Fatalf("a total not formed from receipts must not claim it was, note %q", got.PnlCorrectionNote)
	}
}

// LONG side, the same arithmetic (row 2012: 1@26418.50 + 4@26418.25 in,
// 3@26434 + 2@26428 out = +$133.00 at NT8), entry rewritten between the legs.
func TestApplyNT8ExitPnlCorrectedLongFromReceipts(t *testing.T) {
	st := p2dStore(t, "p2d-long.db")
	at := time.Now().Add(-20 * time.Minute).UnixMilli()
	arm := &ArmedOrderDB{TraderID: "t1", PlanID: "mentor:2012", Scenario: "isb-2012", Version: 1,
		State: StateArmed, Side: "long", EntryPx: 26418.5, StopPx: 26400, TargetPx: 26434}
	if err := st.ArmedOrders().UpsertArm(arm); err != nil {
		t.Fatal(err)
	}
	if err := st.ArmedOrders().BeginPlacement(arm.ID, "sig-2012"); err != nil {
		t.Fatal(err)
	}
	_ = st.ArmedOrders().SetFillQuantity(arm.ID, 5)
	_ = st.ArmedOrders().SetFillPrice(arm.ID, 26418.30)
	row := &TraderPosition{TraderID: "t1", ExchangeType: "ninjatrader", ExchangePositionID: "armed_2012",
		Symbol: "MNQ", Side: "LONG", Quantity: 5, EntryQuantity: 5, EntryPrice: 26418.30, EntryTime: at,
		EntryOrderID: "sig-2012", Leverage: 1, Status: "OPEN", Source: "armed_entry", Account: "Sim101", CreatedAt: at, UpdatedAt: at}
	if err := st.Position().CreateOpenPosition(row); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Position().ApplyNT8Exit(p2dLeg(row, "r1", "tp", 3, 26434, at+60_000)); err != nil {
		t.Fatal(err)
	}
	if err := st.Position().UpdateEntryPrice(row.ID, 26418.25); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Position().ApplyNT8Exit(p2dLeg(row, "r2", "sl", 2, 26428, at+120_000)); err != nil {
		t.Fatal(err)
	}
	got := p2dGet(t, st, row.ID)
	if v, ok := got.CorrectedPnL(); !ok || math.Abs(v-133.00) >= 0.005 {
		t.Fatalf("LONG pnl_corrected %v ok=%v, NT8 says +133.00 (leg sum with the moved entry: +133.20)", v, ok)
	}
}
