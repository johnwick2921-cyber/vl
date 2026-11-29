package ninjatrader

import (
	"go/ast"
	"go/parser"
	"go/token"
	"strings"
	"testing"
	"time"

	ntwire "vl/provider/ninjatrader"
)

// The caller table, pinned on the production source: each ORDER function
// calls exactly its real-account gate, and nothing on an order path calls the
// SIM-only isAccountTradeable directly any more (only the gate itself and the
// exported read-only IsAccountTradeable may).
func TestRealAccountCallerTablePinned(t *testing.T) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "tcp_trader.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	calls := map[string]map[string]int{}
	for _, d := range f.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		m := map[string]int{}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			if ce, ok := n.(*ast.CallExpr); ok {
				if se, ok := ce.Fun.(*ast.SelectorExpr); ok {
					m[se.Sel.Name]++
				}
			}
			return true
		})
		calls[fn.Name.Name] = m
	}
	want := map[string]string{
		"placeEntryWith":        "entryAccountOK",
		"placeLimitEntry":       "entryAccountOK",
		"placeStopEntry":        "entryAccountOK",
		"PlaceProtectiveStopIf": "exitAccountOK",
	}
	for fn, gate := range want {
		m, ok := calls[fn]
		if !ok {
			t.Fatalf("%s not found in tcp_trader.go", fn)
		}
		if m[gate] != 1 {
			t.Errorf("%s must call %s exactly once, calls %d", fn, gate, m[gate])
		}
		other := "exitAccountOK"
		if gate == "exitAccountOK" {
			other = "entryAccountOK"
		}
		if m[other] != 0 {
			t.Errorf("%s must not call %s", fn, other)
		}
	}
	for fn, m := range calls {
		if m["isAccountTradeable"] > 0 && fn != "IsAccountTradeable" {
			t.Errorf("%s calls the SIM-only isAccountTradeable directly — order paths go through entryAccountOK/exitAccountOK", fn)
		}
	}
}

// The production send path: OpenWithBracket on a confirmed real account with
// every condition met gets PAST the account gate; with the kill switch off it
// is refused at the gate, named, before anything is written.
func TestRealAccountOpenWithBracketGoesThroughTheGate(t *testing.T) {
	f := newRealGateFixture(t)
	var sunk []string
	f.tr.SetRealRefusalSink(func(acct, what, reason string) { sunk = append(sunk, reason) })
	_, err := f.tr.OpenWithBracket("MNQ", "long", 1, 29000, 29100)
	if err != nil && (strings.Contains(err.Error(), "[guard=real_account]") || strings.Contains(err.Error(), "not tradeable")) {
		t.Fatalf("every condition met — the account gate must pass, got %v", err)
	}
	t.Setenv("VL_REAL_ACCOUNTS", "off")
	_, err = f.tr.OpenWithBracket("MNQ", "long", 1, 29000, 29100)
	if err == nil || !strings.Contains(err.Error(), "[guard=real_account]") || !strings.Contains(err.Error(), "VL_REAL_ACCOUNTS") {
		t.Fatalf("kill switch off must refuse at the gate, got %v", err)
	}
	if len(sunk) != 1 {
		t.Fatalf("the refusal must reach the owner once, got %v", sunk)
	}
	if _, err := f.tr.PlaceLimitEntry("MNQ", "long", 1, 29000, 28990, 29100); err == nil || !strings.Contains(err.Error(), "[guard=real_account]") {
		t.Fatalf("armed limit entry must be refused at the gate, got %v", err)
	}
}

// NT8 restarted mid-position: the AddOn lost its in-memory brackets and its
// real-account set; the bot's rescue path is PlaceProtectiveStopIf. With the
// kill switch OFF, the ack retired by the reconnect and entries stopped, the
// rescue stop for the still-open real position must pass the account gate.
func TestRealAccountRescueStopAfterNT8RestartPassesTheGate(t *testing.T) {
	f := newRealGateFixture(t)
	f.srv.SeedPositionsForTestAt("LTE1", []ntwire.OpenPosition{{Symbol: "MNQ", Side: "long", Quantity: 1, AvgPrice: 29000}}, time.Now())
	t.Setenv("VL_REAL_ACCOUNTS", "off")
	_ = f.srv.SetRealAccountAuthFor("t1", &ntwire.RealAccountAuthEntry{Account: "LTE1", Entries: false, MaxQty: 1}) // seq moved, ack retired
	if f.srv.RealAccountAuthAcked() {
		t.Fatal("fixture: the ack must be retired")
	}
	err := f.tr.PlaceProtectiveStopIf("MNQ", "long", 1, 28980, "rescue-1", "nt8 restart", nil)
	if err != nil && (strings.Contains(err.Error(), "[guard=real_account]") || strings.Contains(err.Error(), "not tradeable")) {
		t.Fatalf("the rescue stop on a held real position must pass the account gate, got %v", err)
	}
	// And once NT8 reports the account flat, no standalone stop goes out.
	f.srv.SeedPositionsForTestAt("LTE1", []ntwire.OpenPosition{}, time.Now())
	if err := f.tr.PlaceProtectiveStopIf("MNQ", "long", 1, 28980, "rescue-2", "nt8 restart", nil); err == nil || !strings.Contains(err.Error(), "[guard=real_account]") {
		t.Fatalf("a standalone stop on a FLAT real account must be refused, got %v", err)
	}
}
