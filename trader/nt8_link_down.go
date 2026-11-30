package trader

import (
	"fmt"
	"time"

	"vl/internal/ownerpush"
	"vl/kernel"
	"vl/store"
	ntTrader "vl/trader/ninjatrader"
)

// NT8 NOT CONNECTED on a calendar-closed day (fix/nt8-link-down-alert-1129).
//
// Incident 2026-11-25: after a PC restart NinjaTrader was not reopened. The
// calendar the bot ran then marked Thanksgiving 2026-11-26 a FULL closure (the
// 2026-09-07 owner ruling), so checkFeedDown returned at its closed-market
// branch on every beat from Wed 18:05 to Thu 17:00 CT: no FEED DOWN, no push.
// The only pushes were dead-man escalations blaming "an order snapshot" while
// the NT8 TCP link was DOWN.
//
// That ruling was itself wrong: CME halts equity at 12:00 CT on Thanksgiving
// (fix/cme-holiday-hours-1129, owner order 2026-11-29 "cme hour"), so under the
// corrected calendar the Wednesday evening is OPEN and the same outage raises
// FEED DOWN at ~18:15. This alert still matters for every span the calendar
// closes while the plain weekly schedule runs: a 12:00/12:15 early-close
// afternoon (Thanksgiving, the day after, Christmas Eve, the Monday holidays),
// Good Friday 2026 after 08:15, and the evening before a full closure (Thu
// 2026-12-24 17:00+ for Christmas, Thu 2026-12-31 17:00+ for New Year's Day,
// Good Friday 2027).
//
// THE RULE (one alert, never two):
//   - CME OPEN (IsCMEOpen): FEED DOWN owns the outage. nt8-link-down never fires
//     there — a down link means no bars, and FEED DOWN already says so.
//   - CME closed AND the plain weekly Globex schedule closed (weekend, the
//     16:00–17:00 daily break): quiet — NinjaTrader being closed then is normal.
//   - CME closed by the HOLIDAY CALENDAR while the weekly schedule is open, and
//     the NT8 TCP link known DOWN for longer than feedDownAfter() (since it went
//     down, or since the listener came up when it never connected): ONE P0
//     nt8-link-down per link-down spell (event id = the spell's start), plus the
//     hourly STILL DOWN reminder (feedStillDownReminder's cadence and key).
//   - Holiday with the link UP: quiet (the market is genuinely shut).

// alertKindNT8LinkDown is the P0 kind. Like feed-down it describes the box's one
// NT8 link, not a trader: N traders raise N rows, the owner is told once.
const alertKindNT8LinkDown = "nt8-link-down"

// ntLinkStateFn reads the NT8 TCP link for at: connected; when down, the moment
// it went down (the closing connection's disconnect stamp, or the listener's
// start when the AddOn never connected this process; the trader's start when
// neither is measured); known=false for a non-NT trader or no server (then
// nothing is judged). A var so the pins need no socket fixture — the concrete
// *ntTrader.TCPTrader is required (same constraint as ninjaLinkConnected).
var ntLinkStateFn = func(at *AutoTrader) (connected bool, downSince time.Time, known bool) {
	if at == nil || at.exchange != "ninjatrader" {
		return false, time.Time{}, false
	}
	nt, ok := at.trader.(*ntTrader.TCPTrader)
	if !ok || nt == nil {
		return false, time.Time{}, false
	}
	rec, conn, _, ok := nt.MaintenanceView()
	if !ok {
		return false, time.Time{}, false
	}
	if conn {
		return true, time.Time{}, true
	}
	if dat, measured := rec.LinkDownSince(false); measured {
		return false, dat, true
	}
	return false, at.startTime, true
}

// checkLinkDownWhileClosed runs from checkFeedDown's CME-CLOSED branch only.
func (at *AutoTrader) checkLinkDownWhileClosed(now time.Time) {
	connected, since, known := ntLinkStateFn(at)
	if !known || connected {
		at.endLinkDownEpisode()
		return
	}
	if !kernel.WeeklyCMEOpen(now) {
		return // weekend / daily break: a closed NinjaTrader is normal
	}
	if since.IsZero() || now.Sub(since) <= feedDownAfter() {
		return // unmeasured is never guessed; a fresh drop gets the FEED DOWN grace
	}
	episode := fmt.Sprintf("linkdown:%d", since.Unix())
	title := "NT8 NOT CONNECTED — open NinjaTrader"
	body := fmt.Sprintf("The NinjaTrader TCP link has been DOWN since %s CT (%s). CME is closed now by the bot's holiday calendar, so FEED DOWN stays silent — but on the ordinary weekly schedule NinjaTrader would be connected now. Open NinjaTrader on Windows and connect your Tradovate connection: until the link is back the bot gets no bars, places no entry and cannot see or manage a position.",
		kernel.TableTimeCT(since), spanHM(now.Sub(since)))
	at.feedEpisodeMu.Lock()
	firstSight := at.linkDownEpisode != episode
	at.linkDownEpisode = episode
	at.feedEpisodeMu.Unlock()
	if firstSight {
		at.logErrorf("🚨 NT8 NOT CONNECTED: TCP link down since %s CT (%s) on a calendar-closed day (weekly Globex schedule open; FEED DOWN is calendar-gated) — open NinjaTrader", kernel.TableTimeCT(since), spanHM(now.Sub(since)))
	}
	at.emitAlert("P0", alertKindNT8LinkDown, episode, title, body)
	if firstSight {
		// Same as FEED DOWN (m471 L3-3): offer the push once per episode per
		// process; the channel dedupes a key the owner was already told.
		at.maybeOwnerPush(&store.AlertDB{TraderID: at.id, Level: "P0", Kind: alertKindNT8LinkDown, EventID: episode, Title: title, Body: body}, ownerPushClock())
	}
	at.stillDownReminder(since, now, true)
}

// endLinkDownEpisode closes an nt8-link-down spell when the link is back (or no
// longer readable) while CME is still closed: the held push is withdrawn, and so
// is the reminder spell — unless a FEED DOWN that a CME close interrupted still
// owns it (its BACK at the reopen ends it and names the true start).
func (at *AutoTrader) endLinkDownEpisode() {
	at.feedEpisodeMu.Lock()
	ep := at.linkDownEpisode
	if ep == "" {
		at.feedEpisodeMu.Unlock()
		return
	}
	at.linkDownEpisode = ""
	var remindKey string
	var since time.Time
	if at.feedDownLastEpisode == "" && at.feedDownEpisode == "" {
		remindKey, since = at.feedDownReminderKey, at.feedDownSince
		at.feedDownSince, at.feedDownReminded, at.feedDownReminderKey = time.Time{}, 0, ""
	}
	at.feedEpisodeMu.Unlock()
	ownerpush.Cancel(alertKindNT8LinkDown + "|" + ep)
	if remindKey != "" {
		ownerpush.Cancel(remindKey)
	}
	if since.IsZero() {
		at.logInfof("✅ NT8 TCP link back — NT8 NOT CONNECTED episode %s over", ep)
	} else {
		at.logInfof("✅ NT8 TCP link back — NT8 NOT CONNECTED episode %s over; down since %s CT", ep, kernel.TableTimeCT(since))
	}
}

// clearLinkDownEpisode forgets the spell when CME is OPEN: FEED DOWN owns the
// outage from here (its reminder continues from the same feedDownSince).
func (at *AutoTrader) clearLinkDownEpisode() {
	at.feedEpisodeMu.Lock()
	at.linkDownEpisode = ""
	at.feedEpisodeMu.Unlock()
}

// deadManLinkDownWording (Fix A') — the dead-man escalation's title/body when
// the NT8 TCP link is DOWN at the moment it fires: the block's cause is the down
// link, not a missing order snapshot. ok=false keeps the snapshot wording.
func (at *AutoTrader) deadManLinkDownWording(blockedSince time.Time) (title, body string, ok bool) {
	connected, since, known := ntLinkStateFn(at)
	if !known || connected {
		return "", "", false
	}
	down := "TCP link down"
	if !since.IsZero() {
		down = "TCP link down since " + kernel.ClockCT(since)
	}
	return "NT8 not connected — NEW entries blocked",
		fmt.Sprintf("trader %s: NT8 not connected (%s) — open NinjaTrader. NEW entries are blocked since %s until the link is back and positions/orders reconcile.",
			at.id, down, kernel.ClockCT(blockedSince)), true
}
