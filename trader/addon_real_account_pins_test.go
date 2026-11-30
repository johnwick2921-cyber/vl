// Real NT8 account (2026-11-29) — source pins on the AddOn guard sites. The C#
// cannot run here; these pins read the PRODUCTION VLTraderTCPClient.cs and
// check that each guard calls the real-account set the way the design says,
// and that the places that must stay SIM-only still are.
package trader

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

func realAddonSource(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(addonSourceDir + "/VLTraderTCPClient.cs")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// csMethodBody returns the body of `private void <name>(` (brace-matched).
func csMethodBody(t *testing.T, src, name string) string {
	t.Helper()
	re := regexp.MustCompile(`(?m)^\s*private\s+(?:static\s+)?\w+\s+` + regexp.QuoteMeta(name) + `\s*\(`)
	loc := re.FindStringIndex(src)
	if loc == nil {
		t.Fatalf("method %s not found in VLTraderTCPClient.cs", name)
	}
	i := strings.Index(src[loc[1]:], "{")
	if i < 0 {
		t.Fatalf("method %s has no body", name)
	}
	start := loc[1] + i
	depth := 0
	for j := start; j < len(src); j++ {
		switch src[j] {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return src[start : j+1]
			}
		}
	}
	t.Fatalf("method %s body not closed", name)
	return ""
}

func mustContain(t *testing.T, where, body string, wants ...string) {
	t.Helper()
	for _, w := range wants {
		if !strings.Contains(body, w) {
			t.Errorf("%s must contain %q", where, w)
		}
	}
}

func TestAddonRealAccountDispatchAndAck(t *testing.T) {
	src := realAddonSource(t)
	frame := csMethodBody(t, src, "HandleFrame")
	mustContain(t, "HandleFrame", frame, `type == "real_account_auth"`, `HandleRealAccountAuth(payload)`)
	h := csMethodBody(t, src, "HandleRealAccountAuth")
	mustContain(t, "HandleRealAccountAuth", h,
		"VLRealAccountAuth.TryParse(", "realAuth.Replace(", `"real_account_auth_ack"`,
		"SubscribePositionUpdatesAllSim()", "SendAllOpenPositions()", "SendAllAccountBalances()")
	if !strings.Contains(src, "private readonly VLRealAccountAuth realAuth = new VLRealAccountAuth();") {
		t.Error("the AddOn must hold ONE realAuth set, created empty (fail closed after a restart)")
	}
}

func TestAddonRealAccountEntryGuards(t *testing.T) {
	sig := csMethodBody(t, realAddonSource(t), "HandleSignal")
	// ~1156: the ACTIVE account stays SIM-only — a non-SIM order must NAME its
	// account; it is never inferred from the active account.
	if !regexp.MustCompile(`if \(!IsSimAccount\(account\)\)\s*\{`).MatchString(sig) {
		t.Error("the active-account guard must stay `if (!IsSimAccount(account))` (SIM-only)")
	}
	// ~1193: the NAMED target may be the confirmed real account.
	mustContain(t, "HandleSignal resolved guard", sig, "if (!IsSimAccount(resolved) && !realAuth.AllowsEntry(resolved.Name))")
	// ~1240: the final guard, and the second wall right after it.
	mustContain(t, "HandleSignal final guard", sig,
		"(IsSimAccount(submitAccount) || (resolved != null && realAuth.AllowsEntry(submitAccount.Name)))",
		"realAuth.CheckEntry(submitAccount.Name, qty, sl, AccountIsFlat(submitAccount), HasWorkingEntryOrder(submitAccount))")
	// The session-account check is still there, beside the real set.
	mustContain(t, "HandleSignal session check", sig, "if (!IsSessionAccount(submitAccount.Name))")
	if strings.Index(sig, "realAuth.CheckEntry(") > strings.Index(sig, "SubscribeOrderUpdate(submitAccount)") {
		t.Error("the second wall must run before the order lifecycle is hooked")
	}
}

func TestAddonRealAccountExitGuards(t *testing.T) {
	src := realAddonSource(t)
	cl := csMethodBody(t, src, "HandleClosePosition")
	mustContain(t, "HandleClosePosition", cl,
		`if (!IsSimAccount(closeTarget) && !(source == "payload" && realAuth.AllowsExit(closeTarget.Name)))`)
	ps := csMethodBody(t, src, "HandlePlaceProtectiveStop")
	mustContain(t, "HandlePlaceProtectiveStop", ps,
		"!(IsSimAccount(ba) || (resolved != null && realAuth.AllowsExit(ba.Name)))",
		"|| !IsSessionAccount(ba.Name)",
		"VLRealAccountAuth.CheckProtectiveStop(") // reduce-only (side + qty)
	// Cancels, moves and bracket modifies carry no SIM gate today — exits are
	// never blocked, so none may gain one.
	for _, m := range []string{"HandleCancelOrder", "HandleMoveStop", "HandleModifyBracket"} {
		if strings.Contains(csMethodBody(t, src, m), "IsSimAccount(") {
			t.Errorf("%s must not gain a SIM gate (exits are never blocked)", m)
		}
	}
}

func TestAddonRealAccountStreamsAndSelect(t *testing.T) {
	src := realAddonSource(t)
	for _, m := range []string{"SubscribePositionUpdatesAllSim", "SendAllAccountBalances", "SendAllOpenPositions", "SendAllOrderSnapshots"} {
		mustContain(t, m, csMethodBody(t, src, m), "realAuth.Contains(a.Name)")
	}
	// account_select (the shared active account) stays SIM-only.
	if strings.Contains(csMethodBody(t, src, "HandleAccountSelect"), "realAuth") {
		t.Error("HandleAccountSelect must stay SIM-only")
	}
}

// P2-1 (review 2026-11-29): each new TCP connection resets ONLY the real-set
// seq floor (a restarted bot starts its own seq), BEFORE the hello — so the
// restarted bot's first real_account_auth (incl. a Stop) is accepted. The map
// itself is not cleared there (retained exit rights survive).
func TestAddonRealAccountSeqFloorResetPerConnection(t *testing.T) {
	loop := csMethodBody(t, realAddonSource(t), "RunConnectionLoop")
	i := strings.Index(loop, "realAuth.ResetSeqFloor();")
	if i < 0 {
		t.Fatal("RunConnectionLoop must call realAuth.ResetSeqFloor() on each new connection")
	}
	if h := strings.Index(loop, "SendHello();"); h < 0 || i > h {
		t.Error("the seq floor must be reset BEFORE the hello (Go sends real_account_auth right after accept)")
	}
	if strings.Contains(loop, "realAuth.Replace(") || strings.Contains(loop, "new VLRealAccountAuth(") {
		t.Error("a new connection must not clear the real set (retained exit rights survive)")
	}
}

// P2-2 (review 2026-11-29): when an account loses its entry right (Stop,
// exits_only, revoke), the AddOn cancels that account's RESTING entries at
// once — entries only: the bracket bookkeeping is never touched (a fill that
// races the cancel still gets its protective bracket).
func TestAddonRealAccountCancelsRestingEntriesWhenEntriesOff(t *testing.T) {
	src := realAddonSource(t)
	h := csMethodBody(t, src, "HandleRealAccountAuth")
	r, c := strings.Index(h, "realAuth.Replace("), strings.Index(h, "CancelRestingRealEntriesWithoutEntryRight()")
	if c < 0 || r < 0 || c < r {
		t.Fatal("HandleRealAccountAuth must call CancelRestingRealEntriesWithoutEntryRight() after the set is replaced")
	}
	body := csMethodBody(t, src, "CancelRestingRealEntriesWithoutEntryRight")
	mustContain(t, "CancelRestingRealEntriesWithoutEntryRight", body,
		"workingEntries", "realAuth.ShouldCancelRestingEntry(", "IsSimAccount(", ".Cancel(new[]")
	for _, banned := range []string{"placedBrackets", "pendingBrackets", "SlOrder", "TpOrder"} {
		if strings.Contains(body, banned) {
			t.Errorf("the resting-entry cancel must not touch %s (exits/brackets are never cancelled)", banned)
		}
	}
}

// P2-3 (review 2026-11-29): the real-account protective stop is reduce-only by
// QTY too: held qty from NT8, working stop qty on that account/instrument,
// judged by the pure VLRealAccountAuth.CheckProtectiveStop.
func TestAddonRealAccountProtectiveStopReduceOnlyQty(t *testing.T) {
	src := realAddonSource(t)
	ps := csMethodBody(t, src, "HandlePlaceProtectiveStop")
	mustContain(t, "HandlePlaceProtectiveStop", ps,
		"VLRealAccountAuth.CheckProtectiveStop(qty, ", "WorkingStopExitQty(ba, instrument, exitSide")
	w := csMethodBody(t, src, "WorkingStopExitQty")
	mustContain(t, "WorkingStopExitQty", w, "OrderType.StopMarket", "OrderType.StopLimit", "IsTerminalOrderState(")
}

// Final review P2-2 (2026-11-29): after an NT8/AddOn restart workingEntries
// is EMPTY, so a real resting entry could not be withdrawn: the cancel walked
// only the map and the cancel report looked in the active (SIM) account. Both
// the cancel_order handler and the lost-entry-right sweep now fall back to the
// account's own Orders — a non-terminal ENTRY whose Name is the signal id
// (never a bracket/exit name), judged by the pure, harness-pinned
// VLRealAccountAuth helpers — and the report is sent for the order's own
// account. SIM keeps its old path (the fallback is for non-SIM accounts only).
func TestAddonRealAccountCancelFallsBackToTheAccountOrders(t *testing.T) {
	src := realAddonSource(t)
	h := csMethodBody(t, src, "HandleCancelOrder")
	w, f := strings.Index(h, "workingEntries.TryGetValue(signalId, out working)"), strings.Index(h, "FindRestingRealEntryForCancel(")
	if w < 0 || f < 0 || f < w {
		t.Fatal("HandleCancelOrder must fall back to FindRestingRealEntryForCancel(...) after the workingEntries lookup")
	}
	mustContain(t, "HandleCancelOrder", h, `GetString(p, "account")`, "SendCancelReport(signalId, ")
	fb := csMethodBody(t, src, "FindRestingRealEntryForCancel")
	mustContain(t, "FindRestingRealEntryForCancel", fb,
		"VLRealAccountAuth.IsEntryOrderToCancel(", ".Orders", "IsSimAccount(", "realAuth.Names()", "IsTerminalOrderState(", "IsEntryAction(")
	sweep := csMethodBody(t, src, "CancelRestingRealEntriesWithoutEntryRight")
	mustContain(t, "CancelRestingRealEntriesWithoutEntryRight", sweep,
		"workingEntries", "Account.All", "VLRealAccountAuth.IsRestingBotEntry(", "realAuth.ShouldCancelRestingEntry(")
	rep := csMethodBody(t, src, "SendCancelReport")
	if !regexp.MustCompile(`private void SendCancelReport\(string signalId, Account `).MatchString(src) {
		t.Error("SendCancelReport must take the order's own account")
	}
	mustContain(t, "SendCancelReport", rep, "acct.Orders")
	// The working-entry check behind the second wall (P3-2).
	wk := csMethodBody(t, src, "HasWorkingEntryOrder")
	mustContain(t, "HasWorkingEntryOrder", wk, "VLRealAccountAuth.IsWorkingEntryOrder(", ".Orders", "IsTerminalOrderState(")
}
