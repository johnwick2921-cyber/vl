package trader

import (
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	ntwire "vl/provider/ninjatrader"
	"vl/store"
)

// P2-2 (review 2026-11-29): "Stop real entries" / leaving the real account /
// the kill switch off at boot move the account to exits-only — and a real
// ENTRY that is already RESTING at NT8 could still fill after that. The beat's
// withdraw path cancels this trader's resting entries (entries only, the
// same cancel_order + cancel_pending lifecycle as a hold or a breaker trip)
// for as long as its bound account is in the real-account set with entries
// OFF. Protection and exits are never touched (the withdraw path's contract).
//
// The fixture's account is SIM: the trigger is the server's real-account entry
// for the trader's bound account with entries=false, not the account kind.
func TestWithdrawOnRealAccountExitsOnly(t *testing.T) {
	f := withdrawFixture(t, "wd-real-exits-only", nil)
	row, sid := f.placeResting(t)
	t1 := f.now.Add(time.Minute)
	if why := f.at.withdrawDueReason(t1); why != "" {
		t.Fatalf("fixture: a withdraw is already due (%q)", why)
	}
	// Entries ON: nothing to withdraw.
	if err := f.w.srv.SetRealAccountAuthFor(f.at.id, &ntwire.RealAccountAuthEntry{Account: "Sim101", Entries: true, MaxQty: 1}); err != nil {
		t.Fatal(err)
	}
	if why := f.at.withdrawDueReason(t1); why != "" {
		t.Fatalf("entries on must not withdraw, got %q", why)
	}
	// Stop real entries: exits only.
	if err := f.w.srv.SetRealAccountAuthFor(f.at.id, &ntwire.RealAccountAuthEntry{Account: "Sim101", Entries: false, MaxQty: 1}); err != nil {
		t.Fatal(err)
	}
	f.setLiveBook(t1, wdEntryOrder(sid))
	assertWithdrawnThenConfirmed(t, f, row, sid, WithdrawReasonPrefix+"real_account_exits_only Sim101", t1)
}

// Another trader's exits-only real account does not withdraw THIS trader.
func TestRealAccountExitsOnlyWithdrawIsPerTrader(t *testing.T) {
	f := withdrawFixture(t, "wd-real-other", nil)
	if err := f.w.srv.SetRealAccountAuthFor("someone-else", &ntwire.RealAccountAuthEntry{Account: "Sim101", Entries: false, MaxQty: 1}); err != nil {
		t.Fatal(err)
	}
	if why := f.at.withdrawDueReason(f.now); why != "" {
		t.Fatalf("another trader's exits-only account must not withdraw this one, got %q", why)
	}
}

// The API calls WithdrawRealAccountEntriesNow on Stop / leave so the cancel
// goes out at once rather than on the next beat.
func TestWithdrawRealAccountEntriesNowCancelsAtOnce(t *testing.T) {
	f := withdrawFixture(t, "wd-real-now", nil)
	row, sid := f.placeResting(t)
	if err := f.w.srv.SetRealAccountAuthFor(f.at.id, &ntwire.RealAccountAuthEntry{Account: "Sim101", Entries: false, MaxQty: 1}); err != nil {
		t.Fatal(err)
	}
	t1 := f.now.Add(time.Minute)
	f.setLiveBook(t1, wdEntryOrder(sid))
	if n := f.at.WithdrawRealAccountEntriesNow(t1); n != 1 {
		t.Fatalf("WithdrawRealAccountEntriesNow asked %d cancels, want 1", n)
	}
	f.w.waitFor(t, "the cancel_order for "+sid, isCancelFor(sid))
	if s := f.rowByID(t, row.ID).State; s != store.StateCancelPending {
		t.Fatalf("withdrawn entry must be cancel_pending, got %q", s)
	}
	// Entries on → nothing.
	g := withdrawFixture(t, "wd-real-now-on", nil)
	g.placeResting(t)
	_ = g.w.srv.SetRealAccountAuthFor(g.at.id, &ntwire.RealAccountAuthEntry{Account: "Sim101", Entries: true, MaxQty: 1})
	if n := g.at.WithdrawRealAccountEntriesNow(t1); n != 0 {
		t.Fatalf("entries on: WithdrawRealAccountEntriesNow asked %d cancels, want 0", n)
	}
}

// P3-3 (review 2026-11-29): one push per DISTINCT reason per day — numbers
// alone never make a new key, but two different reasons never share one (the
// old key cut at the first digit, so every "qty …" reason was one key).
func TestRealRefusalKeyDistinctPerReason(t *testing.T) {
	same := [][2]string{
		{"qty 2 is over VL_REAL_MAX_CONTRACTS=1 — refused, never resized", "qty 3 is over VL_REAL_MAX_CONTRACTS=2 — refused, never resized"},
		{"the positions frame is not fresh (12s old, need ≤ 1m15s)", "the positions frame is not fresh (2m3s old, need ≤ 1m15s)"},
		{"account not flat (MNQ long 1) — a real entry never adds to or flips a position", "account not flat (MNQ long 2) — a real entry never adds to or flips a position"},
	}
	for _, p := range same {
		if a, b := realRefusalKey(p[0]), realRefusalKey(p[1]); a != b {
			t.Errorf("numbers alone made a new key: %q / %q", a, b)
		}
	}
	distinct := []string{
		"qty 2 is over VL_REAL_MAX_CONTRACTS=1 — refused, never resized",
		"qty 2 is over the AddOn max_qty 1 — refused, never resized",
		"qty 0.5 is not a whole number of contracts ≥ 1",
		"qty 2 is over max_contracts_per_order=1 — refused, never resized",
		"exits only — new entries are stopped for this real account",
		"real accounts are switched off (VL_REAL_ACCOUNTS is not \"on\")",
		"the broker balance frame is not fresh (3m0s old, need ≤ 1m15s)",
	}
	seen := map[string]string{}
	for _, r := range distinct {
		k := realRefusalKey(r)
		if prev, dup := seen[k]; dup {
			t.Errorf("two different reasons share the key %q:\n  %s\n  %s", k, prev, r)
		}
		seen[k] = r
	}
}

// P3-8 (review 2026-11-29): the broker-truth loss check reads a FRESH balance
// frame; a stale one refuses the entry.
func TestRealEntryPolicyRefusesStaleBalance(t *testing.T) {
	bal := ntwire.AccountBalancePayload{Account: "LTE1"}
	if err := realEntryPolicyCheck(realPolicyCfg(), false, false, bal, true, 10*time.Second, 1); err != nil {
		t.Fatalf("fresh balance must pass: %v", err)
	}
	err := realEntryPolicyCheck(realPolicyCfg(), false, false, bal, true, 10*time.Minute, 1)
	if err == nil || !strings.Contains(err.Error(), "not fresh") {
		t.Fatalf("a 10-minute-old balance frame must refuse, got %v", err)
	}
}

// P3-6 (review 2026-11-29): a store read failure at boot must not strand an
// open real position without protective-stop rights. The boot reader retries;
// while it keeps failing and NT8 shows the trader's bound NON-SIM account
// holding a position, the account is seeded EXITS-ONLY (never entries) so the
// rescue stop passes the gate. A later successful read applies the row.
func TestRealAccountBootRecoverSeedsExitsOnlyWhenTheStoreFails(t *testing.T) {
	t.Setenv("VL_REAL_ACCOUNTS", "on")
	srv := ntwire.NewTCPServer(nil)
	srv.SetAccountsList([]ntwire.AccountInfo{{Name: "Sim101", IsSim: true}, {Name: "LTE1", IsSim: false}}, "Sim101")
	srv.SeedPositionsForTestAt("LTE1", []ntwire.OpenPosition{{Symbol: "MNQ", Side: "long", Quantity: 1}}, time.Now())
	var mu sync.Mutex
	var alerts []string
	alert := func(title, body string) { mu.Lock(); alerts = append(alerts, title); mu.Unlock() }
	failing := func() (*store.RealAccountAuth, error) { return nil, errors.New("database is locked") }
	realAccountBootRecover(srv, "t1", "LTE1", failing, 3, time.Millisecond, func(string, ...any) {}, alert)
	e, ok := srv.RealAccountAuthFor("LTE1")
	if !ok || e.Entries || e.TraderID != "t1" {
		t.Fatalf("store down + open real position → exits-only seed, got %+v ok=%v", e, ok)
	}
	if len(alerts) == 0 {
		t.Fatal("the owner must be told the store read failed and the account was seeded exits-only")
	}

	// Flat (or SIM) → nothing seeded.
	srv2 := ntwire.NewTCPServer(nil)
	srv2.SetAccountsList([]ntwire.AccountInfo{{Name: "LTE1", IsSim: false}}, "")
	srv2.SeedPositionsForTestAt("LTE1", []ntwire.OpenPosition{}, time.Now())
	realAccountBootRecover(srv2, "t1", "LTE1", failing, 2, time.Millisecond, func(string, ...any) {}, alert)
	if _, ok := srv2.RealAccountAuthFor("LTE1"); ok {
		t.Fatal("a flat account must not be seeded without the owner's stored confirmation")
	}
	srv3 := ntwire.NewTCPServer(nil)
	srv3.SetAccountsList([]ntwire.AccountInfo{{Name: "Sim101", IsSim: true}}, "")
	srv3.SeedPositionsForTestAt("Sim101", []ntwire.OpenPosition{{Symbol: "MNQ", Side: "long", Quantity: 1}}, time.Now())
	realAccountBootRecover(srv3, "t1", "Sim101", failing, 2, time.Millisecond, func(string, ...any) {}, alert)
	if _, ok := srv3.RealAccountAuthFor("Sim101"); ok {
		t.Fatal("a SIM account is never seeded")
	}

	// Fails twice, then reads the row → the row governs (confirmed + on → entries).
	srv4 := ntwire.NewTCPServer(nil)
	srv4.SetAccountsList([]ntwire.AccountInfo{{Name: "LTE1", IsSim: false}}, "")
	n := 0
	flaky := func() (*store.RealAccountAuth, error) {
		n++
		if n < 3 {
			return nil, errors.New("database is locked")
		}
		return &store.RealAccountAuth{TraderID: "t1", Account: "LTE1", State: store.RealAccountConfirmed}, nil
	}
	realAccountBootRecover(srv4, "t1", "LTE1", flaky, 5, time.Millisecond, func(string, ...any) {}, alert)
	if e, ok := srv4.RealAccountAuthFor("LTE1"); !ok || !e.Entries {
		t.Fatalf("a successful retry must apply the stored row, got %+v ok=%v (reads=%d)", e, ok, n)
	}
}
