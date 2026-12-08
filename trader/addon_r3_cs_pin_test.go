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

// F2: modify_bracket with no in-memory bracket (an AddOn/NT8 restart) acts on the
// leg's own RESTORED orders via the pure VLBracketRecovery rule — it used to
// refuse outright ("no live bracket"), so a through-the-market BE leg exit after
// a restart never happened. The rule runs BEFORE the Change, on the named
// account's own book, behind the SIM/owner-confirmed guard.
func TestR3F2ModifyBracketRecoversRestoredOrders(t *testing.T) {
	mb := csHandlerBody(t, "private void HandleModifyBracket(Dictionary<string, object> p)", "\n        }\n\n")
	inOrder(t, "HandleModifyBracket", mb, "tracked = placedBrackets.TryGetValue(signalId, out pb);", "if (!tracked)", "ModifyRestoredBracket(p, signalId, leg, newSl, newTp);", "return;", "Account ba = pb.Account ?? account;")
	rb := csHandlerBody(t, "private void ModifyRestoredBracket(Dictionary<string, object> p, string signalId, int leg, double newSl, double newTp)", "\n        }\n\n")
	inOrder(t, "ModifyRestoredBracket", rb,
		`string named = GetString(p, "account");`,
		"FindAccountByName(named)",
		"if (!IsSimAccount(ba) && !(!string.IsNullOrEmpty(named) && realAuth.AllowsExit(ba.Name)))",
		"lock (ba.Orders)",
		`o.Name.StartsWith(signalId + "-", StringComparison.Ordinal)`,
		"VLBracketRecovery.SelectRestoredLegOrders(rows, signalId, leg, newSl > 0, newTp > 0, slIdx, tpIdx)",
		"if (why != null)",
		`SendAck("modify_bracket_error");`,
		"ba.Change(all.ToArray());",
		`SendAck("modify_bracket");`)
	if strings.Contains(rb, "Flatten(") || strings.Contains(rb, "Submit(") || strings.Contains(rb, "Cancel(") {
		t.Fatal("F2: the restored-bracket modify must only CHANGE the leg's own orders — never flatten, submit or cancel")
	}
}
