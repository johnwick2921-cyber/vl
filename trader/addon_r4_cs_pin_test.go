package trader

import (
	"os"
	"strings"
	"testing"
)

// ── AUDIT-FIX ROUND 4 (AddOn 2026-12-08-b) — source-shape pins for the NT8-only
// wiring around the pure rules the harnesses prove (bars harness K8/K9,
// contract-roll harness R/B/F rows).

func readBarsManagerSource(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("../ninjascript/VLBarsSubscriptionManager.cs")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func csBody(t *testing.T, src, sig, end string) string {
	t.Helper()
	if strings.Count(src, sig) != 1 {
		t.Fatalf("%q must be defined exactly once, found %d", sig, strings.Count(src, sig))
	}
	body := src[strings.Index(src, sig):]
	i := strings.Index(body, end)
	if i < 0 {
		t.Fatalf("cannot find the end of %q", sig)
	}
	return body[:i]
}

// G1: every (re)subscribe — the Go re-subscribe AND the rebuild behind a data
// reconnect, the stall watchdog and the fast guard — resolves through
// ResolveForSubscribe, which re-opens the ALREADY-named contract when Resolve's
// answer is the date-rule fallback (VLContractRoll.KeepNamedContract). Nothing
// else on these paths calls Resolve for the bars.
func TestR4G1ReconnectKeepsTheNamedContractOnTheFallback(t *testing.T) {
	src := readBarsManagerSource(t)
	rf := csBody(t, src, "private Instrument ResolveForSubscribe(string symbol, string named, out string how)", "\n        }\n")
	inOrder(t, "ResolveForSubscribe", rf, "VLInstrumentLookup.Resolve(symbol, logWarn, out how)",
		"if (!VLContractRoll.KeepNamedContract(named, how)) return instrument;", "VLInstrumentLookup.ResolveNamed(named, logWarn)", "return kept;")
	hb := csBody(t, src, "public void HandleBarsSubscribe(Dictionary<string, object> payload)", "\n        }\n")
	inOrder(t, "HandleBarsSubscribe", hb, "ResolveForSubscribe(symbol, SubscribedContract(symbol), out how)")
	rc := csBody(t, src, "public void OnConnectionReconnected()", "\n        }\n")
	inOrder(t, "OnConnectionReconnected", rc, `ResolveForSubscribe(entry.Symbol, entry.Contract ?? "", out how)`)
	for what, body := range map[string]string{"HandleBarsSubscribe": hb, "OnConnectionReconnected": rc} {
		if strings.Contains(body, "VLInstrumentLookup.Resolve(") {
			t.Fatalf("G1: %s resolves the bars through VLInstrumentLookup.Resolve directly — the date-rule fallback would move them", what)
		}
	}
}

// G3: the subscribed ACK goes out BEFORE the symbol's Subscribe/Request calls on
// both paths, and never under subsLock (frames are not sent under the lock).
func TestR4G3SubscribedAckPrecedesTheRequests(t *testing.T) {
	src := readBarsManagerSource(t)
	hb := csBody(t, src, "public void HandleBarsSubscribe(Dictionary<string, object> payload)", "\n        }\n")
	inOrder(t, "HandleBarsSubscribe", hb, "SendSubscribedAck(symbol, instrument, how);", "foreach (var tf in timeframes)", "Subscribe(symbol, tf, barsBack, instrument);")
	rc := csBody(t, src, "public void OnConnectionReconnected()", "\n        }\n")
	inOrder(t, "OnConnectionReconnected", rc, "lock (subsLock)", "DisposeEntry(entry);", "acks.Add(", "plan.Add(",
		"foreach (var a in acks)", "SendSubscribedAck(a.Key, a.Value.Key, a.Value.Value);", "Subscribe(entry.Symbol, entry.Timeframe, DEFAULT_BARS_BACK, item.Value, rolled ? 0L : entry.LastEmittedTimeUtcMs);")
	// the ACK loop runs after the lock block closes
	lockAt := strings.Index(rc, "lock (subsLock)\n")
	ackAt := strings.Index(rc, "\n            foreach (var a in acks)\n")
	if lockAt < 0 || ackAt < lockAt || strings.Index(rc, "SendSubscribedAck(") < ackAt {
		t.Fatal("G3: the rebuild's phase 1 must hold subsLock and the ACK loop must follow it")
	}
	phase1 := rc[lockAt:ackAt]
	if strings.Count(phase1, "{") != strings.Count(phase1, "}") {
		t.Fatal("G3: SendSubscribedAck must not run inside the subsLock block (frames are never sent under the lock)")
	}
}

// G2: after an AddOn/NT8 restart only the ACTIVE account had OnOrderUpdate
// hooked, so a restored TP/stop that filled on another account sent no
// position_close receipt. ModifyRestoredBracket hooks the account it changes
// BEFORE the Change, and every connect (and the AddOn's start) hooks every
// account holding a live VL-named exit order (VLBracketRecovery.IsVLExitOrderName,
// harness F rows).
func TestR4G2RestoredBracketAccountsAreHooked(t *testing.T) {
	rb := csHandlerBody(t, "private void ModifyRestoredBracket(Dictionary<string, object> p, string signalId, int leg, double newSl, double newTp)", "\n        }\n\n")
	inOrder(t, "ModifyRestoredBracket", rb, "VLBracketRecovery.SelectRestoredLegOrders(", "SubscribeOrderUpdate(ba);", "ba.Change(all.ToArray());")
	hk := csHandlerBody(t, "private void SubscribeOrderUpdatesForLiveVLOrders()", "\n        }\n\n")
	inOrder(t, "SubscribeOrderUpdatesForLiveVLOrders", hk, "lock (Account.All)", "foreach (var a in Account.All)", "lock (a.Orders)",
		"IsLiveAtExchange(o.OrderState) && VLBracketRecovery.IsVLExitOrderName(o.Name)", "foreach (var a in hook) SubscribeOrderUpdate(a);")
	src := readSplitAddonSource(t)
	// on every Go connect, beside the all-account snapshots ...
	inOrder(t, "connect", src, "SendAllOpenPositions();\n                    // audit-fix R4 G2", "SubscribeOrderUpdatesForLiveVLOrders();", `SendAllOrderSnapshots("connect");`, "RunReadLoop(ct);")
	// ... and at the AddOn's start, after the active account's hook
	inOrder(t, "State.Active", src, "SubscribeOrderUpdate(account);   // PHASE 3: dedup'd OrderUpdate subscription", "SubscribeOrderUpdatesForLiveVLOrders();", "barsManager = new VLBarsSubscriptionManager(")
}

// G5: every bracket-exit receipt carries the order's own quantity and the leg's
// cumulative exit fills across ALL its own -slN/-tpN orders (the pure
// VLBracketRecovery.LegFilledQty, harness F rows), read from the account's book
// at the Filled event; a failed read omits the field (Go keeps the per-receipt rule).
func TestR4G5ReceiptCarriesTheLegsCumulativeFills(t *testing.T) {
	src := readSplitAddonSource(t)
	inOrder(t, "OnOrderUpdate exit receipt", src, "if (e.OrderState == OrderState.Filled)", `string positionSide = (action == OrderAction.BuyToCover) ? "short" : "long";`,
		"Account la = e.Order.Account;", "lock (la.Orders)", `o.Name.StartsWith(signalId + "-", StringComparison.Ordinal)`,
		"legRows.Add(new VLLegFill(orderName, e.Filled));", "legFilled = VLBracketRecovery.LegFilledQty(legRows, orderName);",
		"legFilled = 0; // absent", "e.Order.Quantity, legFilled);")
	pc := csHandlerBody(t, "private void SendPositionCloseFrame(string signalId, string symbol,", "\n        }\n")
	inOrder(t, "SendPositionCloseFrame", pc, "int orderQty = 0, int legFilledQty = 0)", `if (orderQty > 0) payload["order_qty"] = orderQty;`,
		`if (legFilledQty > 0) payload["leg_filled_qty"] = legFilledQty;`, `WriteEnvelope("position_close", payload);`)
}
