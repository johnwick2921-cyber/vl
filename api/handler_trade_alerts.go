package api

import (
	"net/http"
	"strings"

	"vl/internal/tradealert"
	"vl/logger"

	"github.com/gin-gonic/gin"
)

// Trade alerts (owner order 2026-11-28) — the per-trader switch for the
// Telegram message sent when a position opens, grows, shrinks or closes
// (internal/tradealert). It lives beside the Telegram config (same dialog,
// same /api/telegram prefix, so a machine token is refused by default —
// credential_guard.go machineDeniedRoutes). Default ON: a trader the
// trade_alert_settings table has no row for is ON. The write is an UPSERT of
// one row keyed by trader id; nothing is deleted, and no trader, strategy,
// binding or key is touched.

type tradeAlertTrader struct {
	TraderID string `json:"trader_id"`
	Name     string `json:"name"`
	Enabled  bool   `json:"enabled"`
}

// handleGetTradeAlerts returns the env switch and each of the caller's traders'
// switch, READ from the store.
func (s *Server) handleGetTradeAlerts(c *gin.Context) {
	userID := c.GetString("user_id")
	traders, err := s.store.Trader().List(userID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to read traders"})
		return
	}
	out := make([]tradeAlertTrader, 0, len(traders))
	for _, t := range traders {
		on, err := s.store.TradeAlertSettings().Enabled(t.ID)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to read the trade alert switch"})
			return
		}
		out = append(out, tradeAlertTrader{TraderID: t.ID, Name: t.Name, Enabled: on})
	}
	c.JSON(http.StatusOK, gin.H{
		"env_enabled": tradealert.EnvEnabled(),
		"env_var":     tradealert.EnvVar,
		"traders":     out,
	})
}

// handleSetTradeAlert turns one of the caller's traders' trade alerts on or off.
func (s *Server) handleSetTradeAlert(c *gin.Context) {
	var req struct {
		TraderID string `json:"trader_id"`
		Enabled  *bool  `json:"enabled"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || strings.TrimSpace(req.TraderID) == "" || req.Enabled == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "trader_id and enabled are required"})
		return
	}
	userID := c.GetString("user_id")
	traders, err := s.store.Trader().List(userID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to read traders"})
		return
	}
	var name string
	found := false
	for _, t := range traders {
		if t.ID == req.TraderID {
			found, name = true, t.Name
			break
		}
	}
	if !found {
		c.JSON(http.StatusNotFound, gin.H{"error": "trader not found"})
		return
	}
	if err := s.store.TradeAlertSettings().Set(req.TraderID, *req.Enabled); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to save the trade alert switch"})
		return
	}
	state := "OFF"
	if *req.Enabled {
		state = "ON"
	}
	logger.Warnf("📨 trade alerts: trader %q switched %s by the owner", name, state)
	c.JSON(http.StatusOK, gin.H{"success": true, "trader_id": req.TraderID, "enabled": *req.Enabled})
}
