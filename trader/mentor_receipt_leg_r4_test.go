package trader

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	ntwire "vl/provider/ninjatrader"
)

// ── AUDIT-FIX ROUND 4 — G5 (P3): A FULLY EXITED LEG LEFT OPEN ─────────────────
//
// R3 F7 closes a leg only when its receipts' cumulative quantities cover it. But
// the AddOn sends a receipt only on a FULL Filled, so this leaves a fully exited
// leg open: the 3-lot TP part-fills 1 (PartFilled — no receipt), NT8's OCO cuts
// the stop to 2, the stop fills 2 (receipt sl qty 2), and NT8 cancels the TP's
// remainder. Receipts say 2 of 3; the leg is gone at NT8.
//
// The AddOn (2026-12-08-b) now puts on every receipt the order's own quantity
// (order_qty) and the leg's CUMULATIVE exit fills across ALL its own -slN/-tpN
// orders, partial and cancelled ones included (leg_filled_qty); Go closes the leg
// when that covers it. A receipt without the field (an older AddOn) keeps the
// R3 F7 rule. Driven through the PRODUCTION receipt hook (dispatchPositionLegClosed)
// with the payload DECODED from the wire JSON, as the reader decodes it.

func r4WireReceipt(t *testing.T, b *p1bBridge, sig, side, reason string, leg, qty int, px float64, extra string) {
	t.Helper()
	raw := fmt.Sprintf(`{"signal_id":%q,"symbol":"MNQ","position_side":%q,"exit_price":%v,"quantity":%d,"exit_reason":%q,"leg":%d,"account":"Sim101","exit_time":%q%s}`,
		sig, side, px, qty, reason, leg, time.Now().UTC().Format(time.RFC3339), extra)
	var p ntwire.PositionClosePayload
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		t.Fatal(err)
	}
	dispatchPositionLegClosed(b.at.id, p)
}

func TestR4G5TPPartThenStopFilledClosesTheLeg(t *testing.T) {
	b := p1bFixture(t)
	b.positions("short", 3, p1bPLHEntry)
	b.register(p1bPLHSig, "short", "PLH", 3, p1bPLHEntry, p1bPLHStop, p1bPLHTgt)
	p := b.at.mentorLivePos[p1bPLHSig]
	if p == nil || p.Legs[0].Qty != 3 || p.Legs[0].Wire != 0 {
		t.Fatalf("fixture: a single-bracket short 3 plan, got %+v", p)
	}
	// TP part-fills 1 of 3 (no receipt); OCO cuts the stop to 2; the stop FILLS 2.
	r4WireReceipt(t, b, p1bPLHSig, "short", "sl", 0, 2, p1bPLHStop, `,"order_qty":2,"leg_filled_qty":3`)
	if !b.at.mentorPlanFinished(p) {
		t.Fatal("G5: TP part 1 then stop Filled 2 — the leg's own orders exited 3 of 3 at NT8 (leg_filled_qty 3); the leg must close and the plan finish")
	}
}

func TestR4G5TPFilledOneOfThreeWithStopLiveKeepsTheLegOpen(t *testing.T) {
	b := p1bFixture(t)
	b.positions("short", 3, p1bPLHEntry)
	b.register(p1bPLHSig, "short", "PLH", 3, p1bPLHEntry, p1bPLHStop, p1bPLHTgt)
	p := b.at.mentorLivePos[p1bPLHSig]
	// A 1-lot TP order Filled (1 of the leg's 3); the stop is still live for 2.
	r4WireReceipt(t, b, p1bPLHSig, "short", "tp", 0, 1, p1bPLHTgt, `,"order_qty":1,"leg_filled_qty":1`)
	if b.at.mentorPlanFinished(p) {
		t.Fatal("G5: TP Filled 1 of 3 with the stop still live — 2 contracts are open; the leg must stay open")
	}
	// An older AddOn's receipt (no leg_filled_qty) keeps the R3 F7 cumulative rule.
	r4WireReceipt(t, b, p1bPLHSig, "short", "sl", 0, 1, p1bPLHStop, ``)
	if b.at.mentorPlanFinished(p) {
		t.Fatal("older AddOn: tp 1 + sl 1 = 2 of 3 — still open")
	}
	r4WireReceipt(t, b, p1bPLHSig, "short", "sl", 0, 2, p1bPLHStop, `,"order_qty":2,"leg_filled_qty":3`)
	if !b.at.mentorPlanFinished(p) {
		t.Fatal("the leg's fills cover it (3 of 3): finished")
	}
}

// A leg_filled_qty for ANOTHER leg never closes this one, and the split plan
// finishes only when every leg is covered.
func TestR4G5LegFilledQtyIsPerLeg(t *testing.T) {
	b := p1bFixture(t)
	b.positions("short", 3, p1bBoxEntry)
	b.registerSplit(p1bBoxSig, "short", "BOX", 3, 2, p1bBoxEntry, p1bBoxStop, p1bBoxTgt, p1bBoxTgt)
	p := b.at.mentorLivePos[p1bBoxSig]
	// The runner's stop fills 1 of 1.
	r4WireReceipt(t, b, p1bBoxSig, "short", "sl", 2, 1, p1bBoxStop, `,"order_qty":1,"leg_filled_qty":1`)
	if b.at.mentorPlanFinished(p) {
		t.Fatal("leg 1 (2 contracts) has no exit yet — the plan must not finish")
	}
	// Leg 1: TP part 1 (no receipt), stop cut to 1, stop fills 1.
	r4WireReceipt(t, b, p1bBoxSig, "short", "sl", 1, 1, p1bBoxStop, `,"order_qty":1,"leg_filled_qty":2`)
	if !b.at.mentorPlanFinished(p) {
		t.Fatal("G5: leg 1 exited 2 of 2 across its own orders (leg_filled_qty 2) and the runner 1 of 1 — finished")
	}
}
