package updatereadiness

import (
	"context"
	"strings"
	"testing"
)

// REAL ACCOUNT (2026-11-29): a non-SIM account passes the accounts item only
// when RealFlat vouches for it (a trader's confirmed real account, flat, no
// working orders). Any other non-SIM account still blocks, and nil RealFlat is
// the old behaviour.
func TestCheckAccountsAcceptsOnlyConfirmedFlatRealAccount(t *testing.T) {
	info := AccountsInfo{Live: true, Accounts: []Account{{Name: "Sim101", IsSim: true}, {Name: "LTE1", IsSim: false}, {Name: "LFE9", IsSim: false}}}
	it := checkAccounts(context.Background(), Config{Accounts: accountsSeam(info, nil)})
	if it.OK {
		t.Fatal("nil RealFlat: non-SIM accounts must still fail")
	}
	it = checkAccounts(context.Background(), Config{Accounts: accountsSeam(info, nil), RealFlat: func(n string) bool { return n == "LTE1" }})
	if it.OK || !strings.Contains(it.Fix, "LFE9") || strings.Contains(it.Fix, "LTE1") {
		t.Fatalf("only the vouched account passes; LFE9 still blocks: %+v", it)
	}
	info.Accounts = info.Accounts[:2]
	it = checkAccounts(context.Background(), Config{Accounts: accountsSeam(info, nil), RealFlat: func(n string) bool { return n == "LTE1" }})
	if !it.OK || !strings.Contains(it.Detail, "LTE1=real-confirmed-flat") {
		t.Fatalf("confirmed flat real account must pass and be named: %+v", it)
	}
}
