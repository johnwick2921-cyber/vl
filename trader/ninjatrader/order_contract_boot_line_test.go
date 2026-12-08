package ninjatrader

import (
	"strings"
	"testing"
	"time"

	ntwire "vl/provider/ninjatrader"
)

// CONTRACT ROLL (fix/contract-roll-1207) — the orders-vs-bars boot line, driven
// through orderContractBootLineFor (the production call in the rehydrate) on a
// real server fed through its own recorders. Every field READ; n/a when not
// received; match only ever yes/no when BOTH sides were received.
func TestOrderContractBootLineReadsBothSides(t *testing.T) {
	s := ntwire.NewTCPServer(nil)
	now := time.UnixMilli(1797141600000) // 2026-12-13 00:00 CST
	line := orderContractBootLineFor(s, "MNQ", now)
	for _, want := range []string{"bars=n/a (no subscribed ACK yet)", "orders=n/a (no AddOn contract report yet)", "match=n/a", "next roll=n/a", "addon=n/a", "reports from " + ntwire.MinAddonBuildContractRoll} {
		if !strings.Contains(line, want) {
			t.Fatalf("cold boot line lacks %q: %s", want, line)
		}
	}
	s.ObserveContractForTest("MNQ", "MNQ 12-26", now)
	s.NoteOrderContractForTest(ntwire.ContractReport{Symbol: "MNQ", FrontMonth: "MNQ 12-26", BarsContract: "MNQ 12-26", NextContract: "MNQ 03-27",
		NextRollAtMs: 1797228000000, NextRollDate: "2026-12-14"}, "heartbeat", now.Add(-10*time.Second))
	line = orderContractBootLineFor(s, "MNQ", now)
	for _, want := range []string{"bars=MNQ 12-26", "orders=MNQ 12-26 (NT8 front month; heartbeat 10s ago)", "match=yes", "next roll=MNQ 03-27 from 2026-12-14 (2026-12-14 00:00 CT, NT8 rollover table)"} {
		if !strings.Contains(line, want) {
			t.Fatalf("boot line lacks %q: %s", want, line)
		}
	}
	s.NoteOrderContractForTest(ntwire.ContractReport{Symbol: "MNQ", FrontMonth: "MNQ 03-27", BarsContract: "MNQ 12-26"}, "heartbeat", now)
	line = orderContractBootLineFor(s, "MNQ", now)
	if !strings.Contains(line, "orders=MNQ 03-27") || !strings.Contains(line, "match=no — NEW ENTRIES REFUSED") || !strings.Contains(line, "next roll=n/a") {
		t.Fatalf("mismatch line: %s", line)
	}
}
