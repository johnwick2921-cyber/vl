package trader

import (
	"fmt"
	"strings"
	"time"

	"vl/internal/ownerpush"
	"vl/kernel"
	"vl/store"
	ntTrader "vl/trader/ninjatrader"
)

// m432 (release #52) — OWNER PUSH for the ops alerts that matter while the bot
// cannot trade. The 2026-10-25 17:00 -> 2026-10-26 03:40 CT blind spell (NT8
// linked, its data connection off) raised FEED DOWN to the alert center and the
// log only; the owner heard about it from the CTO ~10 hours later. The same
// alerts now also go out as ONE outbound Telegram message per episode (see
// internal/ownerpush for the dedupe / rate limit / async / friend guarantees).
//
// Advisory only: the alert center row stays the authoritative record, and a
// push that is dropped (rate limit, queue full, no chat bound, friend
// instance) changes nothing about trading.

// alertKindBarHoleUnfilled — the P1 "NT8 has no history for this window" alert
// (item 2). An ops kind: it must reach the owner whatever the day-plan state.
const alertKindBarHoleUnfilled = "bar-hole-unfilled"

// alertKindCloseRejected - m442 #19: NT8 REFUSED an exit/flatten (a
// position_close_rejected frame). The position is still open; this used to be
// one log line and a counter. An ops kind: it must reach the owner whatever the
// day-plan state.
const alertKindCloseRejected = "position_close_rejected"

// closeRejectEpisodeGap: rejections of one (symbol, side) closer together than
// this are ONE episode (one P0 row, one push). The next decision cycle re-issues
// a rejected close, so a per-frame event id would mint a P0 per retry (the m438
// lesson: an event id is an EPISODE id, never a per-pass clock).
const closeRejectEpisodeGap = 15 * time.Minute

// alertKindStopMoveNotApplied - m442 #6: the mentor exit drive sent a stop move,
// NT8 did not apply it (the stop is wider than wanted). The P0 already existed
// (mentor_exit_drive.go, one per episode) but reached the alert center only.
const alertKindStopMoveNotApplied = "stop-move-not-applied"

// alertKindProtectionUnverified - m469: the protection reconciler could not
// verify a position's stop (positions unreadable, or no fresh broker book) for
// longer than protectionUnverifiedAlertAfter while a position is open. It used
// to be a WARN line only. An ops kind: it must reach the owner whatever the
// day-plan state.
const alertKindProtectionUnverified = "protection_unverified"

// alertKindProtectionHeld - look twice (2026-11-24): the reconciler sees a naked
// position but may not act yet (the evidence never settled for 35 s, or our own
// ledger says that position just closed). The owner must look.
const alertKindProtectionHeld = "protection_held"

// alertKindProtectionTwoRows - look twice (2026-11-24): NT8 reports two rows of
// one symbol and side (two contract months); the wire carries no month.
const alertKindProtectionTwoRows = "protection_two_rows"

// alertKindOwnReverse - look twice C (2026-11-24): an exit filled more contracts
// than were open and NT8 now holds the opposite side (11-19: -1207.00).
const alertKindOwnReverse = "own_reverse"

// ownerPushClock is the instant the feed-down CME-open leg is judged at; a var
// so the pins are not hostage to the wall clock (the CME daily break / weekend
// would otherwise make a green test red).
var ownerPushClock = time.Now

// ownerPushKind reports the alert kinds pushed to the owner. Anything else keeps
// the in-app surface only (no external-push for plan-content alerts). Every P0
// kind the trader package emits is either here or in the census's notPushed
// list with its reason (owner_push_census_test.go) - a new P0 in neither fails.
func ownerPushKind(level, kind string) bool {
	switch kind {
	case "feed-down",
		"trader_down_no_evaluator",
		"dead_man_reconcile_stuck",
		"unprotected_position",
		"protection_partial",
		"protection_pending_stuck",
		"protection_over_covered",
		alertKindProtectionUnverified, // m469: a position open and its protection unreadable for too long
		alertKindProtectionHeld,       // look-twice: naked, and held for 35 s / our own ledger says it closed
		alertKindProtectionTwoRows,    // look-twice: two contract months of one symbol and side
		alertKindOwnReverse,           // look-twice: our own close opened a reverse position
		alertKindCloseRejected,
		alertKindStopMoveNotApplied,
		alertKindNT8LinkDown, // NT8 TCP link down on a calendar-closed day the weekly schedule calls open
		alertKindContractMismatch, // contract roll: bars and orders on different contracts (entries refused)
		// m469: the 11-03..11-06 402 outage never reached the owner. The AI
		// outage, the daily-loss trip, an untracked live position and a panic
		// (the trader is frozen for new entries) are all "the bot cannot trade".
		"ai-payment",
		"ai-failing",
		"daily-loss",
		"untracked-position",
		"trader_panic",
		"goroutine_panic",
		// Real account (2026-11-29): confirmed, entries stopped, entry refused.
		alertKindRealOn, alertKindRealOff, alertKindRealRefused:
		return level == "P0"
	case alertKindBarHoleUnfilled:
		return true
	case alertKindRealCalendar:
		// Final review P3-5: the real-account calendar refusal is by design,
		// so it is an INFO push — P2 only, and the alert's event id
		// (account|CT day) makes it at most one per account per CT day.
		return level == "P2"
	}
	return false
}

// ownerPushKey is the dedupe key. Feed-down and the bar-hole notice describe
// the MARKET DATA, not a trader: every trader on the box raises its own row for
// the same episode, but the owner is told once. The rest are per-trader facts.
func ownerPushKey(a *store.AlertDB) string {
	switch a.Kind {
	case "feed-down", alertKindBarHoleUnfilled, alertKindNT8LinkDown, alertKindContractMismatch:
		return a.Kind + "|" + a.EventID
	}
	return a.Kind + "|" + a.TraderID + "|" + a.EventID
}

// maybeOwnerPush is called by emitAlert for a NEWLY WRITTEN alert row (a
// store-deduped repeat never reaches it). Non-blocking by construction.
func (at *AutoTrader) maybeOwnerPush(a *store.AlertDB, now time.Time) {
	if !ownerPushKind(a.Level, a.Kind) {
		return
	}
	// Feed-down is only news while CME is open: the weekend / daily break is
	// not an outage (checkFeedDown already gates on it; this is the second leg).
	// nt8-link-down is deliberately NOT gated here: it exists exactly for the
	// calendar-closed day (its producer applies the weekly-schedule rule).
	if a.Kind == "feed-down" && !kernel.IsCMEOpen(now) {
		return
	}
	text := fmt.Sprintf("🚨 vl %s — %s", a.Level, strings.TrimSpace(a.Title))
	if b := strings.TrimSpace(a.Body); b != "" {
		text += "\n" + b
	}
	if a.Kind != "feed-down" && a.Kind != alertKindBarHoleUnfilled && a.Kind != alertKindNT8LinkDown && a.Kind != alertKindContractMismatch && a.TraderID != "" {
		text += "\n(trader " + at.ownerPushTraderLabel() + ")"
	}
	// m438: the trader ids on this box are 65-74 characters, which Scrub (rightly)
	// redacts as token-shaped; a body that quotes the id would read "[redacted]".
	// Say WHICH trader by its display name instead — before Scrub runs.
	if a.TraderID != "" {
		text = strings.ReplaceAll(text, a.TraderID, at.ownerPushTraderLabel())
	}
	ownerpush.Push(ownerPushKey(a), text)
}

// ownerPushTraderLabel names this trader for a phone message: its display NAME
// (never a secret), else the id's short form. The raw id is 65-74 characters and
// is redacted by the push scrubber.
func (at *AutoTrader) ownerPushTraderLabel() string {
	if n := strings.TrimSpace(at.name); n != "" {
		return n
	}
	return shortID(at.id)
}

// ownerPushFeedBack tells the owner the feed returned, once per episode. m467:
// with the spell's start known it says HOW LONG the bot was blind (the BACK is
// then the whole story, so a FEED DOWN still held - e.g. by a network outage -
// can be withdrawn without the owner losing the fact of the outage).
func ownerPushFeedBack(episodeID string, newestBarAge time.Duration, since, now time.Time) {
	// m438: a FEED DOWN message still held by the budget is no longer news once
	// the feed is back — withdraw it so it is never delivered after the BACK.
	ownerpush.Cancel("feed-down|" + episodeID)
	text := fmt.Sprintf("✅ vl — NT8 bar feed is BACK (newest bar %s old). Bars are flowing again; trading can resume.",
		newestBarAge.Round(time.Second))
	if !since.IsZero() && now.After(since) {
		text = fmt.Sprintf("✅ vl — NT8 bar feed is BACK after %s (down since %s CT, back %s CT, any CME-closed time included). While it was down no new entry could be placed and the planner did not run. Bars are flowing again (newest bar %s old); trading can resume.",
			spanHM(now.Sub(since)), kernel.TableTimeCT(since), kernel.ClockCT(now), newestBarAge.Round(time.Second))
	}
	ownerpush.Push("feed-back|"+episodeID, text)
}

// unfilledHolesFn is the tracker read (ntTrader.UnfilledHolesFeeding); a var so
// the trader-side pin can feed it without a socket fixture. The read's own
// pins (feeding live bars, calendar, symbol, budget spent) live in
// trader/ninjatrader/bar_holes_unfilled_owner_test.go.
var unfilledHolesFn = ntTrader.UnfilledHolesFeeding

// reaskText renders the tracker's slow re-request horizon ("about 2 hours").
func reaskText(d time.Duration) string {
	if d <= 0 {
		return "for a while"
	}
	if d%time.Hour == 0 {
		h := int(d / time.Hour)
		if h == 1 {
			return "for about 1 hour"
		}
		return fmt.Sprintf("for about %d hours", h)
	}
	return fmt.Sprintf("for about %d minutes", int(d.Round(time.Minute)/time.Minute))
}

// unfilledHoleBody is the owner's instruction, in plain words. It must stay TRUE
// for as long as the alert is the owner's latest word (m438): the tracker's slow
// re-requests are capped IN TOTAL (UnfilledHole.ReaskHorizon after the alert), so
// the reload instruction names that horizon and the restart that is needed after it.
func unfilledHoleBody(h ntTrader.UnfilledHole) string {
	if h.OutsideReplay && h.ReplayDisagreed == 0 {
		// m444 (review round 2): a RETIRED hole is further back than the deepest
		// replay the bot can take in (DeepHoleMaxBarsBack 1m bars: the replay-hold
		// keeps 5000 rows per fetch, so a longer replay loses its OLDEST rows —
		// exactly this span). A reload in NT8 or a bot restart (last 2000 bars)
		// cannot put it in the store, so the message instructs neither; it says
		// so and says when it clears. Round 1 retired holes the deep path COULD
		// reach (the 10-26 one); those now get deep asks and never get this text.
		return fmt.Sprintf("MISSING BARS: %s %s, %d min — the bot's %s 1-minute store has no bars for that window and it is further back than the bot can re-read from NT8 (a replay is limited to the last %d 1m bars, about 3.5 CME sessions), so it will stay missing in the 1m store: a reload or a restart will not put it back. The 3m/5m bars are not affected. It stays listed on the dashboard until it leaves the gap-audit window (7 CME sessions by default).",
			h.Symbol, h.Window, h.Missing, h.Symbol, ntTrader.DeepHoleMaxBarsBack)
	}
	if h.ReplayDisagreed > 0 {
		// A replay that DISAGREED with live minutes was held out of the store as
		// another price scale: reloading history is the wrong first move.
		return fmt.Sprintf("The %s 1-minute bars for %s are still missing after %d re-requests, and %d NT8 replay(s) were rejected as another price scale. Read the bot log's scale lines before reloading NinjaTrader history.",
			h.Symbol, h.Window, h.Attempts, h.ReplayDisagreed)
	}
	if h.Deep {
		// older than NT8's standard replay: the bot's asks were DEEP 1m ones, and
		// a bot restart (last 2000 1m bars) does not reach the hole.
		return fmt.Sprintf("MISSING BARS: %s %s, %d min — %s. NT8 has no %s history for %s, even for the deep 1-minute request the bot made (this hole is older than NT8's standard replay; up to %d bars asked). In NinjaTrader: open an %s 1-minute chart, right-click, Reload All Historical Data. The bot re-asks NT8 (deep) about every %d minutes %s and picks the reload up on its next ask; if you reload later than that, a bot restart will NOT reach this hole — use the bar-arbiter backfill instead (POST /api/nt/bar-arbiter, action backfill, timeframe 1m, bars_back %d — more than that loses its oldest rows). You will get a second message when it stops re-asking.",
			h.Symbol, h.Window, h.Missing, ntTrader.BarsMissingAction, h.Symbol, h.Window, ntTrader.DeepHoleMaxBarsBack, h.Symbol, int(h.ReaskEvery/time.Minute), reaskText(h.ReaskHorizon), ntTrader.DeepHoleMaxBarsBack)
	}
	return fmt.Sprintf("MISSING BARS: %s %s, %d min — %s. NT8 has no %s history for %s. In NinjaTrader: open an %s 1-minute chart, right-click, Reload All Historical Data. The bot re-asks NT8 about every %d minutes %s and picks the reload up on its next re-request; if you reload later than that, restart the bot afterwards (it re-subscribes on start) — you will get a second message when it stops re-asking.",
		h.Symbol, h.Window, h.Missing, ntTrader.BarsMissingAction, h.Symbol, h.Window, h.Symbol, int(h.ReaskEvery/time.Minute), reaskText(h.ReaskHorizon))
}

// unfilledHoleSpentBody is the follow-up when the tracker has spent its slow
// re-requests: the first message promised a pick-up that no longer happens by
// itself, so the owner is told the one step that still works.
func unfilledHoleSpentBody(h ntTrader.UnfilledHole) string {
	if h.ReplayDisagreed > 0 {
		return fmt.Sprintf("The %s 1-minute bars for %s are still missing and the bot has stopped re-asking NT8. %d NT8 replay(s) were rejected as another price scale: read the bot log's scale lines first.",
			h.Symbol, h.Window, h.ReplayDisagreed)
	}
	if h.Deep {
		return fmt.Sprintf("The bot has STOPPED re-asking NT8 for the %s 1-minute bars of %s (deep re-requests spent). A history reload alone will not be picked up now, and a bot restart does not reach a hole this old: in NinjaTrader open an %s 1-minute chart, right-click, Reload All Historical Data, THEN fetch it with the bar-arbiter backfill (POST /api/nt/bar-arbiter, action backfill, timeframe 1m, bars_back %d).",
			h.Symbol, h.Window, h.Symbol, ntTrader.DeepHoleMaxBarsBack)
	}
	return fmt.Sprintf("The bot has STOPPED re-asking NT8 for the %s 1-minute bars of %s (re-requests spent). A history reload alone will not be picked up now: in NinjaTrader open an %s 1-minute chart, right-click, Reload All Historical Data, THEN restart the bot so it asks again.",
		h.Symbol, h.Window, h.Symbol)
}

func spentTitle(h ntTrader.UnfilledHole) string {
	if h.Deep {
		return fmt.Sprintf("NT8 %s history still missing — reload it, then backfill", h.Symbol)
	}
	return fmt.Sprintf("NT8 %s history still missing — reload it, then restart the bot", h.Symbol)
}

// checkUnfilledHole (m432 item 2) raises ONE P1 alert (+ owner push) per hole
// the gap-backfill tracker gave up on while NT8 is linked and feeding live
// bars — the data provider is up, NT8 simply has no history for the span. The
// tracker keeps re-requesting on its own schedule, so the owner's reload
// self-heals it; this only tells him. Dedupe: one event id per hole window.
func (at *AutoTrader) checkUnfilledHole(now time.Time) {
	if at.config.Exchange != "ninjatrader" {
		return
	}
	sym := at.futuresSymbol()
	if sym == "" {
		return
	}
	for _, h := range unfilledHolesFn(sym, now) {
		title := fmt.Sprintf("NT8 has no %s history — reload it", h.Symbol)
		if h.OutsideReplay && h.ReplayDisagreed == 0 {
			title = fmt.Sprintf("%s 1m bars missing — too old for the bot to refill", h.Symbol)
		}
		at.emitAlert("P1", alertKindBarHoleUnfilled,
			fmt.Sprintf("barhole-unfilled:%s:%d", strings.ToUpper(h.Symbol), h.FromMs),
			title,
			unfilledHoleBody(h))
		if h.SlowSpent && !h.OutsideReplay {
			at.emitAlert("P1", alertKindBarHoleUnfilled,
				fmt.Sprintf("barhole-spent:%s:%d", strings.ToUpper(h.Symbol), h.FromMs),
				spentTitle(h),
				unfilledHoleSpentBody(h))
		}
	}
}
