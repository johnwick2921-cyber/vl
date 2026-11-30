package api

// Real NT8 account per trader (owner order 2026-11-29). The account picker may
// bind ONE non-SIM account to a trader, only when the owner typed the account
// name exactly, VL_REAL_ACCOUNTS=on, NT_ALLOWED_ACCOUNTS names it, the trader
// is stopped, no other real account is held anywhere in the bot, and BOTH the
// old and the new account are flat with no working orders. Switching back to
// SIM while the real account is not flat moves it to exits_only at once and
// refuses the rebind ("flatten first"). "Stop real entries" turns entries off
// at once (running or not), cancels the account's RESTING entry orders, and
// keeps exits (review P2-2: a resting entry could fill after Stop).
//
// Every "flat" here is broker truth with FRESH evidence (review P2-4): a
// positions frame AND an order book for the account, each received within
// trader.SnapshotMaxAge(); missing or stale evidence is NOT flat.
//
// Turning entries off is applied IN MEMORY (the AddOn set) BEFORE the DB write
// (review P3-5); a failed DB write is logged, pushed to the owner (P0) and
// answered 500 — it never re-enables entries.

import (
	"fmt"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"vl/config"
	"vl/logger"
	ntwire "vl/provider/ninjatrader"
	"vl/store"
	"vl/telemetry"
	"vl/trader"
	ntTrader "vl/trader/ninjatrader"
)

// accountFlatOnBroker reports that NT8's positions frame for `name` and its
// order book both arrived within trader.SnapshotMaxAge(), the positions show
// it flat and the book holds no working order. Missing or stale = NOT flat.
func accountFlatOnBroker(srv *ntwire.TCPServer, name string) (bool, string) {
	return ntTrader.RealAccountFlatOnBroker(srv, name, trader.SnapshotMaxAge(), time.Now())
}

// realStateWriteFailed is the owner notice for a real-account DB write that
// failed AFTER the in-memory change was applied (never re-enables entries).
func realStateWriteFailed(autoTrader *trader.AutoTrader, traderID, account, what string, err error) {
	logger.Errorf("🔴 real account: trader %s %s — DB write FAILED (%v); the in-memory state holds (entries stay OFF), the stored row is behind", traderID, what, err)
	if autoTrader != nil {
		autoTrader.NotifyRealAccount(false, account,
			fmt.Sprintf("Trader %s: %s on %s, but saving it FAILED (%v). Entries are OFF now; after a restart the stored row may disagree — check it before restarting.", traderID, what, account, err))
	}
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
		// No binding → revert the AddOn set first, then the confirmation (fail closed).
		_ = tcpServer.SetRealAccountAuthFor(traderID, nil)
		if serr := s.store.RealAccountAuth().SetState(traderID, store.RealAccountDone); serr != nil {
			realStateWriteFailed(autoTrader, traderID, req.Account, "binding failed and the confirmation could not be withdrawn", serr)
		}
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
		// In memory FIRST (entries off now, exits kept), then the DB, then the
		// resting entries are withdrawn (the AddOn also cancels them on the set).
		if err := tcpServer.SetRealAccountAuthFor(traderID, realAuthEntry(row.Account, false)); err != nil {
			logger.Warnf("api/account/select: real set exits-only for %s: %v", traderID, err)
		}
		if err := s.store.RealAccountAuth().SetState(traderID, store.RealAccountExitsOnly); err != nil {
			realStateWriteFailed(autoTrader, traderID, row.Account, "real entries stopped (switch to SIM refused, not flat)", err)
		}
		autoTrader.WithdrawRealAccountEntriesNow(time.Now())
		autoTrader.NotifyRealAccount(false, row.Account,
			fmt.Sprintf("Trader %s: real entries stopped on %s (exits only) and resting entry orders cancelled; switching to SIM was refused because %s. Flatten first, then switch.", traderID, row.Account, why))
		telemetry.IncGateBlock(traderID, "account_select_real_flatten_first")
		SafeConflictWithDetails(c,
			fmt.Sprintf("The REAL account %s is not flat (%s): new entries are stopped now, resting entry orders are cancelled and exits keep working — flatten first, then switch.", row.Account, why),
			"account.select.real_flatten_first", mapStringPairs("trader_id", traderID, "account", row.Account))
		return false
	}
	// Flat: entries off in memory first; the release (done + revoke) only once
	// the DB says done — a failed write keeps it exits-only and refuses.
	if err := tcpServer.SetRealAccountAuthFor(traderID, realAuthEntry(row.Account, false)); err != nil {
		logger.Warnf("api/account/select: real set exits-only for %s: %v", traderID, err)
	}
	if err := s.store.RealAccountAuth().SetState(traderID, store.RealAccountDone); err != nil {
		realStateWriteFailed(autoTrader, traderID, row.Account, "release of the real account", err)
		SafeInternalError(c, "release the real account", err)
		return false
	}
	_ = tcpServer.SetRealAccountAuthFor(traderID, nil)
	autoTrader.NotifyRealAccount(false, row.Account, fmt.Sprintf("Trader %s released the REAL account %s (flat). It is SIM-only again.", traderID, row.Account))
	return true
}

// releaseRealAccountForDelete is handleDeleteTrader's real-account step
// (review P3-7). check=true is the read-only pre-check BEFORE the delete: an
// active real row whose account is not provably flat refuses the delete
// ("flatten first" — exits would have no owner). check=false runs AFTER the
// delete succeeded: the AddOn set is revoked and the row moved to done (an
// UPDATE, never a DELETE). ok=false means the response was written.
func (s *Server) releaseRealAccountForDelete(c *gin.Context, traderID string, check bool) bool {
	row, err := s.store.RealAccountAuth().Get(traderID)
	if err != nil {
		if check {
			SafeInternalError(c, "read the real-account confirmation", err)
			return false
		}
		logger.Errorf("🔴 real account: trader %s deleted but its real-account row could not be read (%v) — release it by hand", traderID, err)
		return true
	}
	if row == nil || !row.Active() {
		return true
	}
	var at *trader.AutoTrader
	if t, terr := s.traderManager.GetTrader(traderID); terr == nil {
		at = t
	}
	srv := extractTCPServer(at)
	if check {
		if srv == nil {
			SafeConflictWithDetails(c,
				fmt.Sprintf("Trader %s holds the REAL account %s and the bot cannot see NinjaTrader for it — connect NT8 so the account can be seen flat, then delete.", traderID, row.Account),
				"trader.delete.real_unproven", mapStringPairs("trader_id", traderID, "account", row.Account))
			return false
		}
		if flat, why := accountFlatOnBroker(srv, row.Account); !flat {
			telemetry.IncGateBlock(traderID, "trader_delete_real_flatten_first")
			SafeConflictWithDetails(c,
				fmt.Sprintf("Trader %s holds the REAL account %s and it is not flat (%s) — flatten first, then delete.", traderID, row.Account, why),
				"trader.delete.real_flatten_first", mapStringPairs("trader_id", traderID, "account", row.Account))
			return false
		}
		return true
	}
	if t, terr := s.store.Trader().GetByID(traderID); terr == nil && t != nil {
		return true // the trader row still exists (not this user's, or not deleted): release nothing
	}
	if srv != nil {
		_ = srv.SetRealAccountAuthFor(traderID, nil)
	}
	if err := s.store.RealAccountAuth().SetState(traderID, store.RealAccountDone); err != nil {
		logger.Errorf("🔴 real account: trader %s deleted but its real-account row could not be released (%v) — it still reads active", traderID, err)
		return true
	}
	logger.Warnf("💵 real account: trader %s deleted — REAL account %s released (row done, AddOn set revoked)", traderID, row.Account)
	if at != nil {
		at.NotifyRealAccount(false, row.Account, fmt.Sprintf("Trader %s was deleted; the REAL account %s is released (flat). It is SIM-only again.", traderID, row.Account))
	}
	return true
}

// handleStopRealEntries — POST /api/account/real/stop?trader_id=. Turns new
// real entries OFF at once (running or not), cancels the account's RESTING
// entry orders (entries only), and keeps exits until flat. The in-memory stop
// is applied FIRST (review P3-5): a store failure is reported (500 + P0) and
// never re-enables entries.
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
	// 1. In memory first: the AddOn set's entry for this trader, if it has
	//    entries on, goes exits-only now — before any DB read or write.
	tcpServer := extractTCPServer(autoTrader)
	memAccount := ""
	if tcpServer != nil {
		for _, e := range tcpServer.RealAccountAuthSnapshot() {
			if e.TraderID != traderID {
				continue
			}
			memAccount = e.Account
			if e.Entries {
				if err := tcpServer.SetRealAccountAuthFor(traderID, realAuthEntry(e.Account, false)); err != nil {
					logger.Warnf("api/account/real/stop: AddOn set update for %s: %v", traderID, err)
				}
			}
		}
	}
	// 2. Resting real entries are withdrawn at once (the AddOn also cancels
	//    them when the set reaches it).
	autoTrader.WithdrawRealAccountEntriesNow(time.Now())
	// 3. The DB.
	row, err := s.store.RealAccountAuth().Get(traderID)
	if err != nil {
		realStateWriteFailed(autoTrader, traderID, memAccount, "real entries stopped (row could not be read)", err)
		SafeInternalError(c, "read the real-account confirmation", err)
		return
	}
	if row == nil || row.State != store.RealAccountConfirmed {
		if memAccount != "" {
			c.JSON(http.StatusOK, gin.H{"account": memAccount, "state": store.RealAccountExitsOnly, "message": "real entries stopped; exits keep working"})
			return
		}
		SafeConflictWithDetails(c, "This trader has no real account with entries on.", "account.real_stop.none", mapStringPairs("trader_id", traderID))
		return
	}
	if memAccount == "" && tcpServer != nil {
		// Not in the set yet (e.g. a failed seed): record it exits-only now.
		if err := tcpServer.SetRealAccountAuthFor(traderID, realAuthEntry(row.Account, false)); err != nil {
			logger.Warnf("api/account/real/stop: AddOn set update for %s: %v", traderID, err)
		}
	}
	if err := s.store.RealAccountAuth().SetState(traderID, store.RealAccountExitsOnly); err != nil {
		realStateWriteFailed(autoTrader, traderID, row.Account, "real entries stopped", err)
		SafeInternalError(c, "stop real entries", err)
		return
	}
	autoTrader.NotifyRealAccount(false, row.Account, fmt.Sprintf("Trader %s: new REAL entries stopped on %s by the owner; resting entry orders cancelled. Exits keep working until flat.", traderID, row.Account))
	c.JSON(http.StatusOK, gin.H{"account": row.Account, "state": store.RealAccountExitsOnly, "message": "real entries stopped; resting entries cancelled; exits keep working"})
}
