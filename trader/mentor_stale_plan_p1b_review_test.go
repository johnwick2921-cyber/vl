package trader

import (
	"strings"
	"testing"
	"time"

	ntwire "vl/provider/ninjatrader"
)

// ── P1-B review round (2026-12-08) ──────────────────────────────────────────
//
// P2-1: a one-contract single-bracket trade (Wire 0, the common
// stop_ladder_wide case) whose break-even is through the market exited by
// re-pricing its own -tp; the fill came back as a leg-0 "tp" receipt, which
// enqueued NO RealExit, so Limits kept the trade open and a later candle
// through the ORIGINAL stop booked a phantom stop-out (place Blocked, Losses++).
// P2-2: after an NT8/AddOn restart placedBrackets is empty and the AddOn refuses
// modify_bracket ("no live bracket"); the Go send returned nil and the leg was
// marked Exited — no further BE/trail/exit; the trade rode to its original stop.
//
// Rule now: when the side holds EXACTLY the leg, the side close at market goes
// FIRST (it needs no placedBrackets); a TP re-price (side holds more) is only
// PENDING until the leg's receipt, and a fresh book that shows the TP NOT
// re-priced un-pends the leg (refused: no second re-price). A bot TP exit of a
// leg-0/leg-3 plan enqueues RealExit(false) on its receipt; a side close of the
// plan's last leg enqueues it at send.

func p1bReviewExitCh(b *p1bBridge) {
	b.at.mentorExitCh = make(chan mentorExitReceipt, 8)
}

func p1bReviewDrained(b *p1bBridge) []mentorExitReceipt {
	var out []mentorExitReceipt
	for {
		select {
		case r := <-b.at.mentorExitCh:
			out = append(out, r)
		default:
			return out
		}
	}
}

func (b *p1bBridge) planLeg(sig string, i int) *mentorLeg {
	b.at.mentorExitMu.Lock()
	defer b.at.mentorExitMu.Unlock()
	return &b.at.mentorLivePos[sig].Legs[i]
}

// P2-1 — single bracket, side == leg: the side close goes first (not the TP
// re-price), and the Limits trade is dropped (RealExit false). RED before: one
// modify_bracket, no close, nothing enqueued.
func TestP1BReviewSingleBracketBEClosesTheSideAndDropsTheLimitsTrade(t *testing.T) {
	b := p1bFixture(t)
	p1bReviewExitCh(b)
	b.positions("short", 1, p1bPLHEntry)
	b.register(p1bPLHSig, "short", "PLH", 1, p1bPLHEntry, p1bPLHStop, p1bPLHTgt)
	b.book(p1bStop(p1bPLHSig+"-sl", p1bPLHStop, 1), p1bTP(p1bPLHSig+"-tp", p1bPLHTgt, 1))
	b.setPrice(p1bPLHEntry)
	err := b.at.mentorMoveLegStop(b.nt, "short", b.planLeg(p1bPLHSig, 0), p1bPLHEntry-0.25)
	if err == nil || !strings.Contains(err.Error(), "through the market") {
		t.Fatalf("want the through-the-market exit, got %v", err)
	}
	_, mods, closes := b.frames()
	if len(closes) != 1 || len(mods) != 0 {
		t.Fatalf("the side holds EXACTLY this leg: the side close goes first (no TP re-price); closes=%+v mods=%+v", closes, mods)
	}
	got := p1bReviewDrained(b)
	if len(got) != 1 || got[0].signalID != p1bPLHSig || got[0].wasStop {
		t.Fatalf("the bot's own BE exit of the plan's last leg must drop the Limits trade (RealExit false), got %+v", got)
	}
}

// P2-1 (receipt half) — side holds MORE than the leg: the TP re-price is the
// exit; its leg-0 "tp" receipt enqueues RealExit(false). RED before: nothing.
func TestP1BReviewLegZeroTPExitReceiptDropsTheLimitsTrade(t *testing.T) {
	b := p1bFixture(t)
	p1bReviewExitCh(b)
	b.positions("short", 2, p1bPLHEntry)
	b.register(p1bPLHSig, "short", "PLH", 1, p1bPLHEntry, p1bPLHStop, p1bPLHTgt)
	b.book(p1bStop(p1bPLHSig+"-sl", p1bPLHStop, 1), p1bTP(p1bPLHSig+"-tp", p1bPLHTgt, 1))
	b.setPrice(p1bPLHEntry)
	_ = b.at.mentorMoveLegStop(b.nt, "short", b.planLeg(p1bPLHSig, 0), p1bPLHEntry-0.25)
	if _, mods, closes := b.frames(); len(mods) != 1 || len(closes) != 0 {
		t.Fatalf("side holds more than the leg: the own TP re-price (one modify, no close); mods=%+v closes=%+v", mods, closes)
	}
	if got := p1bReviewDrained(b); len(got) != 0 {
		t.Fatalf("nothing is enqueued at SEND for a TP re-price (it may be refused): %+v", got)
	}
	b.receipt(p1bPLHSig, "short", "tp", 0, 1, 26816.50, time.Now())
	got := p1bReviewDrained(b)
	if len(got) != 1 || got[0].signalID != p1bPLHSig || got[0].wasStop {
		t.Fatalf("the leg-0 tp receipt of the bot's own exit must drop the Limits trade, got %+v", got)
	}
}

// P2-2 — the TP re-price is PENDING (not Exited) until confirmed; a fresh book
// that still shows the -tp at its old price means the AddOn refused it (no
// placedBrackets after a restart): the leg is driven again, and the refused
// re-price is not re-sent. RED before: Exited at send, never driven again.
func TestP1BReviewRefusedTPRepriceLeavesTheLegDriven(t *testing.T) {
	b := p1bFixture(t)
	b.positions("short", 2, p1bPLHEntry)
	b.register(p1bPLHSig, "short", "PLH", 1, p1bPLHEntry, p1bPLHStop, p1bPLHTgt)
	b.book(p1bStop(p1bPLHSig+"-sl", p1bPLHStop, 1), p1bTP(p1bPLHSig+"-tp", p1bPLHTgt, 1))
	b.setPrice(p1bPLHEntry)
	leg := b.planLeg(p1bPLHSig, 0)
	_ = b.at.mentorMoveLegStop(b.nt, "short", leg, p1bPLHEntry-0.25)
	if _, mods, _ := b.frames(); len(mods) != 1 {
		t.Fatalf("want one TP re-price, got %+v", mods)
	}
	b.at.mentorExitMu.Lock()
	exitedAtSend := leg.Exited
	b.at.mentorExitMu.Unlock()
	if exitedAtSend {
		t.Fatal("P2-2: a SENT TP re-price must not mark the leg Exited — the AddOn may refuse it (modify_bracket_error)")
	}
	// The next fresh book (received after the send) still shows the TP at its
	// ORIGINAL price: the AddOn refused it.
	b.s.OrderSnapshots().PutAt(ntwire.OrderSnapshotPayload{Account: "Sim101", Orders: []ntwire.NT8Order{
		p1bStop(p1bPLHSig+"-sl", p1bPLHStop, 1), p1bTP(p1bPLHSig+"-tp", p1bPLHTgt, 1)}}, time.Now().Add(20*time.Second))
	b.candle(p1bMinute(0), p1bPLHEntry+1, p1bPLHEntry+2, p1bPLHEntry-3, p1bPLHEntry-2)
	if n := b.at.mentorCountSnapshot()["through_market_leg_tp_exit_not_applied"]; n != 1 {
		t.Fatalf("the refused TP re-price must be seen on the fresh book once, got %d", n)
	}
	p := b.at.mentorLivePos[p1bPLHSig]
	if ex := b.at.mentorExitedLegs(p); ex[0] {
		t.Fatal("a refused TP re-price leaves the leg DRIVEN (its broker stop is still the protection)")
	}
	if _, mods, closes := b.frames(); len(mods) != 1 || len(closes) != 0 {
		t.Fatalf("a refused re-price is not re-sent, and the side (more than the leg) is never closed: mods=%+v closes=%+v", mods, closes)
	}
}

// P3 (OM3) — a book received INSIDE the registration grace (before the new
// entry's bracket can appear) never counts toward dropping a just-filled plan.
// MUTANT: delete the grace → OrphanReads 2 → dropped → RED.
func TestP1BReviewBookInsideTheGraceNeverOrphansANewPlan(t *testing.T) {
	b := p1bFixture(t)
	b.positions("short", 1, p1bPLHEntry)
	b.register(p1bPLHSig, "short", "PLH", 1, p1bPLHEntry, p1bPLHStop, p1bPLHTgt)
	reg := b.at.mentorLivePos[p1bPLHSig].RegisteredAt
	b.s.OrderSnapshots().PutAt(ntwire.OrderSnapshotPayload{Account: "Sim101", Orders: []ntwire.NT8Order{}}, reg.Add(time.Second))
	b.setPrice(p1bPLHEntry - 5)
	b.candle(p1bMinute(0), p1bPLHEntry, p1bPLHEntry+1, p1bPLHEntry-2, p1bPLHEntry-1)
	b.candle(p1bMinute(1), p1bPLHEntry-1, p1bPLHEntry, p1bPLHEntry-3, p1bPLHEntry-2)
	if !b.live(p1bPLHSig) {
		t.Fatal("a book inside the registration grace must never drop a just-filled plan")
	}
	if n := b.at.mentorLivePos[p1bPLHSig].OrphanReads; n != 0 {
		t.Fatalf("OrphanReads = %d, want 0 (the book predates the bracket)", n)
	}
}

// P3 — the reconciler's mentor stop for a side skips a FINISHED or orphaned
// plan whenever another live plan stands on that side (a short reads the
// LOWEST leg stop: the dead plan's break-even would win). RED before.
func TestP1BReviewDriverStopSkipsADeadPlanWhenALiveOneStands(t *testing.T) {
	b := p1bFixture(t)
	b.positions("short", 2, p1bPLHEntry)
	b.register(p1bBoxSig, "short", "BOX", 1, p1bBoxEntry, 26829.75, p1bBoxTgt) // the old plan, stop at its BE
	b.register(p1bPLHSig, "short", "PLH", 1, p1bPLHEntry, p1bPLHStop, p1bPLHTgt)
	b.at.mentorExitMu.Lock()
	b.at.mentorLivePos[p1bBoxSig].Finished = true
	b.at.mentorExitMu.Unlock()
	if px, ok := b.at.mentorDriverCurrentStop("MNQ", "short"); !ok || px != p1bPLHStop {
		t.Fatalf("finished BOX + live PLH: the stop must be the live plan's %.2f, got %.2f ok=%v", p1bPLHStop, px, ok)
	}
	b.at.mentorExitMu.Lock()
	b.at.mentorLivePos[p1bBoxSig].Finished = false
	b.at.mentorLivePos[p1bBoxSig].OrphanReads = 1
	b.at.mentorExitMu.Unlock()
	if px, ok := b.at.mentorDriverCurrentStop("MNQ", "short"); !ok || px != p1bPLHStop {
		t.Fatalf("orphaned BOX + live PLH: the stop must be the live plan's %.2f, got %.2f ok=%v", p1bPLHStop, px, ok)
	}
	// Alone on the side, a finished plan's stop is still read (no other plan to prefer).
	b.at.mentorExitMu.Lock()
	delete(b.at.mentorLivePos, p1bPLHSig)
	b.at.mentorExitMu.Unlock()
	if px, ok := b.at.mentorDriverCurrentStop("MNQ", "short"); !ok || px != 26829.75 {
		t.Fatalf("a lone plan keeps its stop read, got %.2f ok=%v", px, ok)
	}
}
