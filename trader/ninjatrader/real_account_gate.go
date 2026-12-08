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
//  1. VL_REAL_ACCOUNTS=on (the exact lowercase word, surrounding whitespace
//     trimmed; "ON", "On", "1", "true" and unset are OFF — the feature ships off)
//  2. the account is the trader's bound account AND confirmed for THIS trader
//     (the typed-name confirmation, sent to the AddOn as real_account_auth)
//  3. entries are on for it (not exits_only)
//     3b. the CME trading date's calendar row is "normal", and no early close
//     is within 30 min (RealCalendarRefusal, release/combined-1130). This
//     refusal is by design, so its notice is the calendar sink (log + at most
//     one P2 per CT day, final review P3-5), not the P0 refusal sink.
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
	"vl/kernel"
	ntwire "vl/provider/ninjatrader"
)

// realAllowedAccounts is NT_ALLOWED_ACCOUNTS as the real-entry gate reads it.
// A package seam so the gate's tests can state the allow-list WITHOUT calling
// config.Init() — which rewrites process globals (config.global,
// telemetry.ErrorAnnounceFunc) that other tests' fill goroutines read: the
// -race gate caught exactly that on 288d3cd2c (TestRealAccountOpenWithBracket…).
var realAllowedAccounts = func() []string { return config.Get().AllowedNTAccounts }

// realGateNow is the clock the real-entry gate judges the CME calendar at
// (release/combined-1130). A seam so the gate's tests judge a CME date at a
// clock they control; production reads the wall clock.
var realGateNow = time.Now

// realEarlyCloseLead: no new real entry in the last 30 minutes before ANY
// early close (release/combined-1130).
const realEarlyCloseLead = 30 * time.Minute

// RealCalendarRefusal is the CME-calendar leg of the real-entry gate
// (release/combined-1130, owner rule): a real ENTRY is sent only on a trading
// date whose calendar row is "normal". A shortened / early-close date, a
// holiday morning (Good Friday 2026 halts 08:15), a closure, an evening that
// belongs to such a date (the row is the TRADING date's, CMETradingDateKey),
// an unreadable close and a year the calendar does not cover all refuse —
// unknown is never read as normal. Inside the last 30 minutes before any
// early close the refusal names that instead. Exits never read this (the
// early-close flat on a real account must pass); SIM never reaches it.
// "" = a normal date.
func RealCalendarRefusal(now time.Time) string {
	for _, probe := range []time.Time{now, now.Add(realEarlyCloseLead)} {
		st := kernel.SessionStateAt(probe)
		if st.Class == kernel.SessionShortened && st.HasClose && !now.Before(st.Close.Add(-realEarlyCloseLead)) {
			return fmt.Sprintf("CME early close at %s CT (%s, trading date %s) — no new real-account entries in the last 30 min before an early close",
				kernel.CloseHHMMCT(st.Close), st.Name, st.Date)
		}
	}
	st := kernel.SessionStateAt(now)
	if !st.YearCovered {
		return fmt.Sprintf("the CME session calendar does not cover trading date %s — a real entry needs a normal CME session, and an unchecked year is not one", st.Date)
	}
	if st.Class == kernel.SessionNormal {
		return ""
	}
	what := strings.ToUpper(string(st.Class))
	switch {
	case st.Class == kernel.SessionShortened && st.HasClose:
		what += ", closes " + kernel.CloseHHMMCT(st.Close) + " CT"
	case st.CloseUnreadable:
		what += ", close time unreadable"
	}
	name := st.Name
	if name == "" {
		name = "calendar row"
	}
	return fmt.Sprintf("trading date %s is not a normal CME session (%s: %s) — no new real-account entries on a shortened, early-close or holiday date",
		st.Date, name, what)
}

// realPositionsFreshFor is how old the positions frame of a real account may
// be when an entry is judged. The AddOn re-sends every account's positions on
// each 30 s heartbeat and on every change.
const realPositionsFreshFor = 75 * time.Second

// RealAccountsOn reports the kill switch: real entries need the exact
// lowercase word "on" (surrounding whitespace trimmed — review P3-1, strict).
// Unset, "off", "ON", "On", "1", "true" or anything else = OFF. Exits ignore it.
func RealAccountsOn() bool {
	return strings.TrimSpace(os.Getenv("VL_REAL_ACCOUNTS")) == "on"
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

// SetRealCalendarRefusalSink installs the notice for a CME-calendar refusal
// of a real entry (final review P3-5). The calendar rule refuses BY DESIGN —
// a real account on a date that is not "normal", or in the last 30 min before
// an early close — so it is not an incident: the trader package logs it and
// raises at most one P2 per CT day. It never reaches the P0 refusal sink.
// nil = no notice (the refusal itself still stands and is returned).
func (t *TCPTrader) SetRealCalendarRefusalSink(f func(account, what, reason string)) {
	t.mu.Lock()
	t.realCalendarSink = f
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
	reason, calendar := t.realEntryRefusal(name, qty)
	if reason == "" {
		return nil
	}
	_, _, _, sink := t.realIdentity()
	if calendar {
		// Final review P3-5: by design, not an incident — the calendar notice
		// (log + at most one P2 per CT day), never the P0 refusal sink.
		t.mu.Lock()
		sink = t.realCalendarSink
		t.mu.Unlock()
	}
	if sink != nil {
		sink(name, what, reason)
	}
	return fmt.Errorf("ninjatrader/tcp: refusing %s — REAL account %q: %s [guard=real_account]", what, name, reason)
}

// realEntryRefusal returns "" when a real entry may be sent, else the reason;
// calendar is true when the reason is the CME-calendar leg (RealCalendarRefusal).
func (t *TCPTrader) realEntryRefusal(name string, qty float64) (reason string, calendar bool) {
	bound, traderID, policy, _ := t.realIdentity()
	if !RealAccountsOn() {
		return "real accounts are switched off (VL_REAL_ACCOUNTS is not \"on\")", false
	}
	auth, ok := t.server.RealAccountAuthFor(name)
	if !ok || name != bound {
		return "not confirmed for this trader's bound account (type the account name in the account picker to confirm)", false
	}
	if traderID == "" || auth.TraderID != traderID {
		return fmt.Sprintf("confirmed for another trader (%s), not this one", auth.TraderID), false
	}
	if !auth.Entries {
		return "exits only — new entries are stopped for this real account", false
	}
	if why := RealCalendarRefusal(realGateNow()); why != "" {
		return why, true
	}
	allowed := false
	for _, a := range realAllowedAccounts() {
		if a == name {
			allowed = true
			break
		}
	}
	if !allowed {
		return "NT_ALLOWED_ACCOUNTS must be set and name the real account", false
	}
	if !t.server.RealAccountAuthAcked() {
		return "the AddOn has not acked the current real-account set on this connection", false
	}
	if bid := t.server.FarSideBuildID(); !ntwire.FarSideProven(bid, ntwire.MinAddonBuildRealAccount) {
		return fmt.Sprintf("AddOn build %s does not prove real-account support (need ≥ %s)", ntwire.BuildIDForLog(bid), ntwire.MinAddonBuildRealAccount), false
	}
	positions, received, _, havePos := t.server.PositionsForExecutionReceipt(name, "")
	if !havePos {
		return "no positions frame for the real account yet — flat is unproven", false
	}
	if age := time.Since(received); received.IsZero() || age > realPositionsFreshFor {
		return fmt.Sprintf("the positions frame is not fresh (%s old, need ≤ %s)", age.Round(time.Second), realPositionsFreshFor), false
	}
	for _, p := range positions {
		if p.Quantity != 0 {
			return fmt.Sprintf("account not flat (%s %s %d) — a real entry never adds to or flips a position", p.Symbol, p.Side, p.Quantity), false
		}
	}
	if qty < 1 || qty != math.Trunc(qty) {
		return fmt.Sprintf("qty %v is not a whole number of contracts ≥ 1", qty), false
	}
	if limit := RealMaxContracts(); qty > float64(limit) {
		return fmt.Sprintf("qty %.0f is over VL_REAL_MAX_CONTRACTS=%d — refused, never resized", qty, limit), false
	}
	if auth.MaxQty < 1 || qty > float64(auth.MaxQty) {
		return fmt.Sprintf("qty %.0f is over the AddOn max_qty %d — refused, never resized", qty, auth.MaxQty), false
	}
	if policy == nil {
		return "no real-entry policy installed (fail closed)", false
	}
	if err := policy(qty); err != nil {
		return err.Error(), false
	}
	return "", false
}

// exitAccountOK is the account gate of PlaceProtectiveStopIf. The kill switch,
// the ack, the build and the limits are NOT read: an exit is never blocked by
// them. A real account must be the trader's own confirmed one (confirmed or
// exits_only), and its last positions frame (any age) must show it NOT flat —
// a standalone stop on a flat account would open a position. Reduce-only
// (review P2-3): the stop's qty may not exceed the qty NT8 shows held on the
// stop's side for that instrument — a needed stop (qty ≤ held) always passes.
// The AddOn re-checks the same rule and also counts the stops already working.
func (t *TCPTrader) exitAccountOK(name, what, symbol, side string, qty int) error {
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
	held := realHeldQty(positions, symbol, side)
	if held <= 0 || qty > held {
		return fmt.Errorf("ninjatrader/tcp: refusing %s — REAL account %q holds %d %s %s; a stop for %d would exceed it (reduce-only: a stop larger than the position opens the other side) [guard=real_account]",
			what, name, held, rootSymbol(symbol), strings.ToLower(side), qty)
	}
	return nil
}

// realHeldQty is the qty NT8 shows held on `side` for the instrument root of
// `symbol` (case-insensitive; "MNQ 12-26" and "MNQ" are one root).
func realHeldQty(positions []ntwire.OpenPosition, symbol, side string) int {
	want, wantSide := rootSymbol(symbol), strings.ToLower(strings.TrimSpace(side))
	n := 0
	for _, p := range positions {
		if rootSymbol(p.Symbol) != want || strings.ToLower(strings.TrimSpace(p.Side)) != wantSide {
			continue
		}
		q := p.Quantity
		if q < 0 {
			q = -q
		}
		n += q
	}
	return n
}

func rootSymbol(s string) string {
	f := strings.Fields(strings.ToUpper(s))
	if len(f) == 0 {
		return ""
	}
	return f[0]
}

// RealAccountFlatForUpdate reports a confirmed real account of THIS trader
// that NT8 shows flat with no working orders — the one non-SIM account the
// installation gate's sim_accounts leg accepts. READ-ONLY; never an order path.
// traderID is the owning AutoTrader's id (the gate's own key; the TCPTrader
// learns its id only at StartCloseSync).
//
// Both halves need FRESH evidence (review P2-4): the positions frame and the
// order book must each have been RECEIVED within maxAge (the caller passes
// the ≤ 2 × order-snapshot-interval book law, trader.SnapshotMaxAge). A
// missing or stale one is NOT flat — fail closed, never "nothing seen = flat".
func (t *TCPTrader) RealAccountFlatForUpdate(name, traderID string, maxAge time.Duration) (bool, string) {
	if t == nil || t.server == nil {
		return false, "no server"
	}
	bound, _, _, _ := t.realIdentity()
	auth, ok := t.server.RealAccountAuthFor(name)
	if !ok || name != bound || traderID == "" || auth.TraderID != traderID {
		return false, "not a confirmed real account of this trader"
	}
	return RealAccountFlatOnBroker(t.server, name, maxAge, time.Now())
}

// RealAccountFlatOnBroker is the ONE broker-truth "flat with no working
// orders" check for a real account (Update gate, account picker, release on
// delete): a positions frame AND an order book for the account, each received
// within maxAge of now; no non-zero position; no working order. Missing or
// stale evidence is NOT flat.
func RealAccountFlatOnBroker(srv *ntwire.TCPServer, name string, maxAge time.Duration, now time.Time) (bool, string) {
	if srv == nil {
		return false, "no server"
	}
	positions, received, _, havePos := srv.PositionsForExecutionReceipt(name, "")
	if !havePos {
		return false, "no positions frame from NT8 for " + name + " — flat is unproven"
	}
	if received.IsZero() || now.Sub(received) > maxAge {
		return false, fmt.Sprintf("the positions frame for %s is not fresh (%s old, need ≤ %s) — flat is unproven", name, ageText(received, now), maxAge)
	}
	for _, p := range positions {
		if p.Quantity != 0 {
			return false, fmt.Sprintf("%s holds %s %s %d", name, p.Symbol, p.Side, p.Quantity)
		}
	}
	snap, snapAt, haveSnap := srv.OrderSnapshots().LatestReceived(name)
	if !haveSnap {
		return false, "no order book from NT8 for " + name + " — no working orders is unproven"
	}
	if snapAt.IsZero() || now.Sub(snapAt) > maxAge {
		return false, fmt.Sprintf("the order book for %s is not fresh (%s old, need ≤ %s) — no working orders is unproven", name, ageText(snapAt, now), maxAge)
	}
	if n := len(snap.WorkingOrders()); n > 0 {
		return false, fmt.Sprintf("%s has %d working order(s)", name, n)
	}
	return true, "confirmed real account, flat"
}

func ageText(at, now time.Time) string {
	if at.IsZero() {
		return "never"
	}
	return now.Sub(at).Round(time.Second).String()
}
