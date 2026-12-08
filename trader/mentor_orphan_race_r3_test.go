package trader

import (
	"sync"
	"testing"
)

// ── AUDIT-FIX ROUND 3 — F5 (P3, race) ──────────────────────────────────────────
//
// mentorPlanOrphaned (the exit drive's own-orders gate, run on the trader's
// event loop) wrote p.OrphanReads / p.OrphanLogged with NO lock, while the
// protection reconciler's stop read (mentorPlanDeadForStopRead, its own
// goroutine) reads p.OrphanReads under mentorExitMu. Both are the PRODUCTION
// functions; the two goroutines below are the two callers' shapes.
//
// RED before the fix under -race: "WARNING: DATA RACE" on OrphanReads.
func TestR3F5OrphanCountersAreWrittenUnderTheExitLock(t *testing.T) {
	at, _ := pauseTrader(t)
	p := &mentorLivePos{}
	p.Legs[0].SignalID = "r3f5-0000-0000"
	p.Legs[0].Qty = 1
	p.Pos.Side = "short"
	p.Pos.Contracts = 1
	empty := mentorOwnOrders{known: true, live: map[string]bool{}} // a fresh book holding none of the plan's orders
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { // the exit drive
		defer wg.Done()
		for i := 0; i < 300; i++ {
			at.mentorPlanOrphaned(p, empty)
		}
	}()
	go func() { // the protection reconciler's stop read
		defer wg.Done()
		for i := 0; i < 300; i++ {
			_ = at.mentorPlanDeadForStopRead(p)
		}
	}()
	wg.Wait()
	if !at.mentorPlanDeadForStopRead(p) {
		t.Fatal("a plan with no own orders on fresh books must read dead to the stop reader")
	}
}
