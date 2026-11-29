package ninjatrader

// Real NT8 account per trader (owner order 2026-11-29). The SIM-only predicate
// (AccountTradeableFromList / isAccountTradeable / IsAccountTradeable) is NOT
// changed: the installation gate and the account list keep reading it. The
// ORDER paths read two new predicates instead:
//
//	entryAccountOK  placeEntryWith, placeLimitEntry, placeStopEntry
//	exitAccountOK   PlaceProtectiveStopIf
//
// Closes, stop moves, bracket modifies and cancels carry no account gate today
// and stay ungated in Go (the AddOn decides them): exits are never blocked.
//
// A non-SIM entry passes ONLY when every one of these holds (else refused,
// named, and the owner is told):
//
//  1. VL_REAL_ACCOUNTS=on (the exact word; unset = OFF — the feature ships off)
//  2. the account is the trader's bound account AND confirmed for THIS trader
//     (the typed-name confirmation, sent to the AddOn as real_account_auth)
//  3. entries are on for it (not exits_only)
//  4. NT_ALLOWED_ACCOUNTS is set and names it (required for a real account)
//  5. the AddOn acked the current set on the current connection
//  6. the AddOn build proves MinAddonBuildRealAccount (the second wall)
//  7. a FRESH positions frame shows the account flat (never add, never flip)
//  8. 1 ≤ qty ≤ VL_REAL_MAX_CONTRACTS (default 1) and ≤ the AddOn's max_qty,
//     whole contracts only — over the cap is REFUSED, never resized
//  9. the strategy policy (trader package) passes: guardrails + daily loss
//     enforced with a $ limit, the mode's explicit cap, the broker-truth P&L
//     above -limit. No policy installed = refused (fail closed).

import (
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
	"time"

	"vl/config"
	ntwire "vl/provider/ninjatrader"
)

// realPositionsFreshFor is how old the positions frame of a real account may
// be when an entry is judged. The AddOn re-sends every account's positions on
// each 30 s heartbeat and on every change.
const realPositionsFreshFor = 75 * time.Second

// RealAccountsOn reports the kill switch: real entries need the exact word
// "on" (case-insensitive). Unset, "off" or anything else = OFF. Exits ignore it.
func RealAccountsOn() bool {
	return strings.EqualFold(strings.TrimSpace(os.Getenv("VL_REAL_ACCOUNTS")), "on")
}

// RealMaxContracts is the hard contract ceiling for one real entry
// (VL_REAL_MAX_CONTRACTS). Unset, unparsable or < 1 = 1.
func RealMaxContracts() int {
	n, err := strconv.Atoi(strings.TrimSpace(os.Getenv("VL_REAL_MAX_CONTRACTS")))
	if err != nil || n < 1 {
		return 1
	}
	return n
}

// RealEntryPolicy is the strategy-side precondition check for a real entry
// (installed by the trader package's wireRealAccount). nil = refuse.
type RealEntryPolicy func(qty float64) error

// SetRealEntryPolicy installs the strategy precondition check.
func (t *TCPTrader) SetRealEntryPolicy(p RealEntryPolicy) {
	t.mu.Lock()
	t.realPolicy = p
	t.mu.Unlock()
}

// SetRealRefusalSink installs the owner notice for a refused real order.
func (t *TCPTrader) SetRealRefusalSink(f func(account, what, reason string)) {
	t.mu.Lock()
	t.realRefusalSink = f
	t.mu.Unlock()
}

func (t *TCPTrader) realIdentity() (bound, traderID string, policy RealEntryPolicy, sink func(string, string, string)) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.boundAccount, t.traderID, t.realPolicy, t.realRefusalSink
}

// liveAccountKind: found and whether SIM, from the wire's LIVE list.
func (t *TCPTrader) liveAccountKind(name string) (found, isSim bool) {
	accts, _ := t.server.GetAccountsList()
	for _, a := range accts {
		if a.Name == name {
			return true, a.IsSim
		}
	}
	return false, false
}

func notTradeableErr(what, name string) error {
	return fmt.Errorf("ninjatrader/tcp: refusing %s — account %q is not tradeable (not on allow-list / not SIM)", what, name)
}

// entryAccountOK is the account gate of the three ENTRY sends.
func (t *TCPTrader) entryAccountOK(name, what string, qty float64) error {
	if t.isAccountTradeable(name) {
		return nil // SIM + allow-list: byte-identical to before
	}
	found, isSim := t.liveAccountKind(name)
	if !found || isSim {
		return notTradeableErr(what, name) // unknown, or a SIM off the allow-list
	}
	if _, confirmed := t.server.RealAccountAuthFor(name); !confirmed {
		// A non-SIM account the owner never confirmed: the SIM-only refusal,
		// word for word as before (not a "real entry refused" event).
		return notTradeableErr(what, name)
	}
	reason := t.realEntryRefusal(name, qty)
	if reason == "" {
		return nil
	}
	_, _, _, sink := t.realIdentity()
	if sink != nil {
		sink(name, what, reason)
	}
	return fmt.Errorf("ninjatrader/tcp: refusing %s — REAL account %q: %s [guard=real_account]", what, name, reason)
}

// realEntryRefusal returns "" when a real entry may be sent, else the reason.
func (t *TCPTrader) realEntryRefusal(name string, qty float64) string {
	bound, traderID, policy, _ := t.realIdentity()
	if !RealAccountsOn() {
		return "real accounts are switched off (VL_REAL_ACCOUNTS is not \"on\")"
	}
	auth, ok := t.server.RealAccountAuthFor(name)
	if !ok || name != bound {
		return "not confirmed for this trader's bound account (type the account name in the account picker to confirm)"
	}
	if traderID == "" || auth.TraderID != traderID {
		return fmt.Sprintf("confirmed for another trader (%s), not this one", auth.TraderID)
	}
	if !auth.Entries {
		return "exits only — new entries are stopped for this real account"
	}
	allowed := false
	for _, a := range config.Get().AllowedNTAccounts {
		if a == name {
			allowed = true
			break
		}
	}
	if !allowed {
		return "NT_ALLOWED_ACCOUNTS must be set and name the real account"
	}
	if !t.server.RealAccountAuthAcked() {
		return "the AddOn has not acked the current real-account set on this connection"
	}
	if bid := t.server.FarSideBuildID(); !ntwire.FarSideProven(bid, ntwire.MinAddonBuildRealAccount) {
		return fmt.Sprintf("AddOn build %s does not prove real-account support (need ≥ %s)", ntwire.BuildIDForLog(bid), ntwire.MinAddonBuildRealAccount)
	}
	positions, received, _, havePos := t.server.PositionsForExecutionReceipt(name, "")
	if !havePos {
		return "no positions frame for the real account yet — flat is unproven"
	}
	if age := time.Since(received); received.IsZero() || age > realPositionsFreshFor {
		return fmt.Sprintf("the positions frame is not fresh (%s old, need ≤ %s)", age.Round(time.Second), realPositionsFreshFor)
	}
	for _, p := range positions {
		if p.Quantity != 0 {
			return fmt.Sprintf("account not flat (%s %s %d) — a real entry never adds to or flips a position", p.Symbol, p.Side, p.Quantity)
		}
	}
	if qty < 1 || qty != math.Trunc(qty) {
		return fmt.Sprintf("qty %v is not a whole number of contracts ≥ 1", qty)
	}
	if limit := RealMaxContracts(); qty > float64(limit) {
		return fmt.Sprintf("qty %.0f is over VL_REAL_MAX_CONTRACTS=%d — refused, never resized", qty, limit)
	}
	if auth.MaxQty < 1 || qty > float64(auth.MaxQty) {
		return fmt.Sprintf("qty %.0f is over the AddOn max_qty %d — refused, never resized", qty, auth.MaxQty)
	}
	if policy == nil {
		return "no real-entry policy installed (fail closed)"
	}
	if err := policy(qty); err != nil {
		return err.Error()
	}
	return ""
}

// exitAccountOK is the account gate of PlaceProtectiveStopIf. The kill switch,
// the ack, the build and the limits are NOT read: an exit is never blocked by
// them. A real account must be the trader's own confirmed one (confirmed or
// exits_only), and its last positions frame (any age) must show it NOT flat —
// a standalone stop on a flat account would open a position.
func (t *TCPTrader) exitAccountOK(name, what string) error {
	if t.isAccountTradeable(name) {
		return nil
	}
	bound, traderID, _, _ := t.realIdentity()
	auth, ok := t.server.RealAccountAuthFor(name)
	if !ok || name != bound || traderID == "" || auth.TraderID != traderID {
		return notTradeableErr(what, name)
	}
	positions, _, _, havePos := t.server.PositionsForExecutionReceipt(name, "")
	open := false
	for _, p := range positions {
		if p.Quantity != 0 {
			open = true
			break
		}
	}
	if !havePos || !open {
		return fmt.Errorf("ninjatrader/tcp: refusing %s — REAL account %q shows flat (or no positions frame): a standalone stop on a flat real account could open a position [guard=real_account]", what, name)
	}
	return nil
}

// RealAccountFlatForUpdate reports a confirmed real account of THIS trader
// that NT8 shows flat with no working orders — the one non-SIM account the
// installation gate's sim_accounts leg accepts. READ-ONLY; never an order path.
// traderID is the owning AutoTrader's id (the gate's own key; the TCPTrader
// learns its id only at StartCloseSync).
func (t *TCPTrader) RealAccountFlatForUpdate(name, traderID string) (bool, string) {
	if t == nil || t.server == nil {
		return false, "no server"
	}
	bound, _, _, _ := t.realIdentity()
	auth, ok := t.server.RealAccountAuthFor(name)
	if !ok || name != bound || traderID == "" || auth.TraderID != traderID {
		return false, "not a confirmed real account of this trader"
	}
	positions, _, _, havePos := t.server.PositionsForExecutionReceipt(name, "")
	if !havePos {
		return false, "no positions frame"
	}
	for _, p := range positions {
		if p.Quantity != 0 {
			return false, fmt.Sprintf("holds %s %s %d", p.Symbol, p.Side, p.Quantity)
		}
	}
	if snap, ok := t.server.OrderSnapshots().Latest(name); ok {
		if n := len(snap.WorkingOrders()); n > 0 {
			return false, fmt.Sprintf("%d working order(s)", n)
		}
	}
	return true, "confirmed real account, flat"
}
