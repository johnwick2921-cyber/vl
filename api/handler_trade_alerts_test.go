package api

// Trade alerts (owner order 2026-11-28): the per-trader switch through the
// production router. Default ON; the owner turns one of HIS traders off; an
// unknown / another user's trader is 404; a machine token (the Telegram bot's)
// is refused — the routes sit under /api/telegram.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"vl/store"
)

func tradeAlertCall(t *testing.T, e *updEnv, method, body, tok string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, "/api/telegram/trade-alerts", strings.NewReader(body))
	r.RemoteAddr, r.Host = "127.0.0.1:52000", "127.0.0.1:8080"
	if tok != "" {
		r.Header.Set("Authorization", "Bearer "+tok)
	}
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	e.s.router.ServeHTTP(w, r)
	return w
}

func TestTradeAlertSwitchRoutes(t *testing.T) {
	e := newUpdEnv(t)
	for _, tr := range []store.Trader{
		{ID: "tr-hoang", UserID: updAdminID, Name: "hoang", AIModelID: "m", ExchangeID: "x", InitialBalance: 1000},
		{ID: "tr-other", UserID: "someone-else", Name: "theirs", AIModelID: "m", ExchangeID: "x", InitialBalance: 1000},
	} {
		tr := tr
		if err := e.st.Trader().Create(&tr); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("TRADE_ALERTS", "")
	read := func() (bool, map[string]bool) {
		w := tradeAlertCall(t, e, "GET", "", e.tok)
		if w.Code != http.StatusOK {
			t.Fatalf("GET: %d %s", w.Code, w.Body.String())
		}
		var resp struct {
			EnvEnabled bool `json:"env_enabled"`
			Traders    []struct {
				TraderID string `json:"trader_id"`
				Enabled  bool   `json:"enabled"`
			} `json:"traders"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		m := map[string]bool{}
		for _, x := range resp.Traders {
			m[x.TraderID] = x.Enabled
		}
		return resp.EnvEnabled, m
	}
	env, m := read()
	if !env || len(m) != 1 || !m["tr-hoang"] {
		t.Fatalf("default must be ON for the caller's traders only: env=%v %v", env, m)
	}
	if w := tradeAlertCall(t, e, "POST", `{"trader_id":"tr-hoang","enabled":false}`, e.tok); w.Code != http.StatusOK {
		t.Fatalf("POST off: %d %s", w.Code, w.Body.String())
	}
	if _, m := read(); m["tr-hoang"] {
		t.Fatal("switch OFF not stored")
	}
	if on, _ := e.st.TradeAlertSettings().Enabled("tr-hoang"); on {
		t.Fatal("store still ON")
	}
	if w := tradeAlertCall(t, e, "POST", `{"trader_id":"tr-other","enabled":false}`, e.tok); w.Code != http.StatusNotFound {
		t.Fatalf("another user's trader: want 404, got %d", w.Code)
	}
	if w := tradeAlertCall(t, e, "POST", `{"trader_id":"tr-hoang"}`, e.tok); w.Code != http.StatusBadRequest {
		t.Fatalf("missing enabled: want 400, got %d", w.Code)
	}
	botTok := mintJWT(t, updAdminID, "bot@internal", time.Now().Add(-5*time.Second), time.Now().Add(time.Hour), updSecret)
	for _, m := range []string{"GET", "POST"} {
		if w := tradeAlertCall(t, e, m, `{"trader_id":"tr-hoang","enabled":true}`, botTok); w.Code != http.StatusForbidden {
			t.Fatalf("machine token %s: want 403, got %d", m, w.Code)
		}
	}
	t.Setenv("TRADE_ALERTS", "off")
	if env, _ := read(); env {
		t.Fatal("TRADE_ALERTS=off not reported")
	}
}
