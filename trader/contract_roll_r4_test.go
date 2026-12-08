package trader

import (
	"testing"
	"time"

	ntwire "vl/provider/ninjatrader"
	ntTrader "vl/trader/ninjatrader"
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

// ── AUDIT-FIX ROUND 4 — G6 (P3): ONE PUSH PER BOX-LEVEL UNKNOWN EPISODE ───────
//
// R3 F4's "Contract unknown" push key carried each trader's OWN
// contractMismatchSince, so N traders on one box — first seeing the same
// unknown at different beats — pushed N times for one episode. The key is now
// box-level facts (unknown|symbol|bars|front) plus ONE episode start shared at
// the server (the first trader to see it starts it; every trader reads it).
// RED before G6: 2 pushes.
func TestR4G6TwoTradersOneSustainedUnknownPushOnce(t *testing.T) {
	rec, flush := installPush(t)
	a, w := rollTrader(t, "roll-r4g6-a")
	if err := ntwire.WriteFrame(w.conn, ntwire.FrameHeartbeat, ntwire.HeartbeatPayload{BuildID: ntwire.MinAddonBuildContractRoll}); err != nil {
		t.Fatal(err)
	}
	parityWaitFor(t, "far side proven", func() bool { return w.srv.FarSideBuildID() == ntwire.MinAddonBuildContractRoll })
	b, _ := pauseTrader(t)
	b.id, b.store, b.trader = "roll-r4g6-b", a.store, ntTraderOnSameServer(t, w)
	t0 := time.Now()
	a.checkContractMismatch(t0)
	b.checkContractMismatch(t0.Add(45 * time.Second)) // the second trader first sees it a beat later
	a.checkContractMismatch(t0.Add(time.Minute))
	b.checkContractMismatch(t0.Add(time.Minute + 45*time.Second))
	flush()
	if n := countContaining(rec.all(), "Contract unknown"); n != 0 {
		t.Fatalf("inside the grace: no push, got %d", n)
	}
	for _, d := range []time.Duration{contractMismatchGrace + time.Second, contractMismatchGrace + 50*time.Second, contractMismatchGrace + 2*time.Minute} {
		a.checkContractMismatch(t0.Add(d))
		b.checkContractMismatch(t0.Add(d + 45*time.Second))
	}
	flush()
	if n := countContaining(rec.all(), "Contract unknown"); n != 1 {
		t.Fatalf("G6: two traders, ONE sustained unknown on the box — exactly one owner push, got %d: %q", n, rec.all())
	}
	// The episode ends when the gate leaves unknown; a NEW unknown later is a new episode (one more push).
	writeAck(t, w, "MNQ 12-26")
	writeReport(t, w, ntwire.ContractReport{Symbol: "MNQ", FrontMonth: "MNQ 12-26", BarsContract: "MNQ 12-26"})
	now := time.Now()
	a.checkContractMismatch(now)
	b.checkContractMismatch(now)
	late := now.Add(10 * time.Minute) // the report is now stale: unknown again
	for _, d := range []time.Duration{0, time.Minute, contractMismatchGrace + time.Second, contractMismatchGrace + time.Minute} {
		a.checkContractMismatch(late.Add(d))
		b.checkContractMismatch(late.Add(d + 20*time.Second))
	}
	flush()
	if n := countContaining(rec.all(), "Contract unknown"); n != 2 {
		t.Fatalf("G6: a second, separate unknown episode pushes once more (2 total), got %d: %q", n, rec.all())
	}
}

// ntTraderOnSameServer: a second trader's own TCPTrader on the box's one server
// (production: one NewTCPTrader per trader, one shared TCPServer).
func ntTraderOnSameServer(t *testing.T, w *parityWire) *ntTrader.TCPTrader {
	t.Helper()
	return ntTrader.NewTCPTrader(w.srv, "MNQ")
}
