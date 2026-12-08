package trader

import (
	"testing"
	"time"

	ntwire "vl/provider/ninjatrader"
)

// ── AUDIT-FIX ROUND 4 — G1 (P2): EVERY IN-PROCESS CONTRACT CHANGE LATCHES ─────
//
// Round 3 F3 let only a roll ACK whose front_source named NT8's own table latch
// post_roll. But the roll RECORD sticks: once an ACK named 03-27 from the
// AddOn's date-rule fallback (Thu 12-10, reachable through a reconnect rebuild
// that re-resolved through Resolve), the ring was purged and the mentor state
// stayed seeded on 12-26 — and every later ACK naming 03-27 (NT8's real switch,
// Mon 12-14) returns early at prev == contract. So the fallback source sat on
// the record and entries resumed WITHOUT a restart on December-seeded state.
// Now every contract change the running process sees latches post_roll,
// whatever its source; the AddOn keeps the bars off the fallback (the watchdog
// RollTrigger gate, and a reconnect / re-subscribe re-opens the ALREADY-named
// contract when Resolve is not NT8's table — harness K8).

// The reviewer's probe (rv-r3 zz_review_r3_probe_test.go), as a pin: a
// fallback-sourced roll on Thu 12-10, then Mon 12-14 11:00 after NT8's real
// switch, orders = bars = 03-27. RED before G1: open.
func TestR4G1FallbackSourcedRollThenNT8SwitchStaysPostRoll(t *testing.T) {
	mon := rollCT(t, "2026-12-14 11:00")
	marFact := ntwire.OrderContractFact{Symbol: "MNQ", FrontMonth: "MNQ 03-27", BarsContract: "MNQ 03-27",
		NextContract: "MNQ 06-27", NextRollAt: nt8RollJun27, NextRollDate: "2027-03-09", Source: "heartbeat", ReceivedAt: mon.Add(-time.Minute)}
	f := preRollFacts{Now: mon, Symbol: "MNQ", BarsContract: "MNQ 03-27", HaveOrder: true, Order: marFact,
		FarSideBuild: ntwire.MinAddonBuildContractRoll, RolledFrom: "MNQ 12-26", RolledAt: rollCT(t, "2026-12-10 09:00"), RollSource: "date-rule-fallback"}
	for _, src := range []string{"date-rule-fallback", "rolling->MNQ 03-27", "", "anything-else"} {
		f.RollSource = src
		v := preRollVerdictAt(f)
		if !v.Blocked || v.State != "post_roll" {
			t.Errorf("G1: an in-process roll (source %q) must hold entries until a restart (ring purged, mentor state seeded on MNQ 12-26); got %+v", src, v)
		}
	}
	// Thu 12-10 itself, on the fallback-named contract: held too (the AddOn no
	// longer moves the bars on its fallback; if anything did, the ring is purged).
	thu := f
	thu.Now = rollCT(t, "2026-12-10 09:30")
	thu.RollSource = "date-rule-fallback"
	if v := preRollVerdictAt(thu); v.State != "post_roll" {
		t.Errorf("G1: a fallback-named roll on Thu 12-10 holds entries (post_roll): %+v", v)
	}
	// A process whose FIRST ACK names March (a restart after the switch) opens.
	fresh := f
	fresh.RolledFrom, fresh.RolledAt, fresh.RollSource = "", time.Time{}, ""
	if v := preRollVerdictAt(fresh); v.Blocked || v.State != "open" {
		t.Errorf("a restart whose first ACK names March is not a roll: open, got %+v", v)
	}
}

// The same through REAL frames: ACK 12-26 (NT8's table), an ACK naming 03-27
// from the date-rule fallback, then — Monday — NT8's own table naming 03-27
// (same contract: the server returns early, the fallback record stays). The
// gate the admission and /api/health read is post_roll throughout. RED before
// G1: "open" after the Monday ACK.
func TestR4G1FallbackACKThenNT8SwitchOnTheWireHoldsUntilRestart(t *testing.T) {
	at, w := rollTrader(t, "roll-r4g1")
	ack := func(c, src string) {
		p := ntwire.SubscribedPayload{Symbol: "MNQ", ResolvedContract: c, FrontMonth: c, FrontSource: src}
		if err := ntwire.WriteFrame(w.conn, ntwire.FrameSubscribed, p); err != nil {
			t.Fatal(err)
		}
		parityWaitFor(t, "ACK "+c+" "+src, func() bool { return w.nt.BarsSubscriptionStates()["MNQ"].Contract == c })
	}
	ack("MNQ 12-26", "rolling->MNQ 12-26")
	ack("MNQ 03-27", "date-rule-fallback")
	ack("MNQ 03-27", "rolling->MNQ 03-27")
	writeReport(t, w, ntwire.ContractReport{Symbol: "MNQ", FrontMonth: "MNQ 03-27", BarsContract: "MNQ 03-27",
		NextContract: "MNQ 06-27", NextRollAtMs: nt8RollJun27.UnixMilli(), NextRollDate: "2027-03-09"})
	h, ok := at.HealthContract(time.Now())
	if !ok || h.Gate != "post_roll" || !h.EntriesBlocked {
		t.Fatalf("G1: after an in-process 12-26 -> 03-27 change (fallback-named, then NT8 agreeing) entries must stay held until a restart: %+v ok=%v", h, ok)
	}
	if why, blocked := at.entryBlockedByPreRoll(time.Now()); !blocked {
		t.Fatalf("G1: the admission predicate must refuse (post_roll), got open %q", why)
	}
}
