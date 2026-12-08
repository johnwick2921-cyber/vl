package trader

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"vl/internal/nt8watchlog"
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
//     16:00–17:00 daily break): no new alert — NinjaTrader being closed then is
//     normal.
//   - CME closed by the CALENDAR while the weekly schedule is open, and the NT8
//     TCP link known DOWN for longer than feedDownAfter() (since it went down,
//     or since the listener came up when it never connected): ONE P0
//     nt8-link-down per link-down spell (event id = the spell's start).
//   - NO hourly reminder for it (integ P2-1, 2026-11-29). A CME closure is long
//     (Christmas: Thu 12:15 -> Sun 17:00) and closing NinjaTrader inside one is
//     the owner's choice: the hourly STILL DOWN turned one closed NinjaTrader
//     into 1 P0 + ~20 pushes. The spell's only follow-ups, each at most once:
//       * PRE-OPEN — "STILL NOT CONNECTED — CME opens in 30 min" at
//         kernel.NextCMEOpen − linkDownPreOpenLead, if the link is still down
//         (whatever the weekly schedule says then: Sun 16:30, the 16:30 break);
//       * HOLDING — at once (the next beat) when this trader holds an open
//         position or a working order: the bot cannot see or manage it.
//     Neither goes out on the P0's own beat (P3-3).
//   - A FEED DOWN spell that a CME close took over, with the link down since no
//     later than that close, is the SAME outage: no second P0 (P3-2) — the spell
//     is adopted silently and keeps the pre-open reminder.
//   - Calendar closure with the link UP: quiet (the market is genuinely shut).

// linkDownPreOpenLead is how long before kernel.NextCMEOpen the spell's one
// pre-open reminder goes out (integ P2-1).
const linkDownPreOpenLead = 30 * time.Minute

// alertKindNT8LinkDown is the P0 kind. Like feed-down it describes the box's one
// NT8 link, not a trader: N traders raise N rows, the owner is told once.
// A string LITERAL (TestOwnerPushP0Census reads kinds from source); round 2
// pins it equal to nt8watchlog.BotLinkDownKind (TestLinkDownKeyIsTheWorkersSupersededKey).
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
	if since.IsZero() {
		return // unmeasured is never guessed
	}
	// fix/nt8-autostart-1205 round 2 (P3-4): ONE id for the spell, shared with
	// the updater worker's "AddOn link down" alert (nt8watchlog), so the owner is
	// told about one outage once.
	episode := nt8watchlog.LinkDownEpisodeID(since)
	at.feedEpisodeMu.Lock()
	active := at.linkDownEpisode == episode
	at.feedEpisodeMu.Unlock()
	if active {
		// The P0 (or the handover) was a previous beat: only the spell's two
		// once-each follow-ups remain (P2-1), never an hourly reminder.
		at.linkDownFollowUps(since, now)
		return
	}
	if !kernel.WeeklyCMEOpen(now) {
		return // weekend / daily break: a closed NinjaTrader is normal
	}
	if now.Sub(since) <= feedDownAfter() {
		return // a fresh drop gets the FEED DOWN grace
	}
	at.feedEpisodeMu.Lock()
	// P3-2: a FEED DOWN spell this close took over, with the link down since no
	// later than the close, is the outage the owner was already told about.
	handedOver := at.feedDownLastEpisode != "" && !at.feedDownHandoverAt.IsZero() && !since.After(at.feedDownHandoverAt)
	feedEp := at.feedDownLastEpisode
	at.linkDownEpisode = episode
	at.linkDownPreOpenSent, at.linkDownHoldSent = false, false
	// The spell's start is kept for the reopen: FEED DOWN's BACK names it, and
	// its reminder count continues from it (primed, never pushed, at first sight).
	if at.feedDownSince.IsZero() || since.Before(at.feedDownSince) {
		at.feedDownSince = since
	}
	at.feedEpisodeMu.Unlock()
	if handedOver {
		at.logWarnf("🔌 NT8 TCP link down since %s CT continues FEED DOWN episode %s into the calendar closure — no second P0 (the owner was told at the FEED DOWN); the pre-open reminder still applies",
			kernel.TableTimeCT(since), feedEp)
		return
	}
	title := "NT8 NOT CONNECTED — open NinjaTrader"
	body := fmt.Sprintf("The NinjaTrader TCP link has been DOWN since %s CT (%s). CME is closed now by the bot's session calendar (an early close or a holiday), so FEED DOWN stays silent — but on the ordinary weekly schedule NinjaTrader would be connected now. Open NinjaTrader on Windows and connect your Tradovate connection: until the link is back the bot gets no bars, places no entry and cannot see or manage a position. One alert per outage: no hourly reminder; one more message 30 minutes before CME reopens if it is still down.",
		kernel.TableTimeCT(since), spanHM(now.Sub(since)))
	at.logErrorf("🚨 NT8 NOT CONNECTED: TCP link down since %s CT (%s) on a calendar-closed span (weekly Globex schedule open; FEED DOWN is calendar-gated) — open NinjaTrader", kernel.TableTimeCT(since), spanHM(now.Sub(since)))
	at.emitAlert("P0", alertKindNT8LinkDown, episode, title, body)
	// Same as FEED DOWN (m471 L3-3): offer the push once per episode per
	// process; the channel dedupes a key the owner was already told.
	at.maybeOwnerPush(&store.AlertDB{TraderID: at.id, Level: "P0", Kind: alertKindNT8LinkDown, EventID: episode, Title: title, Body: body}, ownerPushClock())
}

// linkDownFollowUps sends the spell's PRE-OPEN and HOLDING reminders, each at
// most once per spell (integ P2-1). Called only on a beat AFTER the one that
// raised (or adopted) the spell, so a P0 and a reminder never share a beat.
func (at *AutoTrader) linkDownFollowUps(since, now time.Time) {
	at.feedEpisodeMu.Lock()
	preSent, holdSent := at.linkDownPreOpenSent, at.linkDownHoldSent
	at.feedEpisodeMu.Unlock()
	if preSent && holdSent {
		return
	}
	next := kernel.NextCMEOpen(now)
	preDue := !preSent && next.After(now) && !now.Before(next.Add(-linkDownPreOpenLead))
	var holding string
	if !holdSent {
		holding = at.linkDownHolding()
	}
	if !preDue && holding == "" {
		return
	}
	at.feedEpisodeMu.Lock()
	if preDue {
		at.linkDownPreOpenSent = true
	}
	if holding != "" {
		at.linkDownHoldSent = true
	}
	at.feedEpisodeMu.Unlock()
	opens := fmt.Sprintf("CME opens %s CT", kernel.TableTimeCT(next))
	if preDue {
		opens = fmt.Sprintf("CME opens in %d min (%s CT)", int(next.Sub(now).Round(time.Minute)/time.Minute), kernel.TableTimeCT(next))
	}
	if preDue {
		// A box fact (one NT8): N traders on the box tell the owner once.
		text := fmt.Sprintf("🚨 vl — NT8 STILL NOT CONNECTED — %s. The NinjaTrader TCP link has been down since %s CT (%s). Open NinjaTrader on Windows and connect your Tradovate connection before the open: until then the bot gets no bars and places no entry.",
			opens, kernel.TableTimeCT(since), spanHM(now.Sub(since)))
		at.logErrorf("%s", text)
		ownerpush.Push(linkDownReminderKey(since, "preopen", ""), text)
	}
	if holding != "" {
		// This trader's fact, its own key — never folded into the box-wide
		// pre-open message, which another trader may have sent first.
		text := fmt.Sprintf("🚨 vl — NT8 STILL NOT CONNECTED while trader %s holds %s — the bot cannot see or manage it. The NinjaTrader TCP link has been down since %s CT (%s); %s. Open NinjaTrader on Windows now.",
			at.ownerPushTraderLabel(), holding, kernel.TableTimeCT(since), spanHM(now.Sub(since)), opens)
		at.logErrorf("%s", text)
		ownerpush.Push(linkDownReminderKey(since, "holding", at.id), text)
	}
}

// linkDownReminderKey keys a spell's follow-up push. The kind
// ("nt8-link-down-still") is a P0 kind by prefix (ownerpush.p0KindPrefixes).
// The pre-open one is a box fact (one NT8: told once for N traders); the
// holding one is this trader's.
func linkDownReminderKey(since time.Time, slot, traderID string) string {
	k := fmt.Sprintf("nt8-link-down-still|%d|%s", since.Unix(), slot)
	if traderID != "" {
		k += "|" + traderID
	}
	return k
}

// linkDownHolding names what this trader holds that the down link leaves
// unmanaged: "an open position", "a working order", both, or "" for nothing
// (a failed read is "" — it is never invented).
func (at *AutoTrader) linkDownHolding() string {
	var parts []string
	if at.holdingOpenPosition() {
		parts = append(parts, "an open position")
	}
	if at.store != nil && at.store.ArmedOrders() != nil {
		if rows, err := at.store.ArmedOrders().ListNonTerminal(at.id); err == nil {
			for _, r := range rows {
				// ARMED = authorized, not at the broker; every other non-terminal
				// state may be an order resting at NT8.
				if r.State != store.StateArmed {
					parts = append(parts, "a working order")
					break
				}
			}
		}
	}
	return strings.Join(parts, " and ")
}

// endLinkDownEpisode closes an nt8-link-down spell when the link is back (or no
// longer readable) while CME is still closed: the held push and follow-ups are
// withdrawn, and so is the spell's start — unless a FEED DOWN that a CME close
// interrupted still owns it (its BACK at the reopen ends it and names the true
// start).
func (at *AutoTrader) endLinkDownEpisode() {
	at.feedEpisodeMu.Lock()
	ep := at.linkDownEpisode
	if ep == "" {
		at.feedEpisodeMu.Unlock()
		return
	}
	at.linkDownEpisode = ""
	at.linkDownPreOpenSent, at.linkDownHoldSent = false, false
	var remindKey string
	var since time.Time
	if at.feedDownLastEpisode == "" && at.feedDownEpisode == "" {
		remindKey, since = at.feedDownReminderKey, at.feedDownSince
		at.feedDownSince, at.feedDownReminded, at.feedDownReminderKey = time.Time{}, 0, ""
	}
	at.feedEpisodeMu.Unlock()
	ownerpush.Cancel(alertKindNT8LinkDown + "|" + ep)
	if unix, err := strconv.ParseInt(strings.TrimPrefix(ep, "linkdown:"), 10, 64); err == nil {
		s := time.Unix(unix, 0)
		ownerpush.Cancel(linkDownReminderKey(s, "preopen", ""))
		ownerpush.Cancel(linkDownReminderKey(s, "holding", at.id))
	}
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
	at.linkDownPreOpenSent, at.linkDownHoldSent = false, false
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
