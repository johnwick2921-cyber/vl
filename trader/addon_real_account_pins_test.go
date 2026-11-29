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
		"realAuth.CheckEntry(submitAccount.Name, qty, sl, AccountIsFlat(submitAccount))")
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
		"REAL account holds no position") // reduce-only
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
