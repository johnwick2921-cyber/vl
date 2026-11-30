package trader

import (
	"fmt"
	"time"

	"strings"
	"vl/internal/ownerpush"
	"vl/kernel"
	"vl/market"
	"vl/store"
	"vl/telemetry"
)

// U1 (stale-bar dispatch 2026-08-19) — FEED PROBLEMS BECOME LOUD.
//
// The 08-19 00:53 VM reboot took the NT8 wire down for ~50 minutes and the only
// symptoms were mystery artifacts: planner fail-closed rows ("scenarios count 0
// invalid") from LLM calls made with NO market data, and an empty chart. The
// forensics filed it as U1: feed loss must announce itself, and the planner
// must refuse to spend an API call on an empty window.

// feedDownAfter() — B2 (T6): the flat-state threshold now comes from the ONE
// feed policy (kernel.LoadFeedPolicy, env FEED_ALERT_S, default 600s — the
// same 10 minutes as before, env-tunable and shared with the B4 fallback).
func feedDownAfter() time.Duration {
	return time.Duration(kernel.LoadFeedPolicy().FlatAlertMs) * time.Millisecond
}

// intradeFeedAlertDefault is the TIGHTENED threshold while a position is open
// (in-position silence fix 2026-08-19). Fail-open posture does NOT apply to
// position management: with money on the line, missing data must get LOUDER,
// never quieter. Override with INTRADE_FEED_ALERT_S.
const intradeFeedAlertDefault = 120 * time.Second

// intradeFeedAlertAfter — B2 (T6): same env, resolved through the ONE policy.
func intradeFeedAlertAfter() time.Duration {
	return time.Duration(kernel.LoadFeedPolicy().InPositionAlertMs) * time.Millisecond
}

// FeedDownAfter is the exported flat-state feed threshold (B6: /api/health
// feed_stale reuses the SAME constant the FEED DOWN alert uses).
func FeedDownAfter() time.Duration { return feedDownAfter() }

// ClampFeedGap (m420b/B5) returns the feed-gap start and age: the later of the
// newest bar's stamp and the start of the current CME open span, so time while
// the market was closed is never counted. Closed at now: age 0.
func ClampFeedGap(now time.Time, newestStamp time.Time) (gapStart time.Time, age time.Duration) {
	gapStart = newestStamp
	if span := kernel.CMEOpenSpanStart(now); span.After(gapStart) {
		gapStart = span
	}
	age = now.Sub(gapStart)
	if age < 0 {
		age = 0
	}
	return gapStart, age
}

// holdingOpenPosition reports whether this trader has any OPEN position row.
// Deliberately NOT gated on day_plan (unlike skipWhileOpen): the tightened
// in-position feed alert protects every held futures trade.
func (at *AutoTrader) holdingOpenPosition() bool {
	if at.store == nil {
		return false
	}
	positions, err := at.store.Position().GetOpenPositions(at.id)
	return err == nil && len(positions) > 0
}

// feedNewestBarAge returns the age of the newest 1m bar (open-stamp + interval
// = NT8's own stamp), ok=false when no bars exist at all.
func (at *AutoTrader) feedNewestBarAge(now time.Time) (time.Duration, bool) {
	if market.FuturesBarsProvider == nil {
		return 0, false
	}
	bars := market.FuturesBarsProvider(at.futuresSymbol(), "1m", 2)
	if len(bars) == 0 {
		return 0, false
	}
	newestStamp := bars[len(bars)-1].OpenTime + 60_000
	return time.Duration(now.UnixMilli()-newestStamp) * time.Millisecond, true
}

// ── FEED-LAG ALARM (m134 DS-108 (c)) ────────────────────────────────────────
//
// The hard FEED DOWN (checkFeedDown) fires at feedDownAfter() — the ONE feed
// policy's flat threshold, default 600 s. The soft alarm band is the 100 s
// window JUST UNDER that hard line (m169: derived, was hard-coded 500–700 s
// and overlapped FEED DOWN above 600 s, firing a duplicate). A lag in that
// band that PERSISTS for 3 minutes is the soft, loud early warning: one WARN
// per episode plus a dashboard line naming the fix. It sits on the 60 s
// monitor beat (monitorTick), independent of the decision cycle, so a
// late-but-not-dead feed is announced instead of silently chugging on stale
// bars (the ~10-min lag that used to be silent). While a position is open the
// hard FEED DOWN tightens to INTRADE_FEED_ALERT_S (120 s), far below this band,
// so the soft alarm is a FLAT-state warning by construction.

const feedLagSustain = 3 * time.Minute

// feedLagBandLow / feedLagBandHigh bound the soft alarm BELOW the hard FEED
// DOWN, read from the ONE feed policy so a threshold change moves the band
// with it (m169 DS-108 item 3).
func feedLagBandLow() time.Duration  { return feedDownAfter() - 100*time.Second }
func feedLagBandHigh() time.Duration { return feedDownAfter() }

// feedLagAlarmTick advances the feed-lag alarm episode (one beat).
func (at *AutoTrader) feedLagAlarmTick(now time.Time) {
	if at.config.Exchange != "ninjatrader" || !kernel.IsCMEOpen(now) {
		at.feedLagMu.Lock()
		at.feedLagEnteredAt, at.feedLagSaid, at.feedLagActive = time.Time{}, false, false
		at.feedLagMu.Unlock()
		return
	}
	age, haveBars := at.feedNewestBarAge(now)
	at.feedLagMu.Lock()
	inBand := haveBars && age >= feedLagBandLow() && age <= feedLagBandHigh()
	if !inBand {
		if at.feedLagActive || at.feedLagSaid {
			// recovered (below the band) or crossed into the hard
			// FEED DOWN (age > feedDownAfter()): the episode is
			// over; a NEW one re-arms.
			at.feedLagEnteredAt, at.feedLagSaid, at.feedLagActive = time.Time{}, false, false
		}
		at.feedLagMu.Unlock()
		return
	}
	if at.feedLagEnteredAt.IsZero() {
		at.feedLagEnteredAt = now
	}
	at.feedLagActive = true
	fire := !at.feedLagSaid && now.Sub(at.feedLagEnteredAt) >= feedLagSustain
	if fire {
		at.feedLagSaid = true
	}
	ageRounded := age.Round(time.Second)
	at.feedLagMu.Unlock()
	if fire {
		at.logWarnf("📉 NinjaTrader bars ~10 min late — restart NinjaTrader (newest bar age %s, held > %s)",
			ageRounded, feedLagSustain.Round(time.Second))
	}
}

// feedLagActiveForDesk reports whether the soft lag band (just under FEED DOWN)
// is active right now, so the FEED dashboard line names the fix.
func (at *AutoTrader) feedLagActiveForDesk() bool {
	at.feedLagMu.Lock()
	defer at.feedLagMu.Unlock()
	return at.feedLagActive
}

// checkFeedDown (3.1) fires a P0 alert + CRITICAL log when no bar has arrived
// for >10 min while the CME session is open. P0 renders as the persistent
// dashboard banner (in-app only — the owner's no-external-push rule). Deduped
// per gap: the event id carries the gap's start bucket, so one outage = one
// alert, and a NEW outage alerts again.
func (at *AutoTrader) checkFeedDown(now time.Time) {
	if at.config.Exchange != "ninjatrader" {
		return
	}
	if !kernel.IsCMEOpen(now) {
		// The market closed under the episode: not a recovery, so no "feed back"
		// message — a reopen with a still-dead feed is a NEW episode (its own id).
		// m467: the spell's START is kept (feedDownSince) and the closed episode
		// remembered, so the BACK after the reopen says how long the bot was blind.
		at.feedEpisodeMu.Lock()
		if at.feedDownEpisode != "" {
			at.feedDownLastEpisode = at.feedDownEpisode
			if at.feedDownHandoverAt.IsZero() {
				at.feedDownHandoverAt = now // integ P3-2: the close took this spell over now
			}
		}
		at.feedEpisodeMu.Unlock()
		at.setFeedDownEpisode("")
		// fix/nt8-link-down-alert-1129: a CALENDAR closure (weekly Globex schedule
		// open: an early-close afternoon, a holiday's eve) with the NT8 TCP link
		// down still tells the owner — once — since this branch silenced FEED DOWN
		// for 23 h on 2026-11-25/26 (under the since-corrected full Thanksgiving
		// closure).
		at.checkLinkDownWhileClosed(now)
		return
	}
	// CME OPEN: FEED DOWN owns any outage — nt8-link-down never fires here (no
	// double alert); a spell carried in from a holiday continues as FEED DOWN.
	at.clearLinkDownEpisode()
	// IN-POSITION CONTRACT: liveness gets STRICTER while holding — the normal
	// 10-minute threshold drops to INTRADE_FEED_ALERT_S (default 120s).
	threshold := feedDownAfter()
	holding := at.holdingOpenPosition()
	if holding {
		threshold = intradeFeedAlertAfter()
	}
	age, haveBars := at.feedNewestBarAge(now)
	var gapStart time.Time
	if haveBars {
		// m420b/B5: clamp to the start of the current CME open span.
		gapStart, age = ClampFeedGap(now, now.Add(-age))
		if age <= threshold {
			// m432: a bar younger than the TIGHTEST threshold ends an episode
			// (a position closing mid-outage raises the threshold to 10 min;
			// that must not read as the feed coming back).
			if age <= feedBackBelow() {
				at.noteFeedBackAt(age, now)
			}
			return
		}
	}
	if !haveBars {
		gapStart, _ = ClampFeedGap(now, at.startTime) // never had a bar this process — gap since boot
		if now.Sub(gapStart) <= threshold {
			return // give a fresh boot the same grace as a gap
		}
	}
	// FOLD 3 (DS-106, 10-14 15:04:28): one line after "NT8 TCP link back UP"
	// the ring still held the rehydrated store tail, and this check raised the
	// FEED DOWN ERROR with a 6h41m29s age before the first live bar landed.
	// Inside the reconnect/boot grace it is SAID and counted as waiting; once
	// the grace ends without a live bar, FEED DOWN fires exactly as before.
	if anchor, until, ok := at.feedReconnectGraceAt(now); ok {
		at.feedGraceMu.Lock()
		first := !at.feedGraceSaid.Equal(anchor)
		at.feedGraceSaid = anchor
		at.feedGraceMu.Unlock()
		if first {
			telemetry.IncFeedDownGraced()
			at.logWarnf("⏳ feed: waiting for the first live bar after reconnect (link up %s CT; newest bar stamp %s old; threshold %s; holding=%v) — FEED DOWN fires if none arrives by %s CT (grace %s; graced since boot: %d)",
				kernel.ClockCTSeconds(anchor), now.Sub(gapStart).Round(time.Second), threshold, holding,
				kernel.ClockCTSeconds(until), feedReconnectGraceWindow, telemetry.FeedDownGracedCount())
		}
		return
	}
	title := "NT8 bar feed DOWN"
	body := fmt.Sprintf("No bar frames since %s (%s) while CME is open. Nothing can trade and the planner will refuse to run until bars return. In NinjaTrader on Windows, connect NinjaTrader's data connection (Connections menu -> your Tradovate connection) and check it shows Connected.",
		kernel.ClockCT(gapStart), now.Sub(gapStart).Round(time.Minute))
	if holding {
		title = "⚠ NO DATA WHILE POSITION OPEN — check NT8"
		body = fmt.Sprintf("A position is OPEN and no bar frame has arrived for %s (in-position threshold %s). The NT8-side OCO bracket still protects the trade, but the bot is price-blind: check NinjaTrader on Windows now.",
			now.Sub(gapStart).Round(time.Second), threshold)
	}
	at.logErrorf("🚨 FEED DOWN: no NT8 bar for %s while CME is OPEN (newest-bar stamp age; threshold %s; holding=%v). Charts, detectors and the planner are all blind. Check NT8 on the Windows side — the AddOn reconnects on its own.",
		now.Sub(gapStart).Round(time.Second), threshold, holding)
	episode := fmt.Sprintf("feeddown:%s:%s", kernel.CMESessionDayKey(gapStart), kernel.ClockCT(gapStart))
	at.feedEpisodeMu.Lock()
	firstSight := at.feedDownEpisode != episode
	at.feedDownEpisode = episode
	at.feedEpisodeMu.Unlock()
	at.emitAlert("P0", "feed-down", episode, title, body)
	if firstSight {
		// m471 L3-3: the episode id is the gap's start, so a restart in the
		// middle of an outage computes the SAME id; its alert row already
		// exists (the store dedupes it, so emitAlert pushes nothing), and the
		// previous process's held FEED DOWN was withdrawn at boot as superseded
		// (ownerpush.RestoreAtBoot). Offer the push once per episode per process:
		// if the owner was already told (the key is in the restored seen set)
		// the channel dedupes it; if he was not, the outage that is still on
		// reaches him now.
		at.maybeOwnerPush(&store.AlertDB{TraderID: at.id, Level: "P0", Kind: "feed-down", EventID: episode, Title: title, Body: body}, ownerPushClock())
		// integ P3-3: never a P0 and a reminder on the same beat. A spell carried
		// in from a calendar closure (or a restart mid-outage) is already hours
		// old at this first sight; its reminder count starts from HERE, so the
		// next STILL DOWN comes at the next full hour of the spell.
		at.primeStillDownReminder(gapStart, now)
		return
	}
	at.feedStillDownReminder(gapStart, now)
}

// feedStillDownEvery (m467) is the STILL DOWN reminder cadence while a FEED DOWN
// lasts. One reminder an hour sits inside its own owner-push kind's 3/hour
// budget ("feed-still-down"), so it can never crowd out FEED DOWN / BACK.
const feedStillDownEvery = time.Hour

// feedStillDownReminder (m467) pushes ONE "STILL DOWN" per full hour of a blind
// spell, measured from its first missing minute (kept across a CME close). Each
// reminder withdraws the previous one if that is still held (an outage that
// also took the network: only the newest reminder is news). Keyed on the
// spell's start, so N traders on the box tell the owner once.
//
// It runs only while CME is OPEN (FEED DOWN). A calendar closure with the NT8
// link down gets no hourly reminder (integ P2-1): its one P0 and the pre-open
// reminder are nt8_link_down.go's.
func (at *AutoTrader) feedStillDownReminder(gapStart, now time.Time) {
	at.feedEpisodeMu.Lock()
	if at.feedDownSince.IsZero() || gapStart.Before(at.feedDownSince) {
		at.feedDownSince = gapStart
	}
	since := at.feedDownSince
	n := int(now.Sub(since) / feedStillDownEvery)
	if n < 1 || n <= at.feedDownReminded {
		at.feedEpisodeMu.Unlock()
		return
	}
	prev := at.feedDownReminderKey
	at.feedDownReminded = n
	key := fmt.Sprintf("feed-still-down|%d|%d", since.Unix(), n)
	at.feedDownReminderKey = key
	at.feedEpisodeMu.Unlock()
	telemetry.IncFeedStillDownReminder()
	at.logErrorf("🚨 FEED STILL DOWN: no NT8 bar since %s CT (%s) — reminder #%d to the owner; entries stay refused until bars return", kernel.TableTimeCT(since), spanHM(now.Sub(since)), n)
	if prev != "" {
		ownerpush.Cancel(prev)
	}
	ownerpush.Push(key, fmt.Sprintf("🚨 vl — NT8 bar feed STILL DOWN since %s CT (%s). The bot is blind: no new entry can be placed and the planner does not run. In NinjaTrader on Windows check the Tradovate data connection shows Connected.",
		kernel.TableTimeCT(since), spanHM(now.Sub(since))))
}

// primeStillDownReminder (integ P3-3) records the spell's start and marks every
// reminder hour already elapsed as told, WITHOUT pushing: the beat that sends a
// P0 sends nothing else.
func (at *AutoTrader) primeStillDownReminder(gapStart, now time.Time) {
	at.feedEpisodeMu.Lock()
	defer at.feedEpisodeMu.Unlock()
	if at.feedDownSince.IsZero() || gapStart.Before(at.feedDownSince) {
		at.feedDownSince = gapStart
	}
	if n := int(now.Sub(at.feedDownSince) / feedStillDownEvery); n > at.feedDownReminded {
		at.feedDownReminded = n
	}
}

// spanHM renders a duration as "15h02m" / "42m" for owner messages.
func spanHM(d time.Duration) string {
	d = d.Round(time.Minute)
	h := int(d / time.Hour)
	m := int((d % time.Hour) / time.Minute)
	if h == 0 {
		return fmt.Sprintf("%dm", m)
	}
	return fmt.Sprintf("%dh%02dm", h, m)
}

// feedBackBelow is the newest-bar age under which the feed counts as BACK:
// the tightest of the two feed-down thresholds.
func feedBackBelow() time.Duration {
	a, b := feedDownAfter(), intradeFeedAlertAfter()
	if b < a {
		return b
	}
	return a
}

func (at *AutoTrader) setFeedDownEpisode(id string) {
	at.feedEpisodeMu.Lock()
	at.feedDownEpisode = id
	at.feedEpisodeMu.Unlock()
}

// noteFeedBackAt ends the open FEED DOWN episode (if this trader raised one) with
// ONE owner message. The push dedupes on the episode id, so N traders on one
// box tell the owner once.
func (at *AutoTrader) noteFeedBackAt(age time.Duration, now time.Time) {
	at.feedEpisodeMu.Lock()
	id := at.feedDownEpisode
	if id == "" {
		id = at.feedDownLastEpisode // m467: the spell a CME close ended, still blind at the reopen
	}
	since, remindKey := at.feedDownSince, at.feedDownReminderKey
	at.feedDownEpisode, at.feedDownLastEpisode = "", ""
	at.feedDownSince, at.feedDownReminded, at.feedDownReminderKey = time.Time{}, 0, ""
	at.feedDownHandoverAt = time.Time{}
	at.feedEpisodeMu.Unlock()
	if id == "" {
		return
	}
	if remindKey != "" {
		ownerpush.Cancel(remindKey) // a held reminder is no longer news
	}
	if since.IsZero() {
		at.logInfof("✅ feed: bars are flowing again (newest bar %s old) — FEED DOWN episode %s over", age.Round(time.Second), id)
	} else {
		at.logInfof("✅ feed: bars are flowing again (newest bar %s old) — FEED DOWN episode %s over; down since %s CT (%s)", age.Round(time.Second), id, kernel.TableTimeCT(since), spanHM(now.Sub(since)))
	}
	ownerPushFeedBack(id, age, since, now)
}

// feedReconnectGraceWindow — how long after a link-up (or the trader's start)
// a stale newest-bar stamp is read as "the replay/first live bar has not
// landed yet" instead of FEED DOWN. The 10-14 15:04 recovery: link up
// 15:04:22, false FEED DOWN 15:04:28, ES hole filled 15:07:35.
const feedReconnectGraceWindow = 90 * time.Second

// noteFeedLinkUp records a link-up (the dead-man watchdog's reconnect edge).
func (at *AutoTrader) noteFeedLinkUp(t time.Time) {
	at.feedGraceMu.Lock()
	at.feedLinkUpAt = t
	at.feedGraceMu.Unlock()
}

// feedReconnectGraceAt reports whether a FEED DOWN verdict at now falls in the
// reconnect/boot grace: within feedReconnectGraceWindow after the latest of
// the trader's start and its last link-up, AND no live 1m frame received since
// that anchor (the grace ends at the first live bar). A NEGATIVE elapsed (a
// clock that moved back, or an anchor on another clock) is never grace —
// FEED DOWN is not hidden by a clock it cannot read.
func (at *AutoTrader) feedReconnectGraceAt(now time.Time) (anchor, until time.Time, ok bool) {
	at.feedGraceMu.Lock()
	anchor = at.feedLinkUpAt
	at.feedGraceMu.Unlock()
	if at.startTime.After(anchor) {
		anchor = at.startTime
	}
	if anchor.IsZero() {
		return anchor, until, false
	}
	elapsed := now.Sub(anchor)
	if elapsed < 0 || elapsed > feedReconnectGraceWindow {
		return anchor, until, false
	}
	if fn := kernel.FeedLastLiveReceipt; fn != nil {
		if recv, got := fn(at.futuresSymbol(), "1m"); got && recv.After(anchor) {
			return anchor, until, false // a live bar landed: the ordinary rule judges
		}
	}
	return anchor, anchor.Add(feedReconnectGraceWindow), true
}

// plannerPreflight (3.2) refuses to CALL the LLM when the bar window is empty
// or feed-down stale. It saves the API spend and kills the confusing 0-scenario
// fail-closed stubs the 08-19 outage produced. NOT writing a plan row is
// deliberate: the read window retries next cycle, and no re-plan budget is
// consumed by a refusal.
func (at *AutoTrader) plannerPreflight(session, tradeDate, trigger string) (ok bool) {
	// No provider wired at all = crypto or a test harness — can't assess, so
	// fail OPEN (mirrors B4's convention). The incident this guards against had
	// the provider WIRED and the cache EMPTY (wire down): that still refuses.
	if market.FuturesBarsProvider == nil {
		return true
	}
	now := traderNow() // class 32: wall-clock readers must agree on the trader clock (test seam; == time.Now() in prod)
	age, haveBars := at.feedNewestBarAge(now)
	if haveBars && age <= feedDownAfter() {
		return true
	}
	// CLASS 36 (owner ruling 2026-08-31, shipped 2026-09-01): a SCHEDULED read
	// (the session's open−30 read, the Sunday weekly) exists precisely to run
	// while the market is closed — the 16:00-17:00 halt and the weekend. The
	// freshness check is UNSATISFIABLE there by definition (2026-09-01: fifteen
	// `stale_bars_1865s…3545s` refusals 16:31→16:59, read launched 17:01:05,
	// fail-closed 17:23:14). Scheduled classes author from the last STORED bars
	// when the market is closed; staleness at trade time belongs to the
	// executor guards, never to this preflight. Non-scheduled classes
	// (death_replan, owner_reread, level_event, structure_mss) keep the check.
	if haveBars && preflightScheduledBypass(trigger, now) {
		newestCT, ageMin, _ := newestStoredBarInfo(at.futuresSymbol(), "1m", now)
		at.logWarnf("%s", preflightBypassLine(session, tradeDate, trigger, newestCT, ageMin))
		return true
	}
	reason := "no_bars"
	if haveBars {
		reason = fmt.Sprintf("stale_bars_%ds", int(age.Seconds()))
	}
	// D5 — a refusal is NEVER silent: one ⛔ line naming the trigger class.
	at.logErrorf("%s", preflightRefusalLine(session, tradeDate, trigger, reason))
	at.emitAlert("P1", "planner-preflight",
		fmt.Sprintf("preflight:%s:%s", tradeDate, session),
		fmt.Sprintf("%s planner read held — no bar data", session),
		"The bar feed is empty/stale, so the planner call was refused rather than producing a garbage plan. It retries automatically when bars return.")
	return false
}

// preflightTriggerClass names the trigger class for log lines: the scheduled
// session read passes "" (the write path labels it "<S>_scheduled_read").
func preflightTriggerClass(trigger string) string {
	t := strings.TrimSpace(trigger)
	if t == "" {
		return "session_read"
	}
	return t
}

// preflightIsScheduled reports whether a trigger class is SCHEDULED work — the
// session's open−30 read ("" / "<S>_scheduled_read") or the Sunday weekly read.
// Everything else is event-driven or owner-driven and keeps the freshness check.
func preflightIsScheduled(trigger string) bool {
	t := strings.TrimSpace(trigger)
	return t == "" || strings.HasSuffix(t, "_scheduled_read") || t == "weekly" || t == "sunday_weekly_read" || t == "weekly_boot_backfill"
}

// preflightScheduledBypass (CLASS 36) — the freshness check is skipped ONLY for
// a scheduled class AND only while the market is closed (halt / weekend /
// holiday). A scheduled read that runs into a live-but-silent tape (feed down
// during open hours) still refuses — that is the 08-19 outage class.
func preflightScheduledBypass(trigger string, now time.Time) bool {
	return preflightIsScheduled(trigger) && !kernel.IsCMEOpen(now)
}

// preflightBypassLine is the loud positive outcome (D5) — fixture-tested.
func preflightBypassLine(session, tradeDate, trigger, newestCT string, ageMin int) string {
	return fmt.Sprintf("🗓 preflight bypass (class 36): scheduled %s read %s %s during halt/weekend — freshness check skipped, authoring from last stored bars (newest 1m %s, age %dm)",
		preflightTriggerClass(trigger), session, tradeDate, newestCT, ageMin)
}

// preflightRefusalLine is the loud negative outcome (D5) — fixture-tested.
func preflightRefusalLine(session, tradeDate, trigger, reason string) string {
	return fmt.Sprintf("⛔ planner preflight refused %s: %s (session=%s trade_date=%s) — refusing to call the LLM with no market data (the 0-scenario fail-closed stub class); the read window retries next cycle",
		preflightTriggerClass(trigger), reason, session, tradeDate)
}

// PreflightBootLine (D7) names the class-36 accounting in the boot block.
func PreflightBootLine() string {
	return "preflight: scheduled reads bypass freshness in halt/weekend (class 36); executor halt-block unchanged (cmeSessionClosedSkip / IsCMEOpen)"
}
