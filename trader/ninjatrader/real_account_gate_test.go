package ninjatrader

import (
	"errors"
	"strings"
	"testing"
	"time"

	ntwire "vl/provider/ninjatrader"
)

// realGateFixture is a trader bound to the real account LTE1 with EVERY entry
// condition met; each table row then breaks exactly one.
type realGateFixture struct {
	srv *ntwire.TCPServer
	tr  *TCPTrader
}

// setAllowList states NT_ALLOWED_ACCOUNTS for the real-entry gate through its
// seam — never config.Init(), which rewrites process globals that other tests'
// background goroutines read (a -race failure on 288d3cd2c).
func setAllowList(t *testing.T, v string) {
	t.Helper()
	var list []string
	for _, a := range strings.Split(v, ",") {
		if a = strings.TrimSpace(a); a != "" {
			list = append(list, a)
		}
	}
	prev := realAllowedAccounts
	realAllowedAccounts = func() []string { return list }
	t.Cleanup(func() { realAllowedAccounts = prev })
}

func newRealGateFixture(t *testing.T) *realGateFixture {
	t.Helper()
	t.Setenv("VL_REAL_ACCOUNTS", "on")
	t.Setenv("VL_REAL_MAX_CONTRACTS", "")
	setAllowList(t, "Sim101,LTE1")
	// The calendar leg (release/combined-1130) is judged at a clock the test
	// controls: an ordinary Tuesday, so no row depends on the day the suite runs.
	setRealGateClock(t, realCalAt(t, 2026, 12, 1, 10, 0))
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
		name   string
		break_ func(t *testing.T, f *realGateFixture)
		qty    float64
		want   string // "" = allowed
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
	if err := f.tr.exitAccountOK("LTE1", "protective stop", "MNQ", "long", 1); err != nil {
		t.Fatalf("an exit must never be blocked by the kill switch / ack / limits: %v", err)
	}
	f.srv.SeedPositionsForTestAt("LTE1", []ntwire.OpenPosition{}, time.Now())
	if err := f.tr.exitAccountOK("LTE1", "protective stop", "MNQ", "long", 1); err == nil || !strings.Contains(err.Error(), "flat") {
		t.Fatalf("a protective stop on a FLAT real account could open a position — refuse, got %v", err)
	}
	f.srv.SeedPositionsForTestAt("LTE1", []ntwire.OpenPosition{{Symbol: "MNQ", Quantity: -1, Side: "short"}}, time.Now())
	f.tr.traderID = "t2"
	if err := f.tr.exitAccountOK("LTE1", "protective stop", "MNQ", "long", 1); err == nil {
		t.Fatal("another trader's real account must be refused")
	}
	f.tr.traderID = "t1"
	_ = f.srv.SetRealAccountAuthFor("t1", nil)
	if err := f.tr.exitAccountOK("LTE1", "protective stop", "MNQ", "long", 1); err == nil {
		t.Fatal("an unconfirmed real account must be refused")
	}
	// SIM unchanged.
	f.tr.boundAccount = "Sim101"
	if err := f.tr.exitAccountOK("Sim101", "protective stop", "MNQ", "long", 1); err != nil {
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
	// P3-1 (review 2026-11-29): STRICT — only the exact lowercase word "on"
	// (surrounding whitespace trimmed) enables real entries. "ON", "On", "1",
	// "true", "yes" and anything else stay OFF.
	for v, want := range map[string]bool{"": false, "off": false, "on": true, " on ": true, "on\n": true,
		"ON": false, "On": false, "oN": false, "1": false, "true": false, "yes": false, "o n": false} {
		t.Setenv("VL_REAL_ACCOUNTS", v)
		if got := RealAccountsOn(); got != want {
			t.Fatalf("VL_REAL_ACCOUNTS=%q → %v, want %v (only the exact lowercase word on enables)", v, got, want)
		}
	}
}

// P2-3 (review 2026-11-29): a standalone protective stop on a real account is
// REDUCE-ONLY in Go too — it needs a position on the SAME side and its qty may
// not exceed the held qty (a stop larger than the position would open the
// opposite side when it triggers). A needed stop (qty ≤ held) always passes.
func TestRealAccountExitGateReduceOnlyQty(t *testing.T) {
	f := newRealGateFixture(t)
	f.srv.SeedPositionsForTestAt("LTE1", []ntwire.OpenPosition{{Symbol: "MNQ", Quantity: 1, Side: "long"}}, time.Now())
	t.Setenv("VL_REAL_ACCOUNTS", "off") // never read for an exit
	if err := f.tr.exitAccountOK("LTE1", "protective stop", "MNQ", "long", 1); err != nil {
		t.Fatalf("a stop for the held qty must pass: %v", err)
	}
	if err := f.tr.exitAccountOK("LTE1", "protective stop", "MNQ", "long", 2); err == nil || !strings.Contains(err.Error(), "reduce-only") {
		t.Fatalf("qty 2 against 1 held would open a short when it triggers — refuse (reduce-only), got %v", err)
	}
	if err := f.tr.exitAccountOK("LTE1", "protective stop", "MNQ", "short", 1); err == nil || !strings.Contains(err.Error(), "reduce-only") {
		t.Fatalf("a SHORT-side stop against a LONG position would open a position — refuse, got %v", err)
	}
	if err := f.tr.exitAccountOK("LTE1", "protective stop", "MES", "long", 1); err == nil {
		t.Fatal("a stop for an instrument the account does not hold must be refused")
	}
	f.srv.SeedPositionsForTestAt("LTE1", []ntwire.OpenPosition{{Symbol: "MNQ", Quantity: -2, Side: "short"}}, time.Now())
	if err := f.tr.exitAccountOK("LTE1", "protective stop", "MNQ", "short", 2); err != nil {
		t.Fatalf("a stop for 2 against 2 held short must pass: %v", err)
	}
	if err := f.tr.exitAccountOK("LTE1", "protective stop", "mnq", "SHORT", 1); err != nil {
		t.Fatalf("case of symbol/side must not block a needed stop: %v", err)
	}
	if err := f.tr.exitAccountOK("LTE1", "protective stop", "MNQ", "short", 3); err == nil {
		t.Fatal("qty 3 against 2 held must be refused")
	}
}

// P2-4 (review 2026-11-29): the Update gate's "confirmed real account, flat,
// no working orders" needs FRESH evidence for both halves. A missing or stale
// positions frame, or a missing or stale order book, is NOT flat (fail
// closed); a working order on a flat position is NOT flat (reviewer R5).
func TestRealAccountFlatForUpdateNeedsFreshBooks(t *testing.T) {
	const maxAge = 60 * time.Second
	now := time.Now()
	fresh := func(f *realGateFixture) {
		f.srv.SeedPositionsForTestAt("LTE1", []ntwire.OpenPosition{}, now)
		f.srv.OrderSnapshots().PutAt(ntwire.OrderSnapshotPayload{Account: "LTE1", Orders: []ntwire.NT8Order{}}, now)
	}
	cases := []struct {
		name string
		mut  func(f *realGateFixture)
		ok   bool
		why  string
	}{
		{"flat, no working orders, both fresh", func(*realGateFixture) {}, true, ""},
		{"working order on a flat position (R5)", func(f *realGateFixture) {
			f.srv.OrderSnapshots().PutAt(ntwire.OrderSnapshotPayload{Account: "LTE1", Orders: []ntwire.NT8Order{
				{OrderID: "o1", Symbol: "MNQ", Name: "sig-1", Action: "buy", Type: "limit", LimitPrice: 29000, Quantity: 1, State: "Working"}}}, now)
		}, false, "working order"},
		{"no order book received", func(f *realGateFixture) {
			srv := ntwire.NewTCPServer(nil)
			_ = srv.SetRealAccountAuthFor("t1", &ntwire.RealAccountAuthEntry{Account: "LTE1", Entries: true, MaxQty: 1})
			srv.SeedPositionsForTestAt("LTE1", []ntwire.OpenPosition{}, now)
			f.tr.server = srv
		}, false, "order book"},
		{"stale order book", func(f *realGateFixture) {
			f.srv.OrderSnapshots().PutAt(ntwire.OrderSnapshotPayload{Account: "LTE1", Orders: []ntwire.NT8Order{}}, now.Add(-10*time.Minute))
		}, false, "order book"},
		{"stale positions frame", func(f *realGateFixture) {
			f.srv.SeedPositionsForTestAt("LTE1", []ntwire.OpenPosition{}, now.Add(-10*time.Minute))
		}, false, "positions"},
		{"holds a position", func(f *realGateFixture) {
			f.srv.SeedPositionsForTestAt("LTE1", []ntwire.OpenPosition{{Symbol: "MNQ", Side: "long", Quantity: 1}}, now)
		}, false, "holds"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newRealGateFixture(t)
			fresh(f)
			c.mut(f)
			ok, why := f.tr.RealAccountFlatForUpdate("LTE1", "t1", maxAge)
			if ok != c.ok || (c.why != "" && !strings.Contains(why, c.why)) {
				t.Fatalf("RealAccountFlatForUpdate = %v %q, want %v naming %q", ok, why, c.ok, c.why)
			}
		})
	}
}
