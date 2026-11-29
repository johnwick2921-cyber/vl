package api

// Real NT8 account per trader (owner order 2026-11-29). The account picker may
// bind ONE non-SIM account to a trader, only when the owner typed the account
// name exactly, VL_REAL_ACCOUNTS=on, NT_ALLOWED_ACCOUNTS names it, the trader
// is stopped, no other real account is held anywhere in the bot, and BOTH the
// old and the new account are flat with no working orders. Switching back to
// SIM while the real account is not flat moves it to exits_only at once and
// refuses the rebind ("flatten first"). "Stop real entries" turns entries off
// at once (running or not) and keeps exits.

import (
	"fmt"
	"net/http"

	"github.com/gin-gonic/gin"

	"vl/config"
	"vl/logger"
	ntwire "vl/provider/ninjatrader"
	"vl/store"
	"vl/telemetry"
	"vl/trader"
	ntTrader "vl/trader/ninjatrader"
)

// accountFlatOnBroker reports that NT8's positions frame for `name` arrived
// and shows it flat, and that its latest order book holds no working order.
func accountFlatOnBroker(srv *ntwire.TCPServer, name string) (bool, string) {
	positions, ok := srv.PositionsFor(name)
	if !ok {
		return false, "no positions frame from NT8 for " + name + " — flat is unproven"
	}
	for _, p := range positions {
		if p.Quantity != 0 {
			return false, fmt.Sprintf("%s holds %s %s %d", name, p.Symbol, p.Side, p.Quantity)
		}
	}
	if snap, ok := srv.OrderSnapshots().Latest(name); ok {
		if n := len(snap.WorkingOrders()); n > 0 {
			return false, fmt.Sprintf("%s has %d working order(s)", name, n)
		}
	}
	return true, ""
}

func realAuthEntry(account string, confirmed bool) *ntwire.RealAccountAuthEntry {
	return &ntwire.RealAccountAuthEntry{
		Account: account,
		Entries: confirmed && ntTrader.RealAccountsOn(),
		MaxQty:  ntTrader.RealMaxContracts(),
	}
}

// selectRealAccount is handleSelectAccount's non-SIM branch. The caller has
// already refused a running trader and an unknown account.
func (s *Server) selectRealAccount(c *gin.Context, userID, traderID string, autoTrader *trader.AutoTrader, tcpServer *ntwire.TCPServer, req SelectAccountRequest) {
	if req.ConfirmRealAccount != req.Account {
		telemetry.IncGateBlock(traderID, "account_select_real_typed_name")
		SafeBadRequestWithDetails(c,
			fmt.Sprintf("%s is a REAL account. To trade it with real money, type the account name exactly (%s) to confirm.", req.Account, req.Account),
			"account.select.real_confirm_mismatch", mapStringPairs("trader_id", traderID, "account", req.Account))
		return
	}
	if !ntTrader.RealAccountsOn() {
		telemetry.IncGateBlock(traderID, "account_select_real_switched_off")
		SafeConflictWithDetails(c,
			"Real accounts are switched off on this bot (VL_REAL_ACCOUNTS is not \"on\"). The owner sets it by hand.",
			"account.select.real_switched_off", mapStringPairs("trader_id", traderID, "account", req.Account))
		return
	}
	allow := config.Get().AllowedNTAccounts
	if len(allow) == 0 {
		SafeBadRequestWithDetails(c, "A real account needs NT_ALLOWED_ACCOUNTS set and naming it.",
			"account.select.real_needs_allowlist", mapStringPairs("trader_id", traderID, "account", req.Account))
		return
	}
	permitted := false
	for _, a := range allow {
		if a == req.Account {
			permitted = true
		}
	}
	if !permitted {
		c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("account '%s' is not on the tradeable allow-list", req.Account)})
		return
	}
	rows, err := s.store.RealAccountAuth().ActiveRows()
	if err != nil {
		SafeInternalError(c, "read real-account confirmations", err)
		return
	}
	for _, r := range rows {
		if r.TraderID != traderID {
			telemetry.IncGateBlock(traderID, "account_select_real_one_account")
			SafeConflictWithDetails(c,
				fmt.Sprintf("Trader %s already holds the real account %s — one real account in the whole bot. Release it first.", r.TraderID, r.Account),
				"account.select.real_one_account", mapStringPairs("trader_id", traderID, "other_trader_id", r.TraderID, "account", r.Account))
			return
		}
	}
	if thisSymbol, oldAccount, _ := s.traderSymbolAccount(userID, traderID); thisSymbol != "" {
		if otherID, otherName, ok := s.otherTraderBoundToSameSymbolAccount(userID, traderID, thisSymbol, req.Account); ok {
			SafeConflictWithDetails(c,
				fmt.Sprintf("Account %s is already bound to trader %q on the same symbol %s — one trader per (symbol, account).", req.Account, otherName, thisSymbol),
				"account.select.account_in_use", mapStringPairs("trader_id", traderID, "other_trader_id", otherID, "account", req.Account))
			return
		}
		if oldAccount != "" && oldAccount != req.Account {
			if ok, why := accountFlatOnBroker(tcpServer, oldAccount); !ok {
				SafeConflictWithDetails(c, "Both accounts must be flat with no working orders before a switch: "+why,
					"account.select.real_not_flat", mapStringPairs("trader_id", traderID, "account", oldAccount))
				return
			}
		}
	}
	if ok, why := accountFlatOnBroker(tcpServer, req.Account); !ok {
		SafeConflictWithDetails(c, "Both accounts must be flat with no working orders before a switch: "+why,
			"account.select.real_not_flat", mapStringPairs("trader_id", traderID, "account", req.Account))
		return
	}
	// The AddOn set first: it refuses a second real account and leaves
	// nothing changed, so a refusal here writes no row and no binding.
	if err := tcpServer.SetRealAccountAuthFor(traderID, realAuthEntry(req.Account, true)); err != nil {
		SafeConflictWithDetails(c, err.Error(), "account.select.real_one_account", mapStringPairs("trader_id", traderID, "account", req.Account))
		return
	}
	if err := s.store.RealAccountAuth().Confirm(traderID, req.Account, req.ConfirmRealAccount); err != nil {
		_ = tcpServer.SetRealAccountAuthFor(traderID, nil)
		SafeInternalError(c, "record the real-account confirmation", err)
		return
	}
	if tcpTrader, ok := autoTrader.GetUnderlyingTrader().(*ntTrader.TCPTrader); ok {
		tcpTrader.ResetAccountState()
	}
	if err := s.store.Trader().UpdateAccount(userID, traderID, req.Account); err != nil {
		// No binding → revert the confirmation and the AddOn set (fail closed).
		_ = s.store.RealAccountAuth().SetState(traderID, store.RealAccountDone)
		_ = tcpServer.SetRealAccountAuthFor(traderID, nil)
		SafeInternalError(c, "persist the account binding", err)
		return
	}
	logger.Warnf("💵 api/account/select: trader %s now bound to REAL account %s (typed confirmation; entries=%v max_qty=%d)",
		traderID, req.Account, ntTrader.RealAccountsOn(), ntTrader.RealMaxContracts())
	autoTrader.NotifyRealAccount(true, req.Account,
		fmt.Sprintf("Trader %s is now bound to the REAL account %s (typed confirmation). Real entries start when the trader is started; max %d contract(s) per entry. Stop them any time with \"Stop real entries\".",
			traderID, req.Account, ntTrader.RealMaxContracts()))
	c.JSON(http.StatusOK, gin.H{
		"current_account": req.Account,
		"real":            true,
		"message":         fmt.Sprintf("switched to REAL account %s", req.Account),
	})
}

// leaveRealAccount runs before a SIM rebind for a trader that holds a real
// account. ok=false means the response was written (exits_only + 409).
func (s *Server) leaveRealAccount(c *gin.Context, traderID string, autoTrader *trader.AutoTrader, tcpServer *ntwire.TCPServer) bool {
	row, err := s.store.RealAccountAuth().Get(traderID)
	if err != nil {
		SafeInternalError(c, "read the real-account confirmation", err)
		return false
	}
	if row == nil || !row.Active() {
		return true
	}
	if flat, why := accountFlatOnBroker(tcpServer, row.Account); !flat {
		_ = s.store.RealAccountAuth().SetState(traderID, store.RealAccountExitsOnly)
		_ = tcpServer.SetRealAccountAuthFor(traderID, realAuthEntry(row.Account, false))
		autoTrader.NotifyRealAccount(false, row.Account,
			fmt.Sprintf("Trader %s: real entries stopped on %s (exits only); switching to SIM was refused because %s. Flatten first, then switch.", traderID, row.Account, why))
		telemetry.IncGateBlock(traderID, "account_select_real_flatten_first")
		SafeConflictWithDetails(c,
			fmt.Sprintf("The REAL account %s is not flat (%s): new entries are stopped now and exits keep working — flatten first, then switch.", row.Account, why),
			"account.select.real_flatten_first", mapStringPairs("trader_id", traderID, "account", row.Account))
		return false
	}
	_ = s.store.RealAccountAuth().SetState(traderID, store.RealAccountDone)
	_ = tcpServer.SetRealAccountAuthFor(traderID, nil)
	autoTrader.NotifyRealAccount(false, row.Account, fmt.Sprintf("Trader %s released the REAL account %s (flat). It is SIM-only again.", traderID, row.Account))
	return true
}

// handleStopRealEntries — POST /api/account/real/stop?trader_id=. Turns new
// real entries OFF at once (running or not); exits keep working until flat.
func (s *Server) handleStopRealEntries(c *gin.Context) {
	traderID := c.Query("trader_id")
	if traderID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "trader_id query parameter required"})
		return
	}
	autoTrader, err := s.traderManager.GetTrader(traderID)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": fmt.Sprintf("trader not found: %s", traderID)})
		return
	}
	row, err := s.store.RealAccountAuth().Get(traderID)
	if err != nil {
		SafeInternalError(c, "read the real-account confirmation", err)
		return
	}
	if row == nil || row.State != store.RealAccountConfirmed {
		SafeConflictWithDetails(c, "This trader has no real account with entries on.", "account.real_stop.none", mapStringPairs("trader_id", traderID))
		return
	}
	if err := s.store.RealAccountAuth().SetState(traderID, store.RealAccountExitsOnly); err != nil {
		SafeInternalError(c, "stop real entries", err)
		return
	}
	if tcpServer := extractTCPServer(autoTrader); tcpServer != nil {
		if err := tcpServer.SetRealAccountAuthFor(traderID, realAuthEntry(row.Account, false)); err != nil {
			logger.Warnf("api/account/real/stop: AddOn set update for %s: %v", traderID, err)
		}
	}
	autoTrader.NotifyRealAccount(false, row.Account, fmt.Sprintf("Trader %s: new REAL entries stopped on %s by the owner. Exits keep working until flat.", traderID, row.Account))
	c.JSON(http.StatusOK, gin.H{"account": row.Account, "state": store.RealAccountExitsOnly, "message": "real entries stopped; exits keep working"})
}
