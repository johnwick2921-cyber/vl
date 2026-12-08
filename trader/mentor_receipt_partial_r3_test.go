package trader

import (
	"testing"
	"time"
)

// ── AUDIT-FIX ROUND 3 — F7 (P3) ────────────────────────────────────────────────
//
// mentorFinishPlanOnReceipt marked a leg ReceiptClosed on ANY "sl"/"tp" receipt
// naming it — a PARTIAL fill of a 3-lot TP (receipt quantity 1, NT8's cumulative
// filled count) finished the whole plan while 2 contracts were still open at
// NT8 with their bracket: the exit drive then took no further action for them
// (no BE, no trail, no through-the-market exit).
//
// Driven through the PRODUCTION receipt hook (dispatchPositionLegClosed, the
// hook close-sync fires on the broker's position_close) on the real loopback
// bridge. RED before the fix: the plan read Finished after the 1-of-3 receipt.
func TestR3F7PartialTPReceiptDoesNotFinishThePlan(t *testing.T) {
	b := p1bFixture(t)
	b.positions("short", 3, p1bPLHEntry)
	b.register(p1bPLHSig, "short", "PLH", 3, p1bPLHEntry, p1bPLHStop, p1bPLHTgt)
	p := b.at.mentorLivePos[p1bPLHSig]
	if p == nil || p.Legs[0].Qty != 3 || p.Legs[0].Wire != 0 {
		t.Fatalf("fixture: a single-bracket short 3 plan, got %+v", p)
	}
	// NT8 part-fills the 3-lot TP: 1 of 3 (the receipt carries the cumulative filled quantity).
	b.receipt(p1bPLHSig, "short", "tp", 0, 1, p1bPLHTgt, time.Now())
	if b.at.mentorPlanFinished(p) {
		t.Fatal("F7: a PARTIAL TP receipt (1 of 3) finished the plan — 2 contracts are still open at NT8 and the drive would stop managing them")
	}
	// 2 of 3, still partial.
	b.receipt(p1bPLHSig, "short", "tp", 0, 2, p1bPLHTgt, time.Now())
	if b.at.mentorPlanFinished(p) {
		t.Fatal("F7: 2 of 3 is still partial — the plan must not finish")
	}
	// The cumulative quantity covers the leg: finished.
	b.receipt(p1bPLHSig, "short", "tp", 0, 3, p1bPLHTgt, time.Now())
	if !b.at.mentorPlanFinished(p) {
		t.Fatal("the receipt whose cumulative quantity covers the leg (3 of 3) must finish the plan")
	}
}

// The split shape: leg 1 (2 contracts) part-fills 1 of 2 at its TP — leg 1 is
// not receipt-closed, so the runner's final receipt alone cannot finish the plan.
func TestR3F7PartialLegReceiptKeepsTheLegOpen(t *testing.T) {
	b := p1bFixture(t)
	b.positions("short", 3, p1bBoxEntry)
	b.registerSplit(p1bBoxSig, "short", "BOX", 3, 2, p1bBoxEntry, p1bBoxStop, p1bBoxTgt, p1bBoxTgt)
	p := b.at.mentorLivePos[p1bBoxSig]
	b.receipt(p1bBoxSig, "short", "tp", 1, 1, p1bBoxTgt, time.Now())  // leg 1: 1 of 2
	b.receipt(p1bBoxSig, "short", "sl", 2, 1, p1bBoxStop, time.Now()) // the runner: 1 of 1
	if b.at.mentorPlanFinished(p) {
		t.Fatal("F7: leg 1 is half filled (1 of 2) — the plan must not finish on the runner's receipt")
	}
	b.receipt(p1bBoxSig, "short", "tp", 1, 2, p1bBoxTgt, time.Now()) // leg 1: 2 of 2
	if !b.at.mentorPlanFinished(p) {
		t.Fatal("every leg covered by its receipts: the plan must finish")
	}
}
