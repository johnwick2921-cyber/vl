package trader

import (
	"os"
	"strings"
	"testing"
	"time"

	"vl/kernel"
	ntwire "vl/provider/ninjatrader"
	"vl/telemetry"
)

// ── CONTRACT ROLL — the pre-roll gate (fix/contract-roll-1207, live audit P1-A) ─
//
// NT8's rollover table (NinjaTrader.sqlite MasterInstruments.UserData, read
// 2026-12-07): MNQ 03-27 becomes front on 2026-12-14; MNQ 06-27 on 2027-03-09.
// Those dates are fixture constants here.

var (
	nt8RollMar27 = time.UnixMilli(1797228000000) // 2026-12-14 00:00 CST
	nt8RollJun27 = time.UnixMilli(1804572000000) // 2027-03-09 00:00 CST
)

func rollCT(t *testing.T, s string) time.Time {
	t.Helper()
	tm, err := time.ParseInLocation("2006-01-02 15:04", s, kernel.CTLocation())
	if err != nil {
		t.Fatal(err)
	}
	return tm
}

func decFact(received time.Time) ntwire.OrderContractFact {
	return ntwire.OrderContractFact{Symbol: "MNQ", FrontMonth: "MNQ 12-26", BarsContract: "MNQ 12-26",
		NextContract: "MNQ 03-27", NextRollAt: nt8RollMar27, NextRollDate: "2026-12-14", Source: "heartbeat", ReceivedAt: received}
}

// The verdict table: every state the December roll passes through, plus the
// fail-closed and the older-AddOn rows.
//
// RED on the base: no pre-roll gate existed — every row read "open" (the only
// roll gate was the 3-day expiry block, Dec 15-18, which never looked at NT8).
func TestPreRollVerdictAcrossTheDecemberRoll(t *testing.T) {
	newBuild := ntwire.MinAddonBuildContractRoll
	cases := []struct {
		name      string
		f         preRollFacts
		blocked   bool
		state     string
		reasonHas string
	}{
		{"Fri 12-11 RTH: a quiet Dec day", preRollFacts{Now: rollCT(t, "2026-12-11 10:00"), BarsContract: "MNQ 12-26", HaveOrder: true, Order: decFact(rollCT(t, "2026-12-11 09:59")), FarSideBuild: newBuild}, false, "open", ""},
		{"Sat 12-12 23:59: 1 min before the 24h lead", preRollFacts{Now: rollCT(t, "2026-12-12 23:59"), BarsContract: "MNQ 12-26", HaveOrder: true, Order: decFact(rollCT(t, "2026-12-12 23:58")), FarSideBuild: newBuild}, false, "open", ""},
		{"Sun 12-13 00:00: 24h before NT8's switch", preRollFacts{Now: rollCT(t, "2026-12-13 00:00"), BarsContract: "MNQ 12-26", HaveOrder: true, Order: decFact(rollCT(t, "2026-12-12 23:59")), FarSideBuild: newBuild}, true, "pre_roll", "MNQ 03-27"},
		{"Sun 12-13 17:05 reopen: still before the switch", preRollFacts{Now: rollCT(t, "2026-12-13 17:05"), BarsContract: "MNQ 12-26", HaveOrder: true, Order: decFact(rollCT(t, "2026-12-13 17:04")), FarSideBuild: newBuild}, true, "pre_roll", "2026-12-14"},
		{"Mon 12-14 10:30: table date passed, NT8 NOT switched yet (Sep: 10:26:46-10:42:36)", preRollFacts{Now: rollCT(t, "2026-12-14 10:30"), BarsContract: "MNQ 12-26", HaveOrder: true, Order: decFact(rollCT(t, "2026-12-14 10:29")), FarSideBuild: newBuild}, true, "pre_roll", ""},
		{"NT8 switched, the bars not yet: mismatch", preRollFacts{Now: rollCT(t, "2026-12-14 11:00"), BarsContract: "MNQ 12-26", HaveOrder: true,
			Order: ntwire.OrderContractFact{FrontMonth: "MNQ 03-27", BarsContract: "MNQ 12-26", NextContract: "MNQ 06-27", NextRollAt: nt8RollJun27, ReceivedAt: rollCT(t, "2026-12-14 10:59")}, FarSideBuild: newBuild}, true, "mismatch", "orders resolve to MNQ 03-27"},
		{"AddOn rebuilt to Mar, the bot's ACK not seen yet: mismatch", preRollFacts{Now: rollCT(t, "2026-12-14 11:01"), BarsContract: "MNQ 12-26", HaveOrder: true,
			Order: ntwire.OrderContractFact{FrontMonth: "MNQ 12-26", BarsContract: "MNQ 03-27", NextContract: "MNQ 03-27", NextRollAt: nt8RollMar27, ReceivedAt: rollCT(t, "2026-12-14 11:00")}, FarSideBuild: newBuild}, true, "mismatch", "AddOn's bars are on MNQ 03-27"},
		{"bars and orders both March: AUTOMATIC RESUMPTION", preRollFacts{Now: rollCT(t, "2026-12-14 11:02"), BarsContract: "MNQ 03-27", HaveOrder: true,
			Order: ntwire.OrderContractFact{FrontMonth: "MNQ 03-27", BarsContract: "MNQ 03-27", NextContract: "MNQ 06-27", NextRollAt: nt8RollJun27, ReceivedAt: rollCT(t, "2026-12-14 11:01")}, FarSideBuild: newBuild}, false, "open", ""},
		{"stale report: fail closed", preRollFacts{Now: rollCT(t, "2026-12-11 10:00"), BarsContract: "MNQ 12-26", HaveOrder: true, Order: decFact(rollCT(t, "2026-12-11 09:58")), FarSideBuild: newBuild}, true, "unknown", "old"},
		{"no report yet: fail closed", preRollFacts{Now: rollCT(t, "2026-12-11 10:00"), BarsContract: "MNQ 12-26", FarSideBuild: newBuild}, true, "unknown", "not reported"},
		{"no ACK yet: fail closed", preRollFacts{Now: rollCT(t, "2026-12-11 10:00"), HaveOrder: true, Order: decFact(rollCT(t, "2026-12-11 09:59")), FarSideBuild: newBuild}, true, "unknown", "no subscribed ACK"},
		{"NT8 named no next roll: date fallback (inside)", preRollFacts{Now: rollCT(t, "2026-12-11 10:00"), BarsContract: "MNQ 12-26", HaveOrder: true,
			Order: ntwire.OrderContractFact{FrontMonth: "MNQ 12-26", BarsContract: "MNQ 12-26", ReceivedAt: rollCT(t, "2026-12-11 09:59")}, FarSideBuild: newBuild}, true, "fallback_window", "NT8 named no next rollover"},
		{"older AddOn, 12-09: open", preRollFacts{Now: rollCT(t, "2026-12-09 10:00"), BarsContract: "MNQ 12-26", FarSideBuild: "2026-12-05-b"}, false, "open", ""},
		{"older AddOn, 12-10 00:00 (expiry 12-18 − 8d): fallback", preRollFacts{Now: rollCT(t, "2026-12-10 00:00"), BarsContract: "MNQ 12-26", FarSideBuild: "2026-12-05-b"}, true, "fallback_window", "2026-12-05-b"},
		{"older AddOn, after the expiry: open", preRollFacts{Now: rollCT(t, "2026-12-19 10:00"), BarsContract: "MNQ 12-26", FarSideBuild: "2026-12-05-b"}, false, "open", ""},
		{"older AddOn, nothing named: nothing to judge", preRollFacts{Now: rollCT(t, "2026-12-14 10:00"), FarSideBuild: ""}, false, "open", ""},
		{"in-process roll: HELD until a restart (review P1)", preRollFacts{Now: rollCT(t, "2026-12-14 11:02"), BarsContract: "MNQ 03-27", RolledFrom: "MNQ 12-26", RolledAt: rollCT(t, "2026-12-14 10:42"), HaveOrder: true,
			Order: ntwire.OrderContractFact{FrontMonth: "MNQ 03-27", BarsContract: "MNQ 03-27", NextContract: "MNQ 06-27", NextRollAt: nt8RollJun27, ReceivedAt: rollCT(t, "2026-12-14 11:01")}, FarSideBuild: newBuild}, true, "post_roll", "restart"},
		{"in-process roll, older AddOn: HELD too", preRollFacts{Now: rollCT(t, "2026-12-20 10:00"), BarsContract: "MNQ 03-27", RolledFrom: "MNQ 12-26", RolledAt: rollCT(t, "2026-12-14 10:42"), FarSideBuild: "2026-12-05-b"}, true, "post_roll", "MNQ 12-26"},
	}
	for _, c := range cases {
		v := preRollVerdictAt(c.f)
		if v.Blocked != c.blocked || v.State != c.state || (c.reasonHas != "" && !strings.Contains(v.Reason, c.reasonHas)) {
			t.Errorf("%s: got blocked=%v state=%q reason=%q; want blocked=%v state=%q reason~%q", c.name, v.Blocked, v.State, v.Reason, c.blocked, c.state, c.reasonHas)
		}
	}
}

// rollTrader is a trader on a REAL wire (server + fake AddOn conn + TCPTrader).
func rollTrader(t *testing.T, id string) (*AutoTrader, *parityWire) {
	t.Helper()
	w := newParityWire(t, false)
	at, _ := pauseTrader(t)
	at.id = id
	at.trader = w.nt
	return at, w
}

func writeAck(t *testing.T, w *parityWire, contract string) {
	t.Helper()
	writeAckFrom(t, w, contract, true)
}

// writeAckFrom: newAddon=false is an older AddOn's ACK (resolved_contract only).
func writeAckFrom(t *testing.T, w *parityWire, contract string, newAddon bool) {
	t.Helper()
	p := ntwire.SubscribedPayload{Symbol: "MNQ", ResolvedContract: contract}
	if newAddon {
		p.FrontMonth = contract
	}
	if err := ntwire.WriteFrame(w.conn, ntwire.FrameSubscribed, p); err != nil {
		t.Fatal(err)
	}
	parityWaitFor(t, "ACK "+contract, func() bool { return w.nt.BarsSubscriptionStates()["MNQ"].Contract == contract })
}

func writeReport(t *testing.T, w *parityWire, r ntwire.ContractReport) {
	t.Helper()
	if err := ntwire.WriteFrame(w.conn, ntwire.FrameHeartbeat, ntwire.HeartbeatPayload{BuildID: ntwire.MinAddonBuildContractRoll, Contracts: []ntwire.ContractReport{r}}); err != nil {
		t.Fatal(err)
	}
	parityWaitFor(t, "report "+r.FrontMonth+"/"+r.NextContract, func() bool {
		f, ok := w.srv.OrderContract("MNQ")
		return ok && f.FrontMonth == r.FrontMonth && f.NextContract == r.NextContract && f.BarsContract == r.BarsContract && w.srv.FarSideBuildID() == ntwire.MinAddonBuildContractRoll
	})
}

// The gate at the PRODUCTION admission call site (executeDecisionWithRecord ->
// admitEntry), fed by REAL frames: matched -> passes; NT8 switched first ->
// refused and counted; inside NT8's pre-roll window -> refused; bars and orders
// both on the new contract -> passes again by itself.
//
// RED on the base: every refusal below went past the gate (no contract_preroll).
func TestPreRollGateRefusesNewEntriesAtAdmission(t *testing.T) {
	telemetry.ResetGateBlocksForTest()
	t.Cleanup(telemetry.ResetGateBlocksForTest)
	at, w := rollTrader(t, "roll-gate-1")
	far := time.Now().Add(90 * 24 * time.Hour).UnixMilli()

	writeAck(t, w, "MNQ 12-26")
	writeReport(t, w, ntwire.ContractReport{Symbol: "MNQ", FrontMonth: "MNQ 12-26", BarsContract: "MNQ 12-26", NextContract: "MNQ 03-27", NextRollAtMs: far})
	if rec, err, past := runDecisionGate(at, "open_long", "contract_preroll:"); !past {
		t.Fatalf("matched contracts, roll 90 days out: must pass the gate (err=%v rec.Error=%q)", err, rec.Error)
	}

	// NT8 switched; the bars did not follow yet.
	writeReport(t, w, ntwire.ContractReport{Symbol: "MNQ", FrontMonth: "MNQ 03-27", BarsContract: "MNQ 12-26", NextContract: "MNQ 06-27", NextRollAtMs: far})
	before := gateBlocks(at.id, "contract_preroll")
	rec, err, past := runDecisionGate(at, "open_short", "contract_preroll:")
	if past || !strings.Contains(rec.Error, "mismatch") || !strings.Contains(rec.Error, "MNQ 03-27") || !strings.Contains(rec.Error, "MNQ 12-26") {
		t.Fatalf("orders on March, bars on December: must be REFUSED naming both (err=%v rec.Error=%q)", err, rec.Error)
	}
	if gateBlocks(at.id, "contract_preroll") != before+1 {
		t.Fatal("the refusal must be counted under contract_preroll")
	}

	// Back on December, NT8's switch one hour away: the pre-roll window.
	writeReport(t, w, ntwire.ContractReport{Symbol: "MNQ", FrontMonth: "MNQ 12-26", BarsContract: "MNQ 12-26", NextContract: "MNQ 03-27",
		NextRollAtMs: time.Now().Add(time.Hour).UnixMilli(), NextRollDate: "2026-12-14"})
	if rec, _, past := runDecisionGate(at, "open_long", "contract_preroll:"); past || !strings.Contains(rec.Error, "pre_roll") {
		t.Fatalf("inside NT8's pre-roll window: must be REFUSED (rec.Error=%q)", rec.Error)
	}

	// NT8 switched AND the rebuild's ACK named March — IN THIS PROCESS. Audit-fix
	// review P1 (2026-12-08): the ring was purged and the mentor's seeded state
	// (1m EMAs, trigger lines, stitched key levels) was built on December; nothing
	// re-seeds it on a roll. Entries stay HELD (post_roll) until a restart — they
	// do NOT reopen by themselves. (Before this round they did: RED.)
	writeAck(t, w, "MNQ 03-27")
	writeReport(t, w, ntwire.ContractReport{Symbol: "MNQ", FrontMonth: "MNQ 03-27", BarsContract: "MNQ 03-27", NextContract: "MNQ 06-27", NextRollAtMs: far})
	if rec, _, past := runDecisionGate(at, "open_long", "contract_preroll:"); past || !strings.Contains(rec.Error, "post_roll") ||
		!strings.Contains(rec.Error, "MNQ 12-26") || !strings.Contains(rec.Error, "MNQ 03-27") || !strings.Contains(rec.Error, "restart") {
		t.Fatalf("an in-process roll: entries must stay HELD until a restart, naming both contracts (rec.Error=%q)", rec.Error)
	}
	h, ok := at.HealthContract(time.Now())
	if !ok || h.Bars != "MNQ 03-27" || h.Orders != "MNQ 03-27" || !h.Match || h.Gate != "post_roll" || !h.EntriesBlocked || h.NextContract != "MNQ 06-27" || h.ReportSource != "heartbeat" {
		t.Fatalf("health contract = %+v", h)
	}

	// A RESTART: a fresh process whose FIRST ACK names March is not a roll (no
	// previous contract this process; the boot seed reads March) — entries pass.
	at2, w2 := rollTrader(t, "roll-gate-1b")
	writeAck(t, w2, "MNQ 03-27")
	writeReport(t, w2, ntwire.ContractReport{Symbol: "MNQ", FrontMonth: "MNQ 03-27", BarsContract: "MNQ 03-27", NextContract: "MNQ 06-27", NextRollAtMs: far})
	if rec, err, past := runDecisionGate(at2, "open_long", "contract_preroll:"); !past {
		t.Fatalf("after a restart on March: entries resume (err=%v rec.Error=%q)", err, rec.Error)
	}
}

// Audit-fix review P1 + P3 (2026-12-08): the owner is told (1) once when an
// in-process roll holds entries until a restart, and (2) once when NT8 has NOT
// switched 12 h after its own table date (a pre_roll with no end is a silent
// no-trade day otherwise). Box-level: two traders, one message each.
//
// RED before this round: neither push existed (only `mismatch` raised a P0).
func TestContractRollAndOverduePreRollPushTheOwnerOnce(t *testing.T) {
	rec, flush := installPush(t)
	at, w := rollTrader(t, "roll-push-3")
	t0 := time.Now()
	rollAt := t0.Add(-13 * time.Hour)
	// NT8's table date passed 13 h ago and NT8 still names December: pre_roll, overdue.
	writeAck(t, w, "MNQ 12-26")
	writeReport(t, w, ntwire.ContractReport{Symbol: "MNQ", FrontMonth: "MNQ 12-26", BarsContract: "MNQ 12-26",
		NextContract: "MNQ 03-27", NextRollAtMs: rollAt.UnixMilli(), NextRollDate: "2026-12-14"}) // a real heartbeat frame: the AddOn proves its build
	// 11 h after the table date: no push yet.
	at.checkContractMismatch(rollAt.Add(11 * time.Hour))
	flush()
	if n := countContaining(rec.all(), "has not switched"); n != 0 {
		t.Fatalf("11 h past NT8's table date: no overdue push yet, got %d", n)
	}
	at.checkContractMismatch(t0)
	at.checkContractMismatch(t0.Add(time.Second))
	at2, _ := pauseTrader(t)
	at2.id, at2.store, at2.trader = "roll-push-4", at.store, at.trader
	at2.checkContractMismatch(t0)
	flush()
	msgs := rec.all()
	if n := countContaining(msgs, "has not switched"); n != 1 {
		t.Fatalf("ONE overdue pre-roll push, got %d: %q", n, msgs)
	}
	if !strings.Contains(strings.Join(msgs, "\n"), "MNQ 03-27") || !strings.Contains(strings.Join(msgs, "\n"), "held") {
		t.Fatalf("the overdue push must name the next contract and say entries are held: %q", msgs)
	}

	// NT8 switches and the bars follow in THIS process: post_roll, one push saying restart.
	writeAck(t, w, "MNQ 03-27")
	w.srv.NoteOrderContractForTest(ntwire.ContractReport{Symbol: "MNQ", FrontMonth: "MNQ 03-27", BarsContract: "MNQ 03-27",
		NextContract: "MNQ 06-27", NextRollAtMs: t0.Add(90 * 24 * time.Hour).UnixMilli()}, "heartbeat", t0)
	at.checkContractMismatch(t0.Add(2 * time.Second))
	at.checkContractMismatch(t0.Add(time.Minute))
	at2.checkContractMismatch(t0.Add(time.Minute))
	flush()
	msgs = rec.all()
	if n := countContaining(msgs, "Contract rolled"); n != 1 {
		t.Fatalf("ONE post-roll push, got %d: %q", n, msgs)
	}
	var pr string
	for _, m := range msgs {
		if strings.Contains(m, "Contract rolled") {
			pr = m
		}
	}
	if !strings.Contains(pr, "MNQ 12-26") || !strings.Contains(pr, "MNQ 03-27") || !strings.Contains(pr, "restart") || !strings.Contains(pr, "held") {
		t.Fatalf("the post-roll push must name both contracts and say entries are held until a restart: %q", pr)
	}
}

// An older AddOn's ACK far from the expiry passes (the legacy gates apply); a
// PROVEN AddOn refuses until both sides are named (fail closed), then passes.
func TestPreRollGateFailsClosedForAProvenAddonWithoutAReport(t *testing.T) {
	at, w := rollTrader(t, "roll-gate-2")
	writeAckFrom(t, w, "MNQ 12-99", false)
	if _, _, past := runDecisionGate(at, "open_long", "contract_preroll:"); !past {
		t.Fatal("an older/unknown AddOn far from the expiry: the pre-roll gate must not refuse")
	}

	at2, w2 := rollTrader(t, "roll-gate-3")
	if err := ntwire.WriteFrame(w2.conn, ntwire.FrameHeartbeat, ntwire.HeartbeatPayload{BuildID: ntwire.MinAddonBuildContractRoll}); err != nil {
		t.Fatal(err)
	}
	parityWaitFor(t, "far side proven", func() bool { return w2.srv.FarSideBuildID() == ntwire.MinAddonBuildContractRoll })
	if rec, _, past := runDecisionGate(at2, "open_long", "contract_preroll:"); past || !strings.Contains(rec.Error, "unknown") {
		t.Fatalf("a proven AddOn, no ACK and no report: must be REFUSED (rec.Error=%q)", rec.Error)
	}
	h, _ := at2.HealthContract(time.Now())
	if h.Bars != "n/a" || h.Orders != "n/a" || h.Match || !h.EntriesBlocked || h.ReportAgeSecs != -1 {
		t.Fatalf("health must say n/a, never a guess: %+v", h)
	}
	writeAckFrom(t, w2, "MNQ 12-99", true) // the new AddOn's ACK names both sides
	if rec, _, past := runDecisionGate(at2, "open_long", "contract_preroll:"); !past {
		t.Fatalf("the ACK named bars and orders alike: must pass (rec.Error=%q)", rec.Error)
	}
}

// A mismatch that outlives the grace raises ONE P0 + ONE owner push (box-level:
// two traders, one message); a mismatch inside the grace (a normal roll's
// rebuild) raises nothing.
func TestContractMismatchPushesTheOwnerOnceAfterTheGrace(t *testing.T) {
	rec, flush := installPush(t)
	at, w := rollTrader(t, "roll-push-1")
	writeAck(t, w, "MNQ 12-26")
	writeReport(t, w, ntwire.ContractReport{Symbol: "MNQ", FrontMonth: "MNQ 03-27", BarsContract: "MNQ 12-26"})
	t0 := time.Now()
	// The 30 s heartbeats keep the report fresh across the simulated minutes: fed
	// through the SAME recorder the heartbeat handler calls (pinned in
	// provider/ninjatrader TestAckAndHeartbeatRecordTheOrderContract).
	beat := func(at time.Time, front, bars string) {
		w.srv.NoteOrderContractForTest(ntwire.ContractReport{Symbol: "MNQ", FrontMonth: front, BarsContract: bars}, "heartbeat", at)
	}
	check := func(tr *AutoTrader, d time.Duration) {
		beat(t0.Add(d), "MNQ 03-27", "MNQ 12-26")
		tr.checkContractMismatch(t0.Add(d))
	}
	check(at, 0)
	check(at, time.Minute)
	flush()
	if n := countContaining(rec.all(), "Contract mismatch"); n != 0 {
		t.Fatalf("inside the 2-min grace: no push, got %d", n)
	}
	check(at, contractMismatchGrace+time.Second)
	check(at, contractMismatchGrace+time.Minute)
	// a second trader on the same box sees the same mismatch
	at2, _ := pauseTrader(t)
	at2.id, at2.store, at2.trader = "roll-push-2", at.store, at.trader
	check(at2, 0)
	check(at2, contractMismatchGrace+time.Second)
	flush()
	msgs := rec.all()
	if n := countContaining(msgs, "Contract mismatch"); n != 1 {
		t.Fatalf("ONE owner push per mismatch episode, got %d: %q", n, msgs)
	}
	if !strings.Contains(msgs[0], "MNQ 03-27") || !strings.Contains(msgs[0], "MNQ 12-26") || !strings.Contains(msgs[0], "New entries are refused") {
		t.Fatalf("the push must name both contracts and say entries are refused: %q", msgs[0])
	}
	// The mismatch clears: the episode ends (a later one is a new episode).
	writeAck(t, w, "MNQ 03-27")
	writeReport(t, w, ntwire.ContractReport{Symbol: "MNQ", FrontMonth: "MNQ 03-27", BarsContract: "MNQ 03-27"})
	at.checkContractMismatch(t0.Add(10 * time.Minute))
	if at.contractMismatchKey != "" {
		t.Fatal("a cleared mismatch must end the episode")
	}
}

// The 60 s monitor beat is the production caller of checkContractMismatch.
func TestMonitorTickRunsTheContractMismatchCheck(t *testing.T) {
	b, err := os.ReadFile("auto_trader_risk.go")
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	i := strings.Index(src, "func (at *AutoTrader) monitorTick(")
	if i < 0 || !strings.Contains(src[i:i+2000], "at.checkContractMismatch(now)") {
		t.Fatal("monitorTick must call at.checkContractMismatch(now)")
	}
}

// ── AUDIT-FIX ROUND 3 — F3 (P3, false roll) ───────────────────────────────────
//
// Between Thu 12-10 (MNQ 12-26 expiry 12-18 minus 8 days) and NT8's real switch
// (Mon 12-14 per NT8's table), the AddOn's DATE-RULE fallback
// (VLInstrumentLookup.Resolve when NT8 refuses its rolling name) names MNQ 03-27.
// An ACK naming 03-27 from that fallback is NOT NT8 rolling: Go must not latch
// post_roll (which holds every entry until a restart) on it. RED before the
// fix: post_roll on Thu 12-10.
func TestR3F3DateRuleFallbackACKNeverLatchesPostRoll(t *testing.T) {
	thu := rollCT(t, "2026-12-10 09:00")
	marFact := ntwire.OrderContractFact{Symbol: "MNQ", FrontMonth: "MNQ 03-27", BarsContract: "MNQ 03-27",
		NextContract: "MNQ 06-27", NextRollAt: nt8RollJun27, NextRollDate: "2027-03-09", Source: "heartbeat", ReceivedAt: thu.Add(-time.Minute)}
	fb := preRollFacts{Now: thu, Symbol: "MNQ", BarsContract: "MNQ 03-27", HaveOrder: true, Order: marFact,
		FarSideBuild: ntwire.MinAddonBuildContractRoll, RolledFrom: "MNQ 12-26", RolledAt: thu.Add(-10 * time.Minute), RollSource: "date-rule-fallback"}
	if v := preRollVerdictAt(fb); v.State == "post_roll" {
		t.Fatalf("F3: a roll named by the DATE-RULE fallback latched post_roll on Thu 12-10 (entries held until a restart): %+v", v)
	}
	// NT8's own table named it: the latch stands (review P1, unchanged).
	nt8 := fb
	nt8.RollSource = "rolling->MNQ 03-27"
	if v := preRollVerdictAt(nt8); v.State != "post_roll" || !v.Blocked {
		t.Fatalf("a roll NT8's own table named must latch post_roll: %+v", v)
	}
	// An older AddOn cannot say: fail closed (latch), as before.
	old := fb
	old.RollSource = ""
	if v := preRollVerdictAt(old); v.State != "post_roll" {
		t.Fatalf("an ACK with no front_source (older AddOn) keeps the fail-closed latch: %+v", v)
	}
}

// The same through REAL frames: ACK 12-26 (NT8's table), then an ACK naming
// 03-27 whose front_source is the date-rule fallback — the health/gate the
// admission reads is not post_roll.
func TestR3F3FallbackACKOnTheWireIsNotARollLatch(t *testing.T) {
	at, w := rollTrader(t, "roll-r3f3")
	ack := func(c, src string) {
		p := ntwire.SubscribedPayload{Symbol: "MNQ", ResolvedContract: c, FrontMonth: c, FrontSource: src}
		if err := ntwire.WriteFrame(w.conn, ntwire.FrameSubscribed, p); err != nil {
			t.Fatal(err)
		}
		parityWaitFor(t, "ACK "+c, func() bool { return w.nt.BarsSubscriptionStates()["MNQ"].Contract == c })
	}
	ack("MNQ 12-26", "rolling->MNQ 12-26")
	ack("MNQ 03-27", "date-rule-fallback")
	f, ok := w.srv.CurrentContract("MNQ")
	if !ok || f.Previous != "MNQ 12-26" || f.RollSource != "date-rule-fallback" {
		t.Fatalf("the roll record must carry the ACK's front_source: %+v ok=%v", f, ok)
	}
	if h, _ := at.HealthContract(time.Now()); h.Gate == "post_roll" {
		t.Fatalf("F3: a date-rule-fallback ACK latched post_roll: %+v", h)
	}
}

// ── AUDIT-FIX ROUND 3 — F4 (P3, alerts) ──────────────────────────────────────
//
// pre_roll started SILENTLY on Sun 12-13 00:00 CT: the gate refused every entry
// from then until NT8 switches (Mon ~10:30 CT in September) and nothing told the
// owner, who must be flat across the switch and restart after it. Now ONE P0 at
// pre_roll start names the switch, says restart after it, and lists the open
// positions and working orders per account as NT8 last reported them. The
// post_roll push no longer claims "exits not affected"; unknown (sustained) and
// fallback_window push too. Production callers: checkContractMismatch (the 60 s
// monitorTick beat — TestMonitorTickRunsTheContractMismatchCheck).
func TestR3F4PreRollStartPushesOnceWithTheBook(t *testing.T) {
	rec, flush := installPush(t)
	at, w := rollTrader(t, "roll-r3f4")
	writeAck(t, w, "MNQ 12-26")
	writeReport(t, w, ntwire.ContractReport{Symbol: "MNQ", FrontMonth: "MNQ 12-26", BarsContract: "MNQ 12-26",
		NextContract: "MNQ 03-27", NextRollAtMs: nt8RollMar27.UnixMilli(), NextRollDate: "2026-12-14"})
	w.srv.SetAccountsList([]ntwire.AccountInfo{{Name: "Sim101", IsSim: true}}, "Sim101")
	w.srv.SeedPositionsForTest("Sim101", []ntwire.OpenPosition{{Symbol: "MNQ", Side: "short", Quantity: 3, AvgPrice: 26830.75}})
	w.srv.OrderSnapshots().PutAt(ntwire.OrderSnapshotPayload{Account: "Sim101", Orders: []ntwire.NT8Order{
		{Name: "ab0a0471-sl2", State: "Accepted", Type: "stop", StopPrice: 26851.00, Quantity: 1, Symbol: "MNQ"},
		{Name: "ab0a0471-tp2", State: "Working", Type: "limit", LimitPrice: 26800.00, Quantity: 1, Symbol: "MNQ"},
		{Name: "old-tp", State: "Filled", Type: "limit", LimitPrice: 26700.00, Quantity: 1, Symbol: "MNQ"},
	}}, time.Now())
	// The report must stay fresh across the simulated clock (the 30 s heartbeat).
	beat := func(now time.Time) {
		w.srv.NoteOrderContractForTest(ntwire.ContractReport{Symbol: "MNQ", FrontMonth: "MNQ 12-26", BarsContract: "MNQ 12-26",
			NextContract: "MNQ 03-27", NextRollAtMs: nt8RollMar27.UnixMilli(), NextRollDate: "2026-12-14"}, "heartbeat", now)
	}
	sat := rollCT(t, "2026-12-12 23:59")
	beat(sat)
	at.checkContractMismatch(sat)
	flush()
	if n := countContaining(rec.all(), "New entries held"); n != 0 {
		t.Fatalf("before the pre-roll window: no push, got %d", n)
	}
	sun := rollCT(t, "2026-12-13 00:00")
	for _, d := range []time.Duration{0, time.Minute, 2 * time.Hour} {
		beat(sun.Add(d))
		at.checkContractMismatch(sun.Add(d))
	}
	at2, _ := pauseTrader(t)
	at2.id, at2.store, at2.trader = "roll-r3f4-b", at.store, at.trader
	at2.checkContractMismatch(sun.Add(3 * time.Hour))
	flush()
	msgs := rec.all()
	if n := countContaining(msgs, "New entries held from now until NT8 switches to MNQ 03-27"); n != 1 {
		t.Fatalf("F4: pre_roll must start with ONE owner push (box-level), got %d: %q", n, msgs)
	}
	var m string
	for _, x := range msgs {
		if strings.Contains(x, "New entries held from now") {
			m = x
		}
	}
	for _, want := range []string{"Mon", "10:30 CT", "restart the bot", "Sim101", "short 3", "ab0a0471-sl2", "ab0a0471-tp2"} {
		if !strings.Contains(m, want) {
			t.Fatalf("F4: the pre-roll push must name %q: %q", want, m)
		}
	}
	if strings.Contains(m, "old-tp") {
		t.Fatalf("a FILLED order is not working: %q", m)
	}
}

func TestR3F4PostRollWordingAndUnknownFallbackPush(t *testing.T) {
	rec, flush := installPush(t)
	at, w := rollTrader(t, "roll-r3f4-c")
	t0 := time.Now()
	writeAck(t, w, "MNQ 12-26")
	writeAck(t, w, "MNQ 03-27") // an in-process roll (an older-AddOn ACK source: fail-closed latch)
	w.srv.NoteOrderContractForTest(ntwire.ContractReport{Symbol: "MNQ", FrontMonth: "MNQ 03-27", BarsContract: "MNQ 03-27",
		NextContract: "MNQ 06-27", NextRollAtMs: t0.Add(90 * 24 * time.Hour).UnixMilli()}, "heartbeat", t0)
	at.checkContractMismatch(t0)
	flush()
	var pr string
	for _, x := range rec.all() {
		if strings.Contains(x, "Contract rolled") {
			pr = x
		}
	}
	if pr == "" || strings.Contains(pr, "not affected") {
		t.Fatalf("F4: the post-roll push must not claim exits are 'not affected': %q", pr)
	}
	if !strings.Contains(pr, "held contract") || !strings.Contains(pr, "flat") {
		t.Fatalf("F4: the post-roll push says exits/stops are handled on the HELD contract and to restart FLAT: %q", pr)
	}

	// unknown, sustained past the grace: ONE push.
	at3, w3 := rollTrader(t, "roll-r3f4-d")
	if err := ntwire.WriteFrame(w3.conn, ntwire.FrameHeartbeat, ntwire.HeartbeatPayload{BuildID: ntwire.MinAddonBuildContractRoll}); err != nil {
		t.Fatal(err)
	}
	parityWaitFor(t, "far side proven", func() bool { return w3.srv.FarSideBuildID() == ntwire.MinAddonBuildContractRoll })
	at3.checkContractMismatch(t0)
	at3.checkContractMismatch(t0.Add(time.Minute))
	flush()
	if n := countContaining(rec.all(), "Contract unknown"); n != 0 {
		t.Fatalf("unknown inside the grace (a boot before the first ACK): no push, got %d", n)
	}
	at3.checkContractMismatch(t0.Add(contractMismatchGrace + time.Second))
	at3.checkContractMismatch(t0.Add(contractMismatchGrace + time.Minute))
	flush()
	if n := countContaining(rec.all(), "Contract unknown"); n != 1 {
		t.Fatalf("F4: a sustained unknown must push ONCE, got %d: %q", n, rec.all())
	}

	// fallback_window (an older AddOn, inside the date window): ONE push.
	at4, w4 := rollTrader(t, "roll-r3f4-e")
	writeAckFrom(t, w4, "MNQ 12-26", false)
	in := rollCT(t, "2026-12-11 09:00") // 12-18 expiry minus 8 = 12-10
	at4.checkContractMismatch(in)
	at4.checkContractMismatch(in.Add(time.Hour))
	flush()
	if n := countContaining(rec.all(), "date fallback"); n != 1 {
		t.Fatalf("F4: fallback_window must push ONCE, got %d: %q", n, rec.all())
	}
}
