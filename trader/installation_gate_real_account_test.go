package trader

import (
	"strings"
	"testing"
	"time"

	ntwire "vl/provider/ninjatrader"
	ntTrader "vl/trader/ninjatrader"
)

// REAL ACCOUNT (2026-11-29): the sim_accounts leg accepts this trader's
// owner-confirmed real account while NT8 shows it flat with no working
// orders; not flat, or not confirmed, still fails. Without this, Update could
// never run once a real account is bound.
func TestInstallationGateSimAccountsAcceptsConfirmedFlatRealAccount(t *testing.T) {
	f := newGateFixture(t)
	f.srv.SetAccountsList([]ntwire.AccountInfo{{Name: "Sim101", IsSim: true}, {Name: "LTE1", IsSim: false}}, "Sim101")
	f.loaded["gate-t1"].trader = ntTrader.NewTCPTrader(f.srv, "MNQ", "LTE1")

	mustFail(t, f.run(), "sim_accounts", "not SIM-tradeable (live)") // never confirmed

	if err := f.srv.SetRealAccountAuthFor("gate-t1", &ntwire.RealAccountAuthEntry{Account: "LTE1", Entries: true, MaxQty: 1}); err != nil {
		t.Fatal(err)
	}
	f.srv.SeedPositionsForTestAt("LTE1", []ntwire.OpenPosition{{Symbol: "MNQ", Side: "long", Quantity: 1}}, time.Now())
	mustFail(t, f.run(), "sim_accounts", "holds MNQ long 1")

	f.srv.SeedPositionsForTestAt("LTE1", []ntwire.OpenPosition{}, time.Now())
	// P2-4 (review 2026-11-29): flat needs a FRESH order book too — none
	// received yet is NOT flat; a stale one is NOT flat; a working order on
	// the flat position is NOT flat.
	mustFail(t, f.run(), "sim_accounts", "order book")
	f.srv.OrderSnapshots().PutAt(ntwire.OrderSnapshotPayload{Account: "LTE1", Orders: []ntwire.NT8Order{}}, time.Now().Add(-10*time.Minute))
	mustFail(t, f.run(), "sim_accounts", "order book")
	f.srv.OrderSnapshots().PutAt(ntwire.OrderSnapshotPayload{Account: "LTE1", Orders: []ntwire.NT8Order{
		{OrderID: "o1", Symbol: "MNQ", Name: "s1", Action: "buy", Type: "limit", LimitPrice: 29000, Quantity: 1, State: "Working"}}}, time.Now())
	mustFail(t, f.run(), "sim_accounts", "working order")
	f.srv.OrderSnapshots().PutAt(ntwire.OrderSnapshotPayload{Account: "LTE1", Orders: []ntwire.NT8Order{}}, time.Now())
	l, ok := legOf(f.run(), "sim_accounts")
	if !ok || !l.Pass || !strings.Contains(l.Detail, "confirmed REAL account") {
		t.Fatalf("a confirmed flat real account must pass, named: %+v", l)
	}

	// Another trader's confirmation does not vouch for this one.
	_ = f.srv.SetRealAccountAuthFor("gate-t1", nil)
	_ = f.srv.SetRealAccountAuthFor("other", &ntwire.RealAccountAuthEntry{Account: "LTE1", Entries: true, MaxQty: 1})
	mustFail(t, f.run(), "sim_accounts", "not a confirmed real account of this trader")
}
