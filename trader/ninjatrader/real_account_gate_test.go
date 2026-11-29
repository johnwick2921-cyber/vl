package ninjatrader

import (
	"errors"
	"strings"
	"testing"
	"time"

	"vl/config"
	ntwire "vl/provider/ninjatrader"
)

// realGateFixture is a trader bound to the real account LTE1 with EVERY entry
// condition met; each table row then breaks exactly one.
type realGateFixture struct {
	srv *ntwire.TCPServer
	tr  *TCPTrader
}

func setAllowList(t *testing.T, v string) {
	t.Helper()
	t.Cleanup(config.Init) // runs AFTER t.Setenv restores the env (LIFO)
	t.Setenv("NT_ALLOWED_ACCOUNTS", v)
	config.Init()
}

func newRealGateFixture(t *testing.T) *realGateFixture {
	t.Helper()
	t.Setenv("VL_REAL_ACCOUNTS", "on")
	t.Setenv("VL_REAL_MAX_CONTRACTS", "")
	setAllowList(t, "Sim101,LTE1")
	srv := ntwire.NewTCPServer(nil)
	srv.SetAccountsList([]ntwire.AccountInfo{{Name: "Sim101", IsSim: true}, {Name: "LTE1", IsSim: false}, {Name: "LTE2", IsSim: false}}, "Sim101")
	if err := srv.SetRealAccountAuthFor("t1", &ntwire.RealAccountAuthEntry{Account: "LTE1", Entries: true, MaxQty: 1}); err != nil {
		t.Fatal(err)
	}
	srv.MarkRealAccountAuthAckedForTest()
	srv.SetFarSideBuildForTest(ntwire.MinAddonBuildRealAccount)
	srv.SeedPositionsForTestAt("LTE1", []ntwire.OpenPosition{}, time.Now())
	srv.SeedAccountBalanceForTest("LTE1", ntwire.AccountBalancePayload{Account: "LTE1"})
	tr := NewTCPTrader(srv, "MNQ", "LTE1")
	tr.traderID = "t1"
	tr.SetRealEntryPolicy(func(qty float64) error { return nil })
	return &realGateFixture{srv: srv, tr: tr}
}

func TestRealAccountEntryGateTable(t *testing.T) {
	cases := []struct {
		name  string
		break_ func(t *testing.T, f *realGateFixture)
		qty   float64
		want  string // "" = allowed
	}{
		{"all conditions met", func(*testing.T, *realGateFixture) {}, 1, ""},
		{"kill switch unset (ships OFF)", func(t *testing.T, f *realGateFixture) { t.Setenv("VL_REAL_ACCOUNTS", "") }, 1, "VL_REAL_ACCOUNTS"},
		{"kill switch off", func(t *testing.T, f *realGateFixture) { t.Setenv("VL_REAL_ACCOUNTS", "off") }, 1, "VL_REAL_ACCOUNTS"},
		{"no confirmation for the account", func(t *testing.T, f *realGateFixture) { _ = f.srv.SetRealAccountAuthFor("t1", nil) }, 1, "not tradeable"},
		{"confirmed for ANOTHER trader", func(t *testing.T, f *realGateFixture) { f.tr.traderID = "t2" }, 1, "another trader"},
		{"trader id not set yet", func(t *testing.T, f *realGateFixture) { f.tr.traderID = "" }, 1, "another trader"},
		{"bound to a different real account", func(t *testing.T, f *realGateFixture) { f.tr.boundAccount = "LTE2" }, 1, "not tradeable"},
		{"entry for a confirmed account the trader is NOT bound to", func(t *testing.T, f *realGateFixture) { f.tr.boundAccount = "Sim101" }, 1, "@LTE1:not confirmed"},
		{"exits only", func(t *testing.T, f *realGateFixture) {
			_ = f.srv.SetRealAccountAuthFor("t1", &ntwire.RealAccountAuthEntry{Account: "LTE1", Entries: false, MaxQty: 1})
			f.srv.MarkRealAccountAuthAckedForTest()
		}, 1, "exits only"},
		{"allow-list unset (required for real)", func(t *testing.T, f *realGateFixture) { setAllowList(t, "") }, 1, "NT_ALLOWED_ACCOUNTS"},
		{"not on the allow-list", func(t *testing.T, f *realGateFixture) { setAllowList(t, "Sim101") }, 1, "NT_ALLOWED_ACCOUNTS"},
		{"AddOn has not acked the set", func(t *testing.T, f *realGateFixture) {
			_ = f.srv.SetRealAccountAuthFor("t1", &ntwire.RealAccountAuthEntry{Account: "LTE1", Entries: true, MaxQty: 1})
		}, 1, "acked"},
		{"AddOn build too old", func(t *testing.T, f *realGateFixture) { f.srv.SetFarSideBuildForTest("2026-10-22-d") }, 1, "build"},
		{"AddOn build unknown", func(t *testing.T, f *realGateFixture) { f.srv.SetFarSideBuildForTest("") }, 1, "build"},
		{"no positions frame", func(t *testing.T, f *realGateFixture) {
			f.tr.boundAccount = "LTE1"
			f.srv = ntwire.NewTCPServer(nil)
		}, 1, ""}, // replaced below with a dedicated server
		{"stale positions frame", func(t *testing.T, f *realGateFixture) {
			f.srv.SeedPositionsForTestAt("LTE1", []ntwire.OpenPosition{}, time.Now().Add(-10*time.Minute))
		}, 1, "fresh"},
		{"account not flat", func(t *testing.T, f *realGateFixture) {
			f.srv.SeedPositionsForTestAt("LTE1", []ntwire.OpenPosition{{Symbol: "MNQ", Quantity: 1, Side: "long"}}, time.Now())
		}, 1, "not flat"},
		{"qty over VL_REAL_MAX_CONTRACTS default 1", func(*testing.T, *realGateFixture) {}, 2, "VL_REAL_MAX_CONTRACTS"},
		{"qty over AddOn max_qty", func(t *testing.T, f *realGateFixture) {
			t.Setenv("VL_REAL_MAX_CONTRACTS", "5")
			_ = f.srv.SetRealAccountAuthFor("t1", &ntwire.RealAccountAuthEntry{Account: "LTE1", Entries: true, MaxQty: 1})
			f.srv.MarkRealAccountAuthAckedForTest()
		}, 2, "max_qty"},
		{"qty zero", func(*testing.T, *realGateFixture) {}, 0, "qty"},
		{"fractional qty", func(*testing.T, *realGateFixture) {}, 0.5, "qty"},
		{"no policy installed (fail closed)", func(t *testing.T, f *realGateFixture) { f.tr.SetRealEntryPolicy(nil) }, 1, "policy"},
		{"policy refuses (preconditions)", func(t *testing.T, f *realGateFixture) {
			f.tr.SetRealEntryPolicy(func(float64) error { return errors.New("daily loss limit not set") })
		}, 1, "daily loss limit not set"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if c.name == "no positions frame" {
				f := newRealGateFixture(t)
				srv := ntwire.NewTCPServer(nil)
				srv.SetAccountsList([]ntwire.AccountInfo{{Name: "LTE1", IsSim: false}}, "")
				_ = srv.SetRealAccountAuthFor("t1", &ntwire.RealAccountAuthEntry{Account: "LTE1", Entries: true, MaxQty: 1})
				srv.MarkRealAccountAuthAckedForTest()
				srv.SetFarSideBuildForTest(ntwire.MinAddonBuildRealAccount)
				f.tr.server = srv
				err := f.tr.entryAccountOK("LTE1", "test entry", 1)
				if err == nil || !strings.Contains(err.Error(), "positions") {
					t.Fatalf("no positions frame must refuse, got %v", err)
				}
				return
			}
			f := newRealGateFixture(t)
			var sunk []string
			f.tr.SetRealRefusalSink(func(acct, what, reason string) { sunk = append(sunk, acct+"|"+reason) })
			c.break_(t, f)
			acct := f.tr.boundAccount
			want := c.want
			if strings.HasPrefix(want, "@") { // "@ACCOUNT:want" — judge an account other than the bound one
				parts := strings.SplitN(want[1:], ":", 2)
				acct, want = parts[0], parts[1]
			}
			err := f.tr.entryAccountOK(acct, "test entry", c.qty)
			if want == "" {
				if err != nil {
					t.Fatalf("want allowed, got %v", err)
				}
				if len(sunk) != 0 {
					t.Fatalf("an allowed entry must not alert, got %v", sunk)
				}
				return
			}
			if err == nil {
				t.Fatalf("want refused (%s), got allowed", want)
			}
			if want == "not tradeable" {
				// never confirmed: the SIM-only refusal word for word, no owner alert
				if !strings.Contains(err.Error(), "is not tradeable (not on allow-list / not SIM)") || len(sunk) != 0 {
					t.Fatalf("unconfirmed non-SIM must keep the old refusal and not alert: %v sunk=%v", err, sunk)
				}
				return
			}
			if !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "[guard=real_account]") {
				t.Fatalf("refusal %q must name %q and the guard", err, want)
			}
			if len(sunk) != 1 {
				t.Fatalf("a real-entry refusal must reach the owner once, got %v", sunk)
			}
		})
	}
}

// SIM is unchanged: a SIM account passes with every real condition absent, and
// an unknown or non-SIM account with no confirmation keeps the old message.
func TestRealAccountEntryGateLeavesSIMUnchanged(t *testing.T) {
	t.Setenv("VL_REAL_ACCOUNTS", "")
	setAllowList(t, "")
	srv := ntwire.NewTCPServer(nil)
	srv.SetAccountsList([]ntwire.AccountInfo{{Name: "Sim101", IsSim: true}, {Name: "LTE1", IsSim: false}}, "Sim101")
	tr := NewTCPTrader(srv, "MNQ", "Sim101")
	if err := tr.entryAccountOK("Sim101", "e", 7); err != nil {
		t.Fatalf("SIM entry must pass as before: %v", err)
	}
	for _, name := range []string{"Nope", "LTE1"} {
		err := tr.entryAccountOK(name, "e", 1)
		if err == nil {
			t.Fatalf("%s must be refused", name)
		}
	}
	if err := tr.entryAccountOK("Nope", "e", 1); !strings.Contains(err.Error(), "is not tradeable (not on allow-list / not SIM)") {
		t.Fatalf("unknown account keeps the old message, got %v", err)
	}
	// The SIM-only predicate the installation gate and account list read is
	// never widened by a confirmation.
	_ = srv.SetRealAccountAuthFor("t1", &ntwire.RealAccountAuthEntry{Account: "LTE1", Entries: true, MaxQty: 1})
	if tr.IsAccountTradeable("LTE1") {
		t.Fatal("IsAccountTradeable must stay SIM-only")
	}
}

// Exits: the kill switch, the ack and the limits never block an exit. A
// protective stop on a real account needs a confirmation for THIS trader and a
// positions frame that shows the account NOT flat (it can never open one).
func TestRealAccountExitGate(t *testing.T) {
	f := newRealGateFixture(t)
	f.srv.SeedPositionsForTestAt("LTE1", []ntwire.OpenPosition{{Symbol: "MNQ", Quantity: 1, Side: "long"}}, time.Now().Add(-time.Hour))
	t.Setenv("VL_REAL_ACCOUNTS", "off")
	_ = f.srv.SetRealAccountAuthFor("t1", &ntwire.RealAccountAuthEntry{Account: "LTE1", Entries: false, MaxQty: 1}) // exits only, NOT acked
	f.srv.SetFarSideBuildForTest("2026-10-22-d")
	f.tr.SetRealEntryPolicy(nil)
	if err := f.tr.exitAccountOK("LTE1", "protective stop"); err != nil {
		t.Fatalf("an exit must never be blocked by the kill switch / ack / limits: %v", err)
	}
	f.srv.SeedPositionsForTestAt("LTE1", []ntwire.OpenPosition{}, time.Now())
	if err := f.tr.exitAccountOK("LTE1", "protective stop"); err == nil || !strings.Contains(err.Error(), "flat") {
		t.Fatalf("a protective stop on a FLAT real account could open a position — refuse, got %v", err)
	}
	f.srv.SeedPositionsForTestAt("LTE1", []ntwire.OpenPosition{{Symbol: "MNQ", Quantity: -1, Side: "short"}}, time.Now())
	f.tr.traderID = "t2"
	if err := f.tr.exitAccountOK("LTE1", "protective stop"); err == nil {
		t.Fatal("another trader's real account must be refused")
	}
	f.tr.traderID = "t1"
	_ = f.srv.SetRealAccountAuthFor("t1", nil)
	if err := f.tr.exitAccountOK("LTE1", "protective stop"); err == nil {
		t.Fatal("an unconfirmed real account must be refused")
	}
	// SIM unchanged.
	f.tr.boundAccount = "Sim101"
	if err := f.tr.exitAccountOK("Sim101", "protective stop"); err != nil {
		t.Fatalf("SIM protective stop must pass: %v", err)
	}
}

func TestRealMaxContractsDefaultsToOne(t *testing.T) {
	for v, want := range map[string]int{"": 1, "0": 1, "-3": 1, "abc": 1, "1": 1, "3": 3} {
		t.Setenv("VL_REAL_MAX_CONTRACTS", v)
		if got := RealMaxContracts(); got != want {
			t.Fatalf("VL_REAL_MAX_CONTRACTS=%q → %d, want %d", v, got, want)
		}
	}
	for v, want := range map[string]bool{"": false, "off": false, "ON": true, "on": true, "1": false, "true": false} {
		t.Setenv("VL_REAL_ACCOUNTS", v)
		if got := RealAccountsOn(); got != want {
			t.Fatalf("VL_REAL_ACCOUNTS=%q → %v, want %v (only the exact word on enables)", v, got, want)
		}
	}
}
