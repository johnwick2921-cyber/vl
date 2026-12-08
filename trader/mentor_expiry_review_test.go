package trader

import (
	"testing"
	"time"

	"vl/kernel/mentor"
	"vl/market"
	ntwire "vl/provider/ninjatrader"
	"vl/store"
)

// ── P2-C review round (2026-12-08) ──────────────────────────────────────────

// P3-1 — the bar-clock lead bound must catch a bar clock ONE BAR ahead (a
// forming bar treated as closed, an off-by-one close). At production timing
// (wall = close + 20 ms; the measured live lead is ≤ 81 ms) such a clock leads
// by ~59.98 s — inside the old 60 s bound, so the tick's own pass cancelled the
// arm authored for the NEXT candle the moment it existed. RED before.
func TestP2CReviewOneBarAheadClockNeverExpiresTheNextCandlesArm(t *testing.T) {
	r := newExpiryRig(t, "p2c-onebar")
	closeN := r.now.Add(2 * time.Minute).UnixMilli() // a 1m close instant
	expiry := closeN + 59_999                         // the arm rests ONE candle: until the next close
	r.setExpiry(t, expiry)
	wall := time.UnixMilli(closeN).Add(20 * time.Millisecond) // production timing
	r.setClock(wall)
	r.book(wall, true, false)
	r.at.mentorEvalIntentsSeam = func([]market.Kline) []mentor.Intent { return nil }
	t.Cleanup(func() { r.at.mentorEvalIntentsSeam = nil })
	r.drainFrames()
	// The newest "closed" bar is stamped ONE bar ahead: its close is closeN+60 s.
	bars := closingBars(expiry)
	if !r.at.mentorEvalOnce(bars) {
		t.Fatal("fixture: the tick did not run")
	}
	if lead := r.at.mentorBarClockMs.Load() - wall.UnixMilli(); lead < 59_000 {
		t.Fatalf("fixture: the bar clock should lead by ~60 s, lead=%d", lead)
	}
	if waitFrame(t, r.frames, ntwire.FrameCancelOrder, 400*time.Millisecond) {
		t.Fatal("a bar clock one bar ahead (lead ~59.98 s) cancelled the arm authored for the next candle — the lead bound must be a few seconds (measured live max 81 ms)")
	}
	if got := r.fresh(t); got.State != store.StateWorking {
		t.Fatalf("the next candle's arm must stay working, got %q (%q)", got.State, got.StateReason)
	}
	if mentorBarClockMaxLead > 5*time.Second {
		t.Fatalf("mentorBarClockMaxLead = %s, want ≤ 5 s", mentorBarClockMaxLead)
	}
}

// P3-2 — the 1 s sweep never runs while an evaluator tick is in flight (the
// scan goroutine's mentorEvalOnce may be about to ExtendArm the row); it tries
// again on the next tick. RED before: the sweep ignored mentorEvalMu.
func TestP2CReviewSweepSkipsWhileAnEvaluatorTickIsInFlight(t *testing.T) {
	r := newExpiryRig(t, "p2c-evalmu")
	expiry := r.now.Add(2*time.Minute).UnixMilli() - 1
	r.setExpiry(t, expiry)
	wall := time.UnixMilli(expiry).Add(2500 * time.Millisecond)
	r.setClock(wall)
	r.book(wall, true, false)
	r.drainFrames()
	r.at.mentorEvalMu.Lock()
	cancelled := r.at.mentorExpirySweepPassAt(wall)
	r.at.mentorEvalMu.Unlock()
	if cancelled || waitFrame(t, r.frames, ntwire.FrameCancelOrder, 300*time.Millisecond) {
		t.Fatal("the sweep cancelled while an evaluator tick held mentorEvalMu — a keep (ExtendArm) in flight could be cancelled")
	}
	if n := r.at.mentorCountSnapshot()["expiry_sweep_skipped_busy"]; n < 1 {
		t.Fatalf("a skipped sweep is counted (expiry_sweep_skipped_busy), got %d", n)
	}
	if !r.at.mentorExpirySweepPassAt(wall) {
		t.Fatal("with the evaluator idle the next sweep cancels")
	}
	if !waitFrame(t, r.frames, ntwire.FrameCancelOrder, time.Second) {
		t.Fatal("no cancel_order after the evaluator released")
	}
}

// P3-5 — the sweep runs on the event-loop goroutine; it must never BLOCK it
// behind another armed pass (an EOD synchronous cancel holds armedPassMu up to
// ~4 s; a FINAL kick waiting behind it delays the exit drive). RED before:
// the sweep blocked on armedPassMu.
func TestP2CReviewSweepNeverBlocksOnABusyArmedPass(t *testing.T) {
	r := newExpiryRig(t, "p2c-passmu")
	expiry := r.now.Add(2*time.Minute).UnixMilli() - 1
	r.setExpiry(t, expiry)
	wall := time.UnixMilli(expiry).Add(2500 * time.Millisecond)
	r.setClock(wall)
	r.book(wall, true, false)
	r.drainFrames()
	r.at.armedPassMu.Lock()
	done := make(chan bool, 1)
	go func() { done <- r.at.mentorExpirySweepPassAt(wall) }()
	select {
	case got := <-done:
		r.at.armedPassMu.Unlock()
		if got {
			t.Fatal("the sweep cancelled while another pass held armedPassMu")
		}
	case <-time.After(500 * time.Millisecond):
		r.at.armedPassMu.Unlock()
		<-done
		t.Fatal("the sweep BLOCKED the event loop on armedPassMu (another pass in flight) — it must skip and retry on the next 1 s tick")
	}
	if !r.at.mentorExpirySweepPassAt(wall) {
		t.Fatal("with the pass lock free the next sweep cancels")
	}
}
