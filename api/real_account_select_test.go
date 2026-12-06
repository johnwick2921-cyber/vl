package api

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"vl/config"
	"vl/manager"
	ntwire "vl/provider/ninjatrader"
	"vl/store"
	"vl/trader"
	ntTrader "vl/trader/ninjatrader"
)

type realSelectFixture struct {
	st  *store.Store
	srv *ntwire.TCPServer
	s   *Server
}

func newRealSelectFixture(t *testing.T) *realSelectFixture {
	t.Helper()
	gin.SetMode(gin.TestMode)
	t.Setenv("VL_REAL_ACCOUNTS", "on")
	t.Cleanup(config.Init)
	t.Setenv("NT_ALLOWED_ACCOUNTS", "Sim101,LTE1,LTE2")
	config.Init()
	st, err := store.New(filepath.Join(t.TempDir(), "real.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	rel18Seed(t, st, "u", "t1", "hoang", "Sim101")
	srv := ntwire.NewTCPServer(nil)
	srv.SetAccountsList([]ntwire.AccountInfo{{Name: "Sim101", IsSim: true}, {Name: "LTE1", IsSim: false}, {Name: "LTE2", IsSim: false}}, "Sim101")
	srv.SeedPositionsForTestAt("Sim101", []ntwire.OpenPosition{}, time.Now())
	srv.SeedPositionsForTestAt("LTE1", []ntwire.OpenPosition{}, time.Now())
	srv.SeedPositionsForTestAt("LTE2", []ntwire.OpenPosition{}, time.Now())
	// P2-4: flat needs a fresh order book too (the AddOn streams one per
	// account every 30 s).
	for _, a := range []string{"Sim101", "LTE1", "LTE2"} {
		srv.OrderSnapshots().PutAt(ntwire.OrderSnapshotPayload{Account: a, Orders: []ntwire.NT8Order{}}, time.Now())
	}
	tcpT := ntTrader.NewTCPTrader(srv, "MNQ", "Sim101")
	at := trader.NewAutoTraderOnBrokerForTest("t1", "ninjatrader", tcpT, false) // stopped
	tm := manager.NewTraderManager()
	tm.SetTraderForTest("t1", at)
	return &realSelectFixture{st: st, srv: srv, s: rel18Server(st, tm)}
}

func (f *realSelectFixture) post(t *testing.T, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Set("user_id", "u")
	c.Request = httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	switch {
	case strings.HasPrefix(path, "/api/account/select"):
		f.s.handleSelectAccount(c)
	case strings.HasPrefix(path, "/api/account/real/stop"):
		f.s.handleStopRealEntries(c)
	}
	return w
}

func (f *realSelectFixture) bound(t *testing.T) string {
	row, err := f.st.Trader().GetByID("t1")
	if err != nil || row == nil {
		t.Fatal(err)
	}
	return row.Account
}

// A real account is bound ONLY with the account name typed exactly; anything
// else changes nothing (no binding, no confirmation, no auth).
func TestSelectRealAccountRequiresExactTypedName(t *testing.T) {
	for _, body := range []string{
		`{"account":"LTE1"}`,
		`{"account":"LTE1","confirm_real_account":""}`,
		`{"account":"LTE1","confirm_real_account":"lte1"}`,
		`{"account":"LTE1","confirm_real_account":"LTE1 "}`,
		`{"account":"LTE1","confirm_real_account":"LTE2"}`,
	} {
		f := newRealSelectFixture(t)
		w := f.post(t, "/api/account/select?trader_id=t1", body)
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "type the account name") {
			t.Fatalf("%s → %d %s, want 400 asking for the typed name", body, w.Code, w.Body.String())
		}
		if f.bound(t) != "Sim101" {
			t.Fatalf("%s: binding changed", body)
		}
		if r, _ := f.st.RealAccountAuth().Get("t1"); r != nil {
			t.Fatalf("%s: a confirmation was written: %+v", body, r)
		}
		if _, ok := f.srv.RealAccountAuthFor("LTE1"); ok {
			t.Fatalf("%s: the AddOn set was changed", body)
		}
	}
}

func TestSelectRealAccountWithTypedNameConfirms(t *testing.T) {
	f := newRealSelectFixture(t)
	w := f.post(t, "/api/account/select?trader_id=t1", `{"account":"LTE1","confirm_real_account":"LTE1"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("typed name → %d %s", w.Code, w.Body.String())
	}
	if f.bound(t) != "LTE1" {
		t.Fatalf("binding = %q", f.bound(t))
	}
	r, _ := f.st.RealAccountAuth().Get("t1")
	if r == nil || r.State != store.RealAccountConfirmed || r.TypedName != "LTE1" {
		t.Fatalf("row = %+v", r)
	}
	e, ok := f.srv.RealAccountAuthFor("LTE1")
	if !ok || e.TraderID != "t1" || !e.Entries || e.MaxQty != 1 {
		t.Fatalf("auth = %+v ok=%v", e, ok)
	}
}

func TestSelectRealAccountRefusals(t *testing.T) {
	cases := []struct {
		name string
		prep func(t *testing.T, f *realSelectFixture)
		code int
		want string
	}{
		{"kill switch off", func(t *testing.T, f *realSelectFixture) { t.Setenv("VL_REAL_ACCOUNTS", "") }, http.StatusConflict, "VL_REAL_ACCOUNTS"},
		{"allow-list unset", func(t *testing.T, f *realSelectFixture) { t.Setenv("NT_ALLOWED_ACCOUNTS", ""); config.Init() }, http.StatusBadRequest, "NT_ALLOWED_ACCOUNTS"},
		{"not on the allow-list", func(t *testing.T, f *realSelectFixture) { t.Setenv("NT_ALLOWED_ACCOUNTS", "Sim101"); config.Init() }, http.StatusBadRequest, "allow-list"},
		{"new account not flat", func(t *testing.T, f *realSelectFixture) {
			f.srv.SeedPositionsForTestAt("LTE1", []ntwire.OpenPosition{{Symbol: "MNQ", Side: "long", Quantity: 1}}, time.Now())
		}, http.StatusConflict, "flat"},
		{"old account not flat", func(t *testing.T, f *realSelectFixture) {
			f.srv.SeedPositionsForTestAt("Sim101", []ntwire.OpenPosition{{Symbol: "MNQ", Side: "short", Quantity: -1}}, time.Now())
		}, http.StatusConflict, "flat"},
		// P2-4 (review 2026-11-29): missing / stale evidence is NOT flat, and a
		// working order on a flat position is NOT flat (reviewer R10).
		{"new account has a working order on a flat position (R10)", func(t *testing.T, f *realSelectFixture) {
			f.srv.OrderSnapshots().PutAt(ntwire.OrderSnapshotPayload{Account: "LTE1", Orders: []ntwire.NT8Order{
				{OrderID: "o1", Symbol: "MNQ", Name: "s1", Action: "buy", Type: "limit", LimitPrice: 29000, Quantity: 1, State: "Working"}}}, time.Now())
		}, http.StatusConflict, "working order"},
		{"new account positions frame stale", func(t *testing.T, f *realSelectFixture) {
			f.srv.SeedPositionsForTestAt("LTE1", []ntwire.OpenPosition{}, time.Now().Add(-10*time.Minute))
		}, http.StatusConflict, "not fresh"},
		{"new account order book stale", func(t *testing.T, f *realSelectFixture) {
			f.srv.OrderSnapshots().PutAt(ntwire.OrderSnapshotPayload{Account: "LTE1", Orders: []ntwire.NT8Order{}}, time.Now().Add(-10*time.Minute))
		}, http.StatusConflict, "not fresh"},
		{"old account order book stale", func(t *testing.T, f *realSelectFixture) {
			f.srv.OrderSnapshots().PutAt(ntwire.OrderSnapshotPayload{Account: "Sim101", Orders: []ntwire.NT8Order{}}, time.Now().Add(-10*time.Minute))
		}, http.StatusConflict, "not fresh"},
		{"another real account already confirmed in the bot", func(t *testing.T, f *realSelectFixture) {
			_ = f.st.RealAccountAuth().Confirm("t9", "LTE2", "LTE2")
		}, http.StatusConflict, "one real account"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newRealSelectFixture(t)
			c.prep(t, f)
			w := f.post(t, "/api/account/select?trader_id=t1", `{"account":"LTE1","confirm_real_account":"LTE1"}`)
			if w.Code != c.code || !strings.Contains(w.Body.String(), c.want) {
				t.Fatalf("→ %d %s, want %d naming %q", w.Code, w.Body.String(), c.code, c.want)
			}
			if f.bound(t) != "Sim101" {
				t.Fatal("a refusal changed the binding")
			}
			if r, _ := f.st.RealAccountAuth().Get("t1"); r != nil {
				t.Fatalf("a refusal wrote a confirmation: %+v", r)
			}
		})
	}
}

// Owner decision 3: switching back to SIM with the real account NOT flat →
// exits_only at once, the rebind refused "flatten first"; flat → done and the
// rebind goes through.
func TestSelectSIMWhileRealAccountOpenIsExitsOnlyAndRefused(t *testing.T) {
	f := newRealSelectFixture(t)
	if w := f.post(t, "/api/account/select?trader_id=t1", `{"account":"LTE1","confirm_real_account":"LTE1"}`); w.Code != http.StatusOK {
		t.Fatalf("confirm: %d %s", w.Code, w.Body.String())
	}
	f.srv.SeedPositionsForTestAt("LTE1", []ntwire.OpenPosition{{Symbol: "MNQ", Side: "long", Quantity: 1}}, time.Now())
	w := f.post(t, "/api/account/select?trader_id=t1", `{"account":"Sim101"}`)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "flatten first") {
		t.Fatalf("SIM while real open → %d %s", w.Code, w.Body.String())
	}
	if f.bound(t) != "LTE1" {
		t.Fatal("the rebind must be refused")
	}
	r, _ := f.st.RealAccountAuth().Get("t1")
	if r == nil || r.State != store.RealAccountExitsOnly {
		t.Fatalf("row must be exits_only, got %+v", r)
	}
	if e, ok := f.srv.RealAccountAuthFor("LTE1"); !ok || e.Entries {
		t.Fatalf("auth must stay listed (exits) with entries off, got %+v ok=%v", e, ok)
	}
	f.srv.SeedPositionsForTestAt("LTE1", []ntwire.OpenPosition{}, time.Now())
	w = f.post(t, "/api/account/select?trader_id=t1", `{"account":"Sim101"}`)
	if w.Code != http.StatusOK || f.bound(t) != "Sim101" {
		t.Fatalf("flat → rebind goes through, got %d %s bound=%s", w.Code, w.Body.String(), f.bound(t))
	}
	r, _ = f.st.RealAccountAuth().Get("t1")
	if r == nil || r.State != store.RealAccountDone {
		t.Fatalf("row must be done (kept, not deleted), got %+v", r)
	}
	if _, ok := f.srv.RealAccountAuthFor("LTE1"); ok {
		t.Fatal("auth must be revoked once flat")
	}
}

// "Stop real entries": entries off at once (also while running), exits kept.
func TestStopRealEntries(t *testing.T) {
	f := newRealSelectFixture(t)
	if w := f.post(t, "/api/account/real/stop?trader_id=t1", ``); w.Code != http.StatusConflict {
		t.Fatalf("nothing confirmed → %d %s, want 409", w.Code, w.Body.String())
	}
	if w := f.post(t, "/api/account/select?trader_id=t1", `{"account":"LTE1","confirm_real_account":"LTE1"}`); w.Code != http.StatusOK {
		t.Fatalf("confirm: %d", w.Code)
	}
	w := f.post(t, "/api/account/real/stop?trader_id=t1", ``)
	if w.Code != http.StatusOK {
		t.Fatalf("stop → %d %s", w.Code, w.Body.String())
	}
	r, _ := f.st.RealAccountAuth().Get("t1")
	if r == nil || r.State != store.RealAccountExitsOnly {
		t.Fatalf("row = %+v", r)
	}
	if e, ok := f.srv.RealAccountAuthFor("LTE1"); !ok || e.Entries {
		t.Fatalf("auth = %+v ok=%v, want listed with entries off", e, ok)
	}
	if f.bound(t) != "LTE1" {
		t.Fatal("stop must not change the binding")
	}
}

// No order book at all for the new account: NOT flat (fail closed).
func TestSelectRealAccountRefusedWithoutAnOrderBook(t *testing.T) {
	f := newRealSelectFixture(t)
	srv := ntwire.NewTCPServer(nil)
	srv.SetAccountsList([]ntwire.AccountInfo{{Name: "Sim101", IsSim: true}, {Name: "LTE1", IsSim: false}}, "Sim101")
	srv.SeedPositionsForTestAt("Sim101", []ntwire.OpenPosition{}, time.Now())
	srv.SeedPositionsForTestAt("LTE1", []ntwire.OpenPosition{}, time.Now())
	srv.OrderSnapshots().PutAt(ntwire.OrderSnapshotPayload{Account: "Sim101", Orders: []ntwire.NT8Order{}}, time.Now())
	if ok, why := accountFlatOnBroker(srv, "LTE1"); ok || !strings.Contains(why, "no order book") {
		t.Fatalf("no order book must read NOT flat, got %v %q", ok, why)
	}
	if ok, why := accountFlatOnBroker(srv, "Sim101"); !ok {
		t.Fatalf("fresh flat + fresh empty book must read flat: %q", why)
	}
	_ = f
}

// P3-5 (review 2026-11-29): "Stop real entries" applies the in-memory stop
// FIRST, then the DB write; a failed DB write is an error the owner hears
// about (500 + log + P0), and entries are NEVER re-enabled by it.
func TestStopRealEntriesAppliesInMemoryFirstAndReportsDBFailure(t *testing.T) {
	f := newRealSelectFixture(t)
	if w := f.post(t, "/api/account/select?trader_id=t1", `{"account":"LTE1","confirm_real_account":"LTE1"}`); w.Code != http.StatusOK {
		t.Fatalf("confirm: %d %s", w.Code, w.Body.String())
	}
	if e, ok := f.srv.RealAccountAuthFor("LTE1"); !ok || !e.Entries {
		t.Fatalf("fixture: entries must be on, got %+v ok=%v", e, ok)
	}
	_ = f.st.Close() // every DB read/write now fails
	w := f.post(t, "/api/account/real/stop?trader_id=t1", ``)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("a failed DB write must be reported, got %d %s", w.Code, w.Body.String())
	}
	e, ok := f.srv.RealAccountAuthFor("LTE1")
	if !ok || e.Entries {
		t.Fatalf("the in-memory stop must hold even when the DB write fails (exits kept, entries off), got %+v ok=%v", e, ok)
	}
}

func (f *realSelectFixture) del(t *testing.T, id string) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Set("user_id", "u")
	c.Params = gin.Params{{Key: "id", Value: id}}
	c.Request = httptest.NewRequest(http.MethodDelete, "/api/traders/"+id, nil)
	f.s.handleDeleteTrader(c)
	return w
}

// P3-7 (review 2026-11-29): deleting a trader releases its real-account row
// (state done, never a DELETE) and the AddOn set — and is refused while the
// real account is not flat (exits would have no owner).
func TestDeleteTraderReleasesItsRealAccount(t *testing.T) {
	f := newRealSelectFixture(t)
	if w := f.post(t, "/api/account/select?trader_id=t1", `{"account":"LTE1","confirm_real_account":"LTE1"}`); w.Code != http.StatusOK {
		t.Fatalf("confirm: %d %s", w.Code, w.Body.String())
	}
	f.srv.SeedPositionsForTestAt("LTE1", []ntwire.OpenPosition{{Symbol: "MNQ", Side: "long", Quantity: 1}}, time.Now())
	if w := f.del(t, "t1"); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "flatten first") {
		t.Fatalf("delete while the real account holds a position → %d %s, want 409 flatten first", w.Code, w.Body.String())
	}
	if row, _ := f.st.Trader().GetByID("t1"); row == nil {
		t.Fatal("a refused delete must keep the trader")
	}
	if r, _ := f.st.RealAccountAuth().Get("t1"); r == nil || !r.Active() {
		t.Fatalf("a refused delete must keep the real row active, got %+v", r)
	}
	f.srv.SeedPositionsForTestAt("LTE1", []ntwire.OpenPosition{}, time.Now())
	if w := f.del(t, "t1"); w.Code != http.StatusOK {
		t.Fatalf("flat → delete goes through, got %d %s", w.Code, w.Body.String())
	}
	r, _ := f.st.RealAccountAuth().Get("t1")
	if r == nil || r.State != store.RealAccountDone {
		t.Fatalf("the real row must be released (done, kept), got %+v", r)
	}
	if _, ok := f.srv.RealAccountAuthFor("LTE1"); ok {
		t.Fatal("the AddOn set must be revoked")
	}
}
