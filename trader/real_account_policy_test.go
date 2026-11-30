package trader

import (
	"go/ast"
	"strings"
	"testing"

	ntwire "vl/provider/ninjatrader"
	"vl/store"
)

// realPolicyCfg is a strategy that satisfies every real-entry precondition for
// an AI/planner trader; each row breaks exactly one.
func realPolicyCfg() *store.StrategyConfig {
	cfg := &store.StrategyConfig{}
	cfg.RiskControl.GuardrailsEnabled = bp(true)
	cfg.RiskControl.DailyLossEnabled = bp(true)
	cfg.RiskControl.DailyLossLimitUSD = 150
	cfg.RiskControl.MaxContractsPerOrder = 1
	return cfg
}

func TestRealEntryPolicyTable(t *testing.T) {
	flatBal := ntwire.AccountBalancePayload{Account: "LTE1", RealizedPnL: -40, UnrealizedPnL: 0}
	cases := []struct {
		name    string
		mut     func(c *store.StrategyConfig)
		mentor  bool
		pep     bool
		bal     *ntwire.AccountBalancePayload
		qty     float64
		wantErr string // "" = allowed
	}{
		{"AI: all set", func(*store.StrategyConfig) {}, false, false, &flatBal, 1, ""},
		{"no strategy", nil, false, false, &flatBal, 1, "no strategy"},
		{"guardrails master off (daily loss would be inert)", func(c *store.StrategyConfig) { c.RiskControl.GuardrailsEnabled = nil }, false, false, &flatBal, 1, "guardrails_enabled"},
		{"guardrails master false", func(c *store.StrategyConfig) { c.RiskControl.GuardrailsEnabled = bp(false) }, false, false, &flatBal, 1, "guardrails_enabled"},
		{"daily loss switch absent", func(c *store.StrategyConfig) { c.RiskControl.DailyLossEnabled = nil }, false, false, &flatBal, 1, "daily_loss_enabled"},
		{"daily loss limit 0 (no env fallback)", func(c *store.StrategyConfig) { c.RiskControl.DailyLossLimitUSD = 0 }, false, false, &flatBal, 1, "daily_loss_limit_usd"},
		{"AI cap not set (the 2 default does not count)", func(c *store.StrategyConfig) { c.RiskControl.MaxContractsPerOrder = 0 }, false, false, &flatBal, 1, "max_contracts_per_order"},
		{"AI qty over the cap: refused, not resized", func(*store.StrategyConfig) {}, false, false, &flatBal, 2, "over"},
		{"mentor: cap not set (default 20 does not count)", func(c *store.StrategyConfig) { c.RiskControl.MaxContractsPerOrder = 5 }, true, false, &flatBal, 1, "mentor_max_contracts"},
		{"mentor: cap set", func(c *store.StrategyConfig) {
			c.RiskControl.MentorMaxContracts = 1
			c.RiskControl.MaxContractsPerOrder = 0
		}, true, false, &flatBal, 1, ""},
		{"mentor: over cap", func(c *store.StrategyConfig) { c.RiskControl.MentorMaxContracts = 1 }, true, false, &flatBal, 2, "over"},
		{"pep: contracts not set", func(c *store.StrategyConfig) { c.Pep = &store.PepConfig{} }, false, true, &flatBal, 1, "pep_contracts"},
		{"pep: contracts set", func(c *store.StrategyConfig) { c.Pep = &store.PepConfig{Contracts: ip(1)} }, false, true, &flatBal, 1, ""},
		{"no broker balance frame for the account", func(*store.StrategyConfig) {}, false, false, nil, 1, "balance"},
		{"broker truth already at the loss limit", func(*store.StrategyConfig) {}, false, false, &ntwire.AccountBalancePayload{RealizedPnL: -120, UnrealizedPnL: -30}, 1, "broker"},
		{"broker truth inside the limit", func(*store.StrategyConfig) {}, false, false, &ntwire.AccountBalancePayload{RealizedPnL: -120, UnrealizedPnL: -29}, 1, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var cfg *store.StrategyConfig
			if c.mut != nil {
				cfg = realPolicyCfg()
				c.mut(cfg)
			}
			var bal ntwire.AccountBalancePayload
			have := c.bal != nil
			if have {
				bal = *c.bal
			}
			err := realEntryPolicyCheck(cfg, c.mentor, c.pep, bal, have, 0, c.qty)
			if c.wantErr == "" {
				if err != nil {
					t.Fatalf("want allowed, got %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), c.wantErr) {
				t.Fatalf("want refusal naming %q, got %v", c.wantErr, err)
			}
		})
	}
}

// NewAutoTrader wires the real-account policy, refusal notice and the stored
// confirmation for every NT8 TCP trader, unconditionally (no policy = every
// real entry refused, so a missing wire would fail closed — but it must exist
// for the feature to work at all, and nothing else may install it).
func TestNewAutoTraderCallsWireRealAccountUnconditionally(t *testing.T) {
	var block *ast.IfStmt
	for _, st := range parseFuncBody(t, "auto_trader.go", "NewAutoTrader") {
		ifs, ok := st.(*ast.IfStmt)
		if !ok || ifs.Init == nil {
			continue
		}
		as, ok := ifs.Init.(*ast.AssignStmt)
		if !ok || len(as.Lhs) != 2 || len(as.Rhs) != 1 {
			continue
		}
		ta, ok := as.Rhs[0].(*ast.TypeAssertExpr)
		if !ok || !isSelector(ta.X, "at", "trader") {
			continue
		}
		if star, ok := ta.Type.(*ast.StarExpr); ok && isSelector(star.X, "ntTrader", "TCPTrader") {
			block = ifs
		}
	}
	if block == nil {
		t.Fatal("no TCPTrader block in NewAutoTrader")
	}
	for _, st := range block.Body.List {
		es, ok := st.(*ast.ExprStmt)
		if !ok {
			continue
		}
		if c, ok := es.X.(*ast.CallExpr); ok {
			if id, ok := c.Fun.(*ast.Ident); ok && id.Name == "wireRealAccount" && len(c.Args) == 2 {
				return
			}
		}
	}
	t.Fatal("NewAutoTrader must call wireRealAccount(at, nt) as a direct statement in the TCPTrader block")
}

// The three real-account alert kinds reach the owner's phone and are ops
// kinds (written even with no day plan).
func TestRealAccountAlertKindsArePushedOpsKinds(t *testing.T) {
	for _, k := range []string{alertKindRealRefused, alertKindRealOn, alertKindRealOff} {
		if !ownerPushKind("P0", k) || !isOpsAlertKind(k) {
			t.Fatalf("%s must be an owner-pushed ops kind", k)
		}
	}
}

// The stored confirmation becomes the server's set at construction, entries
// only when the row is confirmed AND the kill switch is on; a row for another
// account than the trader's binding authorises nothing.
func TestSeedRealAccountAuthFromStore(t *testing.T) {
	cases := []struct {
		state, rowAcct, bound, env string
		wantSet, wantEntries       bool
	}{
		{store.RealAccountConfirmed, "LTE1", "LTE1", "on", true, true},
		{store.RealAccountConfirmed, "LTE1", "LTE1", "", true, false},
		{store.RealAccountExitsOnly, "LTE1", "LTE1", "on", true, false},
		{store.RealAccountDone, "LTE1", "LTE1", "on", false, false},
		{store.RealAccountConfirmed, "LTE1", "Sim101", "on", false, false},
	}
	for i, c := range cases {
		t.Setenv("VL_REAL_ACCOUNTS", c.env)
		srv := ntwire.NewTCPServer(nil)
		row := &store.RealAccountAuth{TraderID: "t1", Account: c.rowAcct, State: c.state}
		applyRealAccountRow(srv, "t1", c.bound, row, func(string, ...any) {})
		e, ok := srv.RealAccountAuthFor(c.rowAcct)
		if ok != c.wantSet || e.Entries != c.wantEntries {
			t.Fatalf("case %d %+v: set=%v entries=%v", i, c, ok, e.Entries)
		}
		if ok && e.MaxQty != 1 {
			t.Fatalf("case %d: max_qty = %d, want VL_REAL_MAX_CONTRACTS default 1", i, e.MaxQty)
		}
	}
}

// The boot line ships OFF and names the stored bindings.
func TestRealAccountsBootLine(t *testing.T) {
	t.Setenv("VL_REAL_ACCOUNTS", "")
	t.Setenv("VL_REAL_MAX_CONTRACTS", "")
	if got := RealAccountsBootLine(nil); got != "real_accounts=off confirmed=[] exits_only=[] max_contracts=1" {
		t.Fatalf("boot line = %q", got)
	}
	st, err := store.New(t.TempDir() + "/b.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	_ = st.RealAccountAuth().Confirm("t1", "LTE1", "LTE1")
	_ = st.RealAccountAuth().Confirm("t2", "LTE2", "LTE2")
	_ = st.RealAccountAuth().SetState("t2", store.RealAccountExitsOnly)
	t.Setenv("VL_REAL_ACCOUNTS", "on")
	if got := RealAccountsBootLine(st); got != "real_accounts=on confirmed=[t1->LTE1] exits_only=[t2->LTE2] max_contracts=1" {
		t.Fatalf("boot line = %q", got)
	}
}

// One kind of refusal is one push per day: the numbers in a reason (a frame
// age, a size) do not make a new dedupe key.
func TestRealRefusalKeyIgnoresNumbers(t *testing.T) {
	a := realRefusalKey("the positions frame is not fresh (12s old, need ≤ 1m15s)")
	b := realRefusalKey("the positions frame is not fresh (80s old, need ≤ 1m15s)")
	if a != b || !strings.HasPrefix(a, "the positions frame is not fresh") {
		t.Fatalf("keys %q / %q", a, b)
	}
	if realRefusalKey("exits only — new entries are stopped for this real account") == realRefusalKey("real accounts are switched off (VL_REAL_ACCOUNTS is not \"on\")") {
		t.Fatal("different refusals must keep different keys")
	}
}
