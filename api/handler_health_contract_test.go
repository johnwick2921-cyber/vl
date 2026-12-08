package api

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"vl/manager"
	ntwire "vl/provider/ninjatrader"
	"vl/trader"
	ntTrader "vl/trader/ninjatrader"
)

// CONTRACT ROLL (fix/contract-roll-1207) — /api/health nt8.<trader>.contract at
// the production call site (handleHealth -> manager roster -> AutoTrader ->
// TCPTrader -> TCPServer): orders vs bars, NT8's next rollover, the gate. Fed
// through the server's own recorders (the frame handlers call the same ones).
func TestHealthShowsOrderContractVsBarsContract(t *testing.T) {
	gin.SetMode(gin.TestMode)
	srv := ntwire.NewTCPServer(slog.New(slog.NewTextHandler(io.Discard, nil)))
	srv.SetFarSideBuildForTest(ntwire.MinAddonBuildContractRoll)
	now := time.Now()
	srv.ObserveContractForTest("MNQ", "MNQ 12-26", now)
	srv.NoteOrderContractForTest(ntwire.ContractReport{Symbol: "MNQ", FrontMonth: "MNQ 03-27", BarsContract: "MNQ 12-26",
		NextContract: "MNQ 06-27", NextRollAtMs: 1804572000000, NextRollDate: "2027-03-09"}, "heartbeat", now)
	at := trader.NewAutoTraderOnBrokerForTest("t-roll", "ninjatrader", ntTrader.NewTCPTrader(srv, "MNQ", "Sim101"), true)
	tm := manager.NewTraderManager()
	tm.SetTraderForTest("t-roll", at)
	s := &Server{traderManager: tm}
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/health", nil)
	s.handleHealth(c)
	var body struct {
		NT8 map[string]struct {
			Contract *trader.ContractHealth `json:"contract"`
		} `json:"nt8"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("health body: %v", err)
	}
	ch := body.NT8["t-roll"].Contract
	if ch == nil {
		t.Fatalf("health has no contract object: %s", w.Body.String())
	}
	if ch.Bars != "MNQ 12-26" || ch.Orders != "MNQ 03-27" || ch.Match || ch.Gate != "mismatch" || !ch.EntriesBlocked ||
		ch.NextContract != "MNQ 06-27" || ch.NextRollDate != "2027-03-09" || ch.ReportSource != "heartbeat" {
		t.Fatalf("contract health = %+v", *ch)
	}
}
