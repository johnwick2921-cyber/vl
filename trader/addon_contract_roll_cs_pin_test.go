package trader

import (
	"regexp"
	"strings"
	"testing"
)

// ── CONTRACT ROLL (AddOn 2026-12-07-a) — THE WIRING THAT ACTS ON THE CONTRACT ──
//
// Audit-fix review P3 (2026-12-08): the contractroll harness proves the PURE
// helper (VLContractRoll.cs) and the Go side proves the gate, but the AddOn code
// that hands the helper's answer to CreateOrder / Flatten was pinned only by file
// hashes. Deleting `instrument = heldIns;` would have shown up as a hash change,
// not as a behaviour failure. NT8-only code has no unit harness (it needs a live
// Account), so these SOURCE-SHAPE pins read the production .cs (like
// addon_close_routing_cs_pin_test.go) and assert ORDER as well as presence: the
// decision must stand between the lookup and the order it governs. Every pin was
// mutated RED once (audit-fix-1207/roll-r2/mutants/).

func csHandlerBody(t *testing.T, sig, endMarker string) string {
	t.Helper()
	src := readSplitAddonSource(t)
	if strings.Count(src, sig) != 1 {
		t.Fatalf("%q must be defined exactly once, found %d", sig, strings.Count(src, sig))
	}
	start := strings.Index(src, sig)
	end := strings.Index(src[start+len(sig):], endMarker)
	if end < 0 {
		t.Fatalf("cannot find the end of %q (%q)", sig, endMarker)
	}
	return src[start : start+len(sig)+end]
}

// inOrder asserts each needle occurs (once at least) and in the given order.
func inOrder(t *testing.T, what, body string, needles ...string) {
	t.Helper()
	at := 0
	for _, n := range needles {
		i := strings.Index(body[at:], n)
		if i < 0 {
			t.Fatalf("%s: %q missing (or out of order) after offset %d", what, n, at)
		}
		at += i + len(n)
	}
}

// ENTRY: the refusal is asked before the order is built, a refusal rejects and
// returns, and the order is built on the NAMED contract.
func TestAddonEntryAsksTheContractRefusalBeforeSubmit(t *testing.T) {
	body := csHandlerBody(t, "private void HandleSignal(Dictionary<string, object> p)", "\n        private void ")
	inOrder(t, "HandleSignal", body,
		`string frameContract = GetString(p, "contract") ?? "";`,
		`string barsContract = barsManager != null ? barsManager.SubscribedContract(symbol) : "";`,
		`string rollRefusal = VLContractRoll.EntryRefusal(frameContract, frontMonth, barsContract);`,
		`if (rollRefusal != null)`,
		`SendFillFrame(signalId, 0.0, side, qty, 0.0, "rejected", symbol: symbol);`,
		`return;`,
		`var named = VLInstrumentLookup.ResolveNamed(frameContract, LogWarn);`,
		`instrument = named;`,
		`var entryOrder = submitAccount.CreateOrder(`,
	)
	refuse := regexp.MustCompile(`(?s)if \(rollRefusal != null\)\s*\{[^}]*SendFillFrame\([^;]*"rejected"[^;]*;\s*return;\s*\}`)
	if !refuse.MatchString(body) {
		t.Fatal("a contract refusal must reject the entry and RETURN before any order is built")
	}
	if !regexp.MustCompile(`(?s)var entryOrder = submitAccount\.CreateOrder\(\s*instrument,`).MatchString(body) {
		t.Fatal("the entry order must be built on `instrument` (the named contract), not a fresh lookup")
	}
	// Nothing re-resolves the instrument between the named assignment and the order.
	tail := body[strings.Index(body, "instrument = named;"):strings.Index(body, "var entryOrder = submitAccount.CreateOrder(")]
	for _, banned := range []string{"instrument = VLInstrumentLookup.Resolve(", "instrument = Instrument.GetInstrument("} {
		if strings.Contains(tail, banned) {
			t.Errorf("the entry re-resolves the instrument after the contract check (%q)", banned)
		}
	}
}

// PROTECTIVE STOP: the stop goes on the HELD contract the helper names.
func TestAddonProtectiveStopGoesOnTheHeldContract(t *testing.T) {
	body := csHandlerBody(t, "private void HandlePlaceProtectiveStop(Dictionary<string, object> p)", "\n        private void ")
	inOrder(t, "HandlePlaceProtectiveStop", body,
		`var heldPos = HeldPositions(ba, root);`, // audit-fix R3 F6: a failed read is null, handed to the rule
		`foreach (var pos in heldPos ?? new List<Position>())`,
		`string target = VLContractRoll.ProtectiveStopContract(heldRows, side == "LONG", qty, front, out why);`,
		`if (string.IsNullOrEmpty(target))`,
		`SendAck("place_protective_stop_error");`,
		`if (heldByName.TryGetValue(target, out heldIns) && heldIns != null)`,
		`instrument = heldIns;`,
		`var slOrder = ba.CreateOrder(`,
	)
	if !regexp.MustCompile(`(?s)var slOrder = ba\.CreateOrder\(\s*instrument,`).MatchString(body) {
		t.Fatal("the protective stop must be built on `instrument` (the held contract)")
	}
}

// CLOSE: the instruments come from CloseInstruments (held, then working, then
// front) and feed BOTH the limit exit and the market Flatten.
func TestAddonCloseActsOnTheHeldContracts(t *testing.T) {
	body := closeHandlerBody(t)
	inOrder(t, "HandleClosePosition", body,
		`List<Instrument> closeInstruments = CloseInstruments(closeTarget, root, instrument, out closeRefusal);`, // audit-fix R3 F6
		`if (closeInstruments.Count == 0)`,
		`Instrument limitInstrument = closeInstruments.Count == 1 ? closeInstruments[0] : null;`,
		`instrument = closeInstruments[0];`,
		`if (limitPrice > 0 && limitInstrument != null)`,
		`var limitOrder = closeTarget.CreateOrder(`,
		`closeTarget.Flatten(closeInstruments.ToArray());`,
	)
	if !regexp.MustCompile(`(?s)var limitOrder = closeTarget\.CreateOrder\(\s*instrument,`).MatchString(body) {
		t.Fatal("the limit exit must be built on `instrument` (= the single held contract)")
	}
	fn := csHandlerBody(t, "private List<Instrument> CloseInstruments(Account acct, string root, Instrument frontMonth, out string refusal)", "\n        private ")
	if !strings.Contains(fn, "VLContractRoll.CloseContractsOrRefuse(held, working, front, out refusal)") {
		t.Fatal("CloseInstruments must ask VLContractRoll.CloseContractsOrRefuse(held, working, front, out refusal) (audit-fix R3 F6)")
	}
}
