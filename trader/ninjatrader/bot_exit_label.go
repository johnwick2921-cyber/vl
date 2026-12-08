package ninjatrader

import (
	"strconv"
	"strings"
	"sync"
	"time"

	ntwire "vl/provider/ninjatrader"
	"vl/store"
)

// ── P1-B (audit 2026-12-07): LABEL THE BOT'S OWN CLOSE-AT-MARKET EXITS ──────
//
// The AddOn names an exit from the ORDER that filled: "-sl" → "sl", "-tp" →
// "tp", anything else (an Account.Flatten's "Close" order) → "manual". So when
// the mentor exit drive closed a leg at market itself, the row was booked
// close_reason='manual' and the trade alert said "manual / flatten" — rows
// 1900/1901 (12-06 19:52 CT, −$34 each) read as if the owner had flattened
// them by hand. Nothing on the wire can say "the bot did this", so the Go side
// that SENDS the exit records the expectation and the close-sync that RECEIVES
// the broker's receipt stamps the stored cause (store.CloseReasonBotExit).
//
// The broker's own word is never rewritten: the receipt's Reason stays "tp" /
// "manual" (it is part of the receipt identity and of ApplyNT8Exit's entry-
// lineage check). Only the STORED cause (store.NT8ExitReceipt.Cause) changes.
//
// Two expectation kinds, each consumed by the first receipt it matches:
//   - a LEG exit (the leg's own TP re-priced through the market): keyed
//     account + signal id + wire leg; matches a "tp" receipt for that leg.
//   - a SIDE close (close_position at market = Flatten): keyed account +
//     symbol + side; matches a "manual" receipt on that side.
// An expectation older than botExitLabelTTL is ignored (and swept): a later
// human flatten on the same side is never mislabelled.

// botExitLabelTTL bounds how long a sent bot exit may wait for its receipt.
const botExitLabelTTL = 2 * time.Minute

var botExitLabels = struct {
	mu sync.Mutex
	m  map[string]time.Time
}{m: map[string]time.Time{}}

func botLegExitKey(account, signalID string, leg int) string {
	return "leg|" + strings.TrimSpace(account) + "|" + strings.TrimSpace(signalID) + "|" + strconv.Itoa(leg)
}

func botSideCloseKey(account, symbol, side string) string {
	return "side|" + strings.TrimSpace(account) + "|" + strings.ToUpper(strings.TrimSpace(symbol)) + "|" + strings.ToLower(strings.TrimSpace(side))
}

func noteBotExit(key string, now time.Time) {
	botExitLabels.mu.Lock()
	defer botExitLabels.mu.Unlock()
	for k, at := range botExitLabels.m {
		if now.Sub(at) > botExitLabelTTL {
			delete(botExitLabels.m, k)
		}
	}
	botExitLabels.m[key] = now
}

// takeBotExit consumes a live expectation; false when absent or expired.
func takeBotExit(key string, now time.Time) bool {
	botExitLabels.mu.Lock()
	defer botExitLabels.mu.Unlock()
	at, ok := botExitLabels.m[key]
	if !ok {
		return false
	}
	delete(botExitLabels.m, key)
	return now.Sub(at) <= botExitLabelTTL
}

// NoteBotLegExit records that the bot itself is exiting ONE wire leg of a
// signal (wire 0 = the single bracket) by re-pricing the leg's own TP through
// the market. Call it BEFORE the frame is sent (the fill can beat the return).
func (t *TCPTrader) NoteBotLegExit(signalID string, leg int) {
	if t == nil || strings.TrimSpace(signalID) == "" || leg < 0 || leg > 3 {
		return
	}
	noteBotExit(botLegExitKey(t.boundAccount, signalID, leg), time.Now())
}

// NoteBotSideClose records that the bot itself is closing the account's whole
// `side` at market (close_position without a limit → Flatten).
func (t *TCPTrader) NoteBotSideClose(side string) {
	if t == nil {
		return
	}
	s := strings.ToLower(strings.TrimSpace(side))
	if s != "long" && s != "short" {
		return
	}
	noteBotExit(botSideCloseKey(t.boundAccount, t.symbol, s), time.Now())
}

// botExitCause returns the STORED cause for a receipt: store.CloseReasonBotExit
// when the receipt answers an exit the bot itself sent, else "" (the broker's
// own word decides, store.ExitCauseFromBroker).
func botExitCause(p ntwire.PositionClosePayload, symbol string, now time.Time) string {
	switch strings.ToLower(strings.TrimSpace(p.ExitReason)) {
	case "tp":
		if takeBotExit(botLegExitKey(p.Account, p.SignalID, p.Leg), now) {
			return store.CloseReasonBotExit
		}
	case "manual":
		if takeBotExit(botSideCloseKey(p.Account, symbol, p.PositionSide), now) {
			return store.CloseReasonBotExit
		}
	}
	return ""
}
