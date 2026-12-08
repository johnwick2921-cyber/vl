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
		{"Mon 12-14 10:30: table date passed, NT8 NOT switched yet (Sep: 10:26-13:14)", preRollFacts{Now: rollCT(t, "2026-12-14 10:30"), BarsContract: "MNQ 12-26", HaveOrder: true, Order: decFact(rollCT(t, "2026-12-14 10:29")), FarSideBuild: newBuild}, true, "pre_roll", ""},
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

	// NT8 switched AND the rebuild's ACK named March: entries resume by themselves.
	writeAck(t, w, "MNQ 03-27")
	writeReport(t, w, ntwire.ContractReport{Symbol: "MNQ", FrontMonth: "MNQ 03-27", BarsContract: "MNQ 03-27", NextContract: "MNQ 06-27", NextRollAtMs: far})
	if rec, err, past := runDecisionGate(at, "open_long", "contract_preroll:"); !past {
		t.Fatalf("bars and orders both on March: entries must resume (err=%v rec.Error=%q)", err, rec.Error)
	}
	h, ok := at.HealthContract(time.Now())
	if !ok || h.Bars != "MNQ 03-27" || h.Orders != "MNQ 03-27" || !h.Match || h.Gate != "open" || h.NextContract != "MNQ 06-27" || h.ReportSource != "heartbeat" {
		t.Fatalf("health contract = %+v", h)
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
