package trader

import (
	"os"
	"strings"
	"testing"
)

// ── AUDIT-FIX ROUND 3 (AddOn 2026-12-08-a) — source-shape pins for the NT8-only
// wiring around the pure rules the harnesses prove (VLContractRoll.cs).

// F6: a FAILED positions read is null, and the close/stop callers hand that null
// to the refusing rule — never an empty list that reads as "nothing held".
func TestR3F6HeldPositionsReadFailureRefusesCloseAndStop(t *testing.T) {
	held := csHandlerBody(t, "private List<Position> HeldPositions(Account acct, string root)", "\n        }\n")
	inOrder(t, "HeldPositions", held, "catch (Exception ex)", "return null;")
	ci := csHandlerBody(t, "private List<Instrument> CloseInstruments(Account acct, string root, Instrument frontMonth, out string refusal)", "\n        }\n")
	inOrder(t, "CloseInstruments", ci, "var heldPos = HeldPositions(acct, root);", "if (heldPos != null)", "working = null;", "VLContractRoll.CloseContractsOrRefuse(held, working, front, out refusal)")
	src := readSplitAddonSource(t)
	inOrder(t, "place_protective_stop", src, "var heldPos = HeldPositions(ba, root);", "var heldRows = heldPos != null ? new List<VLHeldContract>() : null;",
		"VLContractRoll.ProtectiveStopContract(heldRows, side == \"LONG\", qty, front, out why)")
	if strings.Contains(src, "foreach (var pos in HeldPositions(") {
		t.Fatal("F6: a caller iterates HeldPositions(...) directly — a null (failed read) must be handled, not enumerated")
	}
}

// F3: the watchdog's rebuild trigger is RollTrigger (NT8's own table), and the
// subscribed ACK names its front_source.
func TestR3F3WatchdogRollsOnlyOnNT8Table(t *testing.T) {
	b, err := os.ReadFile("../ninjascript/VLBarsSubscriptionManager.cs")
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	body := src[strings.Index(src, "internal bool CheckFrontMonthRoll(long now)"):]
	body = body[:strings.Index(body, "\n        }\n")]
	inOrder(t, "CheckFrontMonthRoll", body, "VLInstrumentLookup.Resolve(kv.Key, null, out how)", "!VLContractRoll.FromNT8Table(how)", "continue;", "VLContractRoll.RollTrigger(kv.Value, front, how)", "OnConnectionReconnected();")
	if !strings.Contains(src, `["front_source"]      = how ?? "",`) {
		t.Fatal("F3: the subscribed ACK must carry front_source")
	}
}
