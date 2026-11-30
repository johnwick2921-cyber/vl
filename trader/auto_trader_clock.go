package trader

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"vl/kernel"
	"vl/market"
	ntwire "vl/provider/ninjatrader"
	"vl/store"
	"vl/telemetry"
)

// P2 — THE CLOCK. Bar-close cadence + the skip-while-open gate. Both are GATED on
// day_plan being enabled for a futures trader, so the default (crypto / plan-off)
// keeps the scan-timer loop and same-side-refusal behavior byte-identical —
// additive + dormant until the owner arms day_plan at ★ RESTART 1.

// dayPlanEnabled is the shared activation for every P2 clock behavior: a futures
// (NinjaTrader) trader whose strategy has day_plan enabled. Default false → the
// whole clock is dormant and crypto/plan-off behavior is byte-identical.
func (at *AutoTrader) dayPlanEnabled() bool {
	if at.exchange != "ninjatrader" || at.config.StrategyConfig == nil {
		return false
	}
	dp := at.config.StrategyConfig.DayPlan
	return dp != nil && dp.PlanEnabled
}

// barCloseCadenceActive reports whether this trader should fire cycles on
// primary-TF bar closes instead of the scan timer.
// P10 note: since the owner ruling (2026-08-19) this only ARMS the cadence
// machinery; the MODE below decides whether the bar-close gate actually gates.
func (at *AutoTrader) barCloseCadenceActive() bool { return at.dayPlanEnabled() }

// Cadence modes (P10 — OWNER RULING 2026-08-19): the Studio scan interval is
// the ACTUAL decision cadence. "interval" (default) runs a full cycle every
// scheduler tick on the LATEST bar state including the forming primary-TF bar;
// "bar_close" is the legacy day-plan P2 gate (one cycle per closed primary
// bar), selectable per-trader in Studio, stored in traders.cadence_mode.
const (
	CadenceInterval = "interval"
	CadenceBarClose = "bar_close"
)

// cadenceMode resolves the trader's mode: explicit "bar_close" keeps the
// legacy gate; everything else (empty, "interval", garbage) is interval — the
// P10 default. Garbage never invents the stricter gate silently.
func (at *AutoTrader) cadenceMode() string {
	if at.config.CadenceMode == CadenceBarClose {
		return CadenceBarClose
	}
	return CadenceInterval
}

// skipNoNewData (P10.4) is the ONLY allowed interval-mode skip besides the
// existing gates: when a tick finds a byte-identical world — same newest
// primary-TF bar (open/high/low/close/volume, forming or not), and FLAT — the
// cycle is skipped with a logged reason instead of burning a paid AI call on
// an identical snapshot. Any bar mutation (a forming bar's close/volume moves
// on every real tick) or an open position runs the cycle.
func (at *AutoTrader) skipNoNewData(now time.Time) bool {
	if market.FuturesBarsProvider == nil {
		return false // no bar state to compare — never invent a skip
	}
	bars := market.FuturesBarsProvider(at.futuresSymbol(), at.primaryTimeframe(), 1)
	if len(bars) == 0 {
		return false
	}
	b := bars[len(bars)-1]
	sig := fmt.Sprintf("%d|%.4f|%.4f|%.4f|%.4f|%.4f", b.OpenTime, b.Open, b.High, b.Low, b.Close, b.Volume)
	if sig != at.lastCycleBarSig {
		at.lastCycleBarSig = sig
		return false
	}
	// Identical bar state — only skip when flat (in-position cycles are the
	// dashboard heartbeat and must keep running; PR #49 contract).
	if at.store != nil {
		if positions, err := at.store.Position().GetOpenPositions(at.id); err == nil && len(positions) > 0 {
			return false
		}
	}
	at.logInfof("⏭ cycle_skip=no_new_data — newest %s bar unchanged since the last cycle and flat; not burning an AI call on an identical snapshot. (%s)",
		at.primaryTimeframe(), kernel.FormatCT(now))
	return true
}

// evaluateWallClockSessionReads (class 32, 2026-08-31) runs the scheduled
// session reads on wall-clock, independent of bar arrival. It is invoked at the
// TOP of tickOnce, BEFORE the bar-close gate and the no-new-data dedup, so a
// quiet tape or the 16:00-17:00 CME halt can never delay a scheduled read.
// When a read starts while the market is halted, it logs the halt-fired line
// with the stored-bar age (4.3) so wall-clock authoring is never mistaken for a
// data bug. Halt-fired authoring from last stored bars is RULED CORRECT (4.2):
// a plan is structure judged on its facts snapshot; staleness at trade time is
// the executor guards' job (stale_reeval, gate-at-arm, dormant/rearm).
func (at *AutoTrader) evaluateWallClockSessionReads() {
	now := traderNow()
	fired := at.maybeRunSessionReadsAt(now)
	if len(fired) == 0 {
		return
	}
	if kernel.IsCMEOpen(now) {
		return // live tape — the ordinary path, no halt line
	}
	newestCT, ageMin, have := newestStoredBarInfo(at.futuresSymbol(), at.primaryTimeframe(), now)
	for _, f := range fired {
		at.logInfof(haltSessionReadLine(f.Session, at.primaryTimeframe(), now, newestCT, ageMin, have))
	}
}

// evaluateWallClockWeeklyRead (CLASS 36, 2026-09-01) — the Sunday 16:30 CT
// weekly read is WALL-CLOCK work like the session reads: it used to live
// inside runCycle (auto_trader_loop.go), behind the bar-close gate and the
// no-new-data dedup that class 32 hoisted the session reads above — so it was
// data-gated on a closed market (31 minutes late on 2026-08-30). It runs
// BEFORE evaluateWallClockSessionReads so the Sunday sequence holds: the weekly
// doc lands, then sundayAsiaDeferred (unchanged) lets the ASIA read follow.
// maybeRunWeeklyRead is idempotent (skip-fresh + in-flight claim) and reads
// STORED 1m bars — it has no freshness preflight to bypass.
func (at *AutoTrader) evaluateWallClockWeeklyRead() {
	at.maybeRunWeeklyRead(traderNow())
}

// newestStoredBarInfo reports the newest stored bar for the halt-fired log line.
func newestStoredBarInfo(symbol, tf string, now time.Time) (newestCT string, ageMin int, have bool) {
	if market.FuturesBarsProvider == nil {
		return "", 0, false
	}
	bars := market.FuturesBarsProvider(symbol, tf, 1)
	if len(bars) == 0 {
		return "", 0, false
	}
	b := bars[len(bars)-1]
	return kernel.FormatCT(time.UnixMilli(b.OpenTime)), int(now.Sub(time.UnixMilli(b.OpenTime)).Minutes()), true
}

// haltSessionReadLine is the pure log-line builder for a read fired during a
// CME halt (4.3) — fixture-tested for content and age math.
func haltSessionReadLine(session, tf string, now time.Time, newestCT string, ageMin int, have bool) string {
	if !have {
		return fmt.Sprintf("🗓 session read fired during halt (%s) — authoring with NO stored bars (bar cache empty)", session)
	}
	return fmt.Sprintf("🗓 session read fired during halt (%s) — authoring from last stored bars (newest %s %s, age %dm)", session, tf, newestCT, ageMin)
}

// skipWhileOpen (P2.2) reports whether the AI decision cycle should be skipped
// because the strategy is already holding a position — calmer and cheaper than
// per-decision same-side refusal. GATED on day_plan → dormant by default. The
// held trade is still managed independently: the NT8 OCO bracket, auto-breakeven,
// and close-sync/reconcile all run outside the decision cycle, so exits and flips
// (bracket/target/stop) are unaffected.
func (at *AutoTrader) skipWhileOpen() (bool, string) {
	if !at.dayPlanEnabled() || at.store == nil {
		return false, ""
	}
	positions, err := at.store.Position().GetOpenPositions(at.id)
	if err != nil || len(positions) == 0 {
		return false, ""
	}
	// P0 hotfix (2026-08-19) — the gate never trusts a stale local row against
	// live NT8 truth: bracket exits land in the store via the reconcile "sync"
	// path (≤~80s), and during that window this row is a phantom. On desync
	// (broker flat, store open): CRITICAL + no skip; the reconciler keeps
	// closing authority. See position_desync.go. POSITION_RECONCILE default on.
	if at.skipGateDesync(positions) {
		return false, ""
	}
	p := positions[0]
	return true, fmt.Sprintf("%d open (%s %s)", len(positions), p.Symbol, p.Side)
}

// primaryTimeframe is the strategy's primary bar interval (default 5m).
func (at *AutoTrader) primaryTimeframe() string {
	if at.config.StrategyConfig == nil {
		return "5m"
	}
	tf := at.config.StrategyConfig.Indicators.Klines.PrimaryTimeframe
	if tf == "" {
		return "5m"
	}
	return tf
}

func (at *AutoTrader) futuresSymbol() string {
	s := at.config.NinjaTraderSymbol
	if s == "" {
		return "MNQ"
	}
	return s
}

// sessionChainDate is the plan-chain identity date for a session: the CT date
// of the session INSTANCE the moment belongs to (P0-B), falling back to the
// midnight-roll planner date when the session has no parseable window.
func sessionChainDate(sess *kernel.SessionDef, now time.Time) string {
	if d, ok := kernel.PlanChainTradeDate(sess, now); ok {
		return d
	}
	return plannerTradeDateCT(now)
}

// latestClosedPrimaryBarMs returns the CloseTime (ms) of the most recent CLOSED
// primary-TF bar, ok=false when none is available (provider down / warming).
// Clock seam (class 60): the entry point owns the wall clock and does nothing
// else; the rule lives in the …At body so a test can state its own hour. A
// green suite is only evidence about the moment it ran.
func (at *AutoTrader) latestClosedPrimaryBarMs() (int64, bool) {
	return at.latestClosedPrimaryBarMsAt(time.Now())
}

func (at *AutoTrader) latestClosedPrimaryBarMsAt(now time.Time) (int64, bool) {
	if market.FuturesBarsProvider == nil {
		return 0, false
	}
	bars := market.FuturesBarsProvider(at.futuresSymbol(), at.primaryTimeframe(), 5)
	nowMs := now.UnixMilli()
	var latest int64
	for i := range bars {
		if bars[i].CloseTime < nowMs && bars[i].CloseTime > latest {
			latest = bars[i].CloseTime
		}
	}
	if latest == 0 {
		return 0, false
	}
	return latest, true
}

// barCloseGate decides whether a tick should run a decision cycle under bar-close
// cadence, and returns the updated last-close watermark. When cadence is not
// active it ALWAYS runs (scan-timer behavior unchanged). When active it runs only
// once per NEW primary-TF bar close — never mid-bar, and a restart resumes on the
// next close.
func barCloseGate(active bool, lastCloseMs, latestClosedMs int64, haveBar bool) (run bool, newLastMs int64) {
	if !active {
		return true, lastCloseMs
	}
	if !haveBar || latestClosedMs <= lastCloseMs {
		return false, lastCloseMs
	}
	return true, latestClosedMs
}

// ---- P2.3 — day-trader clock: last_entry + eod_flat ------------------------

// hhmmToMin parses "HH:MM" (24h) into minutes-since-midnight; ok=false on bad input.
func hhmmToMin(s string) (int, bool) {
	var h, m int
	n, err := fmt.Sscanf(strings.TrimSpace(s), "%d:%d", &h, &m)
	if err != nil || n != 2 || h < 0 || h > 23 || m < 0 || m > 59 {
		return 0, false
	}
	return h*60 + m, true
}

// ctMinutesNow returns now's minutes-since-midnight in America/Chicago.
func ctMinutesNow(now time.Time) int {
	loc := kernel.CTLocation()
	ct := now.In(loc)
	return ct.Hour()*60 + ct.Minute()
}

// timeReachedCT reports whether now's CT wall-clock is at/after hhmm. Correct for
// all-day-after-threshold gates (last-entry, eod-flat) — NOT for the planner read,
// which must fire only inside its session's window (see inSessionReadWindow).
func timeReachedCT(now time.Time, hhmm string) bool {
	target, ok := hhmmToMin(hhmm)
	if !ok {
		return false
	}
	return ctMinutesNow(now) >= target
}

// inSessionReadWindow (W1) reports whether now (CT) is inside a session's read
// window [ReadCT, WindowEndCT) — wrap-aware for midnight-spanning sessions (ASIA
// 16:55→02:00). This is the correct "should the planner read THIS session now"
// gate: it fires at the session's read time and stays valid through the session,
// but NEVER during another session's hours. This kills the spurious Sunday-17:00
// NY read (17:00 is past NY's 15:00 window end, so NY never fires there), so
// Monday's plan is built at the real 08:25 read, not from stale Sunday-evening data.
func inSessionReadWindow(now time.Time, readCT, windowEndCT string) bool {
	read, ok1 := hhmmToMin(readCT)
	end, ok2 := hhmmToMin(windowEndCT)
	if !ok1 || !ok2 {
		return false
	}
	n := ctMinutesNow(now)
	if end > read {
		return n >= read && n < end // same-day window (NY 08:25→15:00)
	}
	return n >= read || n < end // wraps midnight (ASIA 16:55→02:00)
}

// inDailyRollWindow (W1) reports whether now (CT) is in the trade-date roll-up
// window [15:00, 16:00) — after the RTH close, BEFORE the 16:00 CME maintenance
// break/17:00 roll. The current trade_date + P&L window are still the CLOSING
// day's here (they roll at 17:00), so the daily digest summarizes the RIGHT day;
// and it is reachable Mon–FRI (the old >=16:00 trigger fell inside the break, so
// it fired at 17:00+ with the NEW day's empty window, and Friday's never fired).
func inDailyRollWindow(now time.Time) bool {
	n := ctMinutesNow(now)
	return n >= 15*60 && n < 16*60
}

// effectiveEODFlatCT returns the flat time, pulled IN by a registered half-day
// early-close for the current CME session-day (holiday/half-day awareness via the
// session calendar — the single owner of a day's early close since the fold).
// P4 note (2026-08-19): the live flatten now resolves through halfDayCutoffMin
// (early_close − offset); this zero-offset form is kept for its tests/API.
func effectiveEODFlatCT(reg kernel.SessionRegistry, sessionDayKey, configFlat string) string {
	// FOLD (2026-09-07): one owner. The early close comes from the session
	// calendar, not from a registry map that could disagree with the gate.
	if early, ok := kernel.SessionEarlyCloseCTForKey(sessionDayKey); ok && strings.TrimSpace(early) != "" {
		em, ok1 := hhmmToMin(early)
		cm, ok2 := hhmmToMin(configFlat)
		if ok1 && (!ok2 || em < cm) {
			return early // half-day closes earlier → pull the flat in
		}
	}
	return configFlat
}

// lastEntryCT / eodFlatCT (the LEGACY day-scoped clock readers) DELETED by
// W-KNOB-PRUNE (2026-09-18) together with dp.LastEntryCT / dp.EODFlatCT: both
// were unreachable since the P2 session-scope redesign (2026-08-18). The live
// path is sessionCutoffCT + entryBlockedByLastEntry / enforceEODFlatAt below.

// sessionCutoffCT resolves "session end − offsetMin" as CT wall-clock minutes
// and as an "HH:MM" string, wrap-aware for midnight-spanning sessions (ASIA
// 17:00→02:00, offset 15 → 01:45). ok=false on malformed registry times.
func sessionCutoffCT(sess *kernel.SessionDef, offsetMin int) (cutoffMin int, hhmm string, ok bool) {
	endMin, okE := hhmmToMin(sess.WindowEndCT)
	if !okE {
		return 0, "", false
	}
	cutoffMin = ((endMin-offsetMin)%1440 + 1440) % 1440
	return cutoffMin, fmt.Sprintf("%02d:%02d", cutoffMin/60, cutoffMin%60), true
}

// pastSessionCutoff reports whether now (CT) is INSIDE the session window and
// at/after the session-relative cutoff. Comparison is done in minutes-since-
// session-start so a midnight wrap cannot invert it. Outside the window it is
// always false — the session-open gate, not last-entry, owns that refusal.
func pastSessionCutoff(now time.Time, sess *kernel.SessionDef, cutoffMin int) bool {
	startMin, okS := hhmmToMin(sess.WindowStartCT)
	endMin, okE := hhmmToMin(sess.WindowEndCT)
	if !okS || !okE {
		return false
	}
	sessLen := ((endMin-startMin)%1440 + 1440) % 1440
	nowOff := ((ctMinutesNow(now)-startMin)%1440 + 1440) % 1440
	cutOff := ((cutoffMin-startMin)%1440 + 1440) % 1440
	return nowOff < sessLen && nowOff >= cutOff
}

// entryBlockedByLastEntry (P2.3, session-scoped 2026-08-18) reports (reason,
// blocked): whether NEW entries are blocked because the ACTIVE session's
// last-entry cutoff (session end − last_entry_offset_min, America/Chicago,
// DST-correct via kernel.CTLocation) has passed. Gated on day_plan.
//
// THE BUG THIS REPLACES (incident B, zero-trade cause): the old body was
// timeReachedCT(now, "13:00") — a DAY-scoped comparison that stayed true from
// 13:00 CT to midnight, so the single NY-era cutoff refused every Asia-evening
// entry (live refusal observed at ~21:00 CT). Defect classes 2 (day-scope where
// session-scope required) and 3 (the 13:00 literal shadowing per-session
// config). The old lastEntryCT path is now unreachable from any gate.
//
// Outside every session window this gate never fires — the session gate owns
// that refusal — and the message names the session + resolved time.

// entryBlockedByLastEntryAt is the injectable-clock body, so the T1–T4 table
// tests can pin real CT instants (including a DST-transition date).
func (at *AutoTrader) entryBlockedByLastEntryAt(now time.Time) (string, bool) {
	if !at.dayPlanEnabled() && !at.mentorEnabled() {
		return "", false
	}
	sess, ok := at.sessionRegistry(now).ActiveSession(now)
	if !ok {
		return "", false // no session → the session-open gate is the refusal
	}
	offset := at.config.StrategyConfig.DayPlan.LastEntryOffsetFor(sess.Name)
	cutoffMin, hhmm, okC := sessionCutoffCT(sess, offset)
	if !okC {
		return "", false // malformed registry times — never invent a block
	}
	// P4 (ledger-close 2026-08-19) — a registered half-day pulls the LAST-ENTRY
	// cutoff in too: the cutoff resolves against early_close_CT − offset when
	// that is earlier (min semantics, same raw-minute convention as the flat
	// pull-in). Sessions that end before the early close are unaffected.
	if adj, adjHHMM, okH := halfDayCutoffMin(at.sessionRegistry(now), kernel.CMETradingDateKey(now), offset); okH && halfDayPullsIn(sess, adj, cutoffMin) {
		cutoffMin, hhmm = adj, adjHHMM
	}
	if pastSessionCutoff(now, sess, cutoffMin) {
		return fmt.Sprintf("past last-entry %s CT (%s)", hhmm, sess.Name), true
	}
	return "", false
}

// halfDayCutoffMin resolves "early_close_CT − offset" for the session-day's
// registered half-day (P4). ok=false when no half-day / unparseable value.
//
// tradingDateKey MUST be kernel.CMETradingDateKey(now) — the date the
// session closes on, which is how the calendar lists a shortened day. R22
// P1-B: both callers passed CMESessionDayKey(now) (the 17:00 START date, the
// day before), so 2026-09-07 / 11-27 / 12-24 never pulled anything in.
func halfDayCutoffMin(reg kernel.SessionRegistry, tradingDateKey string, offsetMin int) (int, string, bool) {
	early, ok := kernel.SessionEarlyCloseCTForKey(tradingDateKey)
	if !ok || strings.TrimSpace(early) == "" {
		return 0, "", false
	}
	em, okE := hhmmToMin(early)
	if !okE {
		return 0, "", false // fail-safe: garbage half-day never invents a cutoff
	}
	adj := ((em-offsetMin)%1440 + 1440) % 1440
	return adj, fmt.Sprintf("%02d:%02d", adj/60, adj%60), true
}

// halfDayPullsIn (E7-v2 fix) decides whether the half-day cutoff REPLACES the
// session-resolved one — compared in SESSION-RELATIVE minutes, wrap-safe. The
// raw-minute `adj < cutoff` compare could (a) map an out-of-window early close
// into a bogus earlier cutoff that pastSessionCutoff can never fire (silently
// REMOVING the original protection on custom registries) and (b) invert
// ordering across midnight-wrapped sessions. An early close outside this
// session's window truncates nothing → no pull-in (the dispatch 4.4 contract:
// only the session(s) the early close truncates move).
func halfDayPullsIn(sess *kernel.SessionDef, adjMin, cutoffMin int) bool {
	startMin, okS := hhmmToMin(sess.WindowStartCT)
	endMin, okE := hhmmToMin(sess.WindowEndCT)
	if !okS || !okE {
		return false
	}
	sessLen := ((endMin-startMin)%1440 + 1440) % 1440
	relAdj := ((adjMin-startMin)%1440 + 1440) % 1440
	relCut := ((cutoffMin-startMin)%1440 + 1440) % 1440
	return relAdj < sessLen && relAdj < relCut
}

// enforceEODFlat (P2.3, session-scoped 2026-08-18) force-flattens any open
// position at/after the ACTIVE session's flat time (session end −
// eod_flat_offset_min, half-day pull-in preserved) by routing DIRECTLY through
// the trader close path — bypassing hold-lock naturally (RECON #10). Returns
// true when it acted (the caller then skips the rest of the cycle). Gated on
// day_plan.
//
// THE TWIN BUG (class 7 of the last-entry fix): the old body was
// timeReachedCT(now, "14:45") — day-scoped, true 14:45 CT → midnight — which
// never mattered while the 13:00 last-entry bug guaranteed no Asia positions,
// but the moment Asia entries flow it would flatten each one ON SIGHT at, say,
// 21:00 CT. Fixing last-entry without this would have been worse than fixing
// neither.
//
// Scope: INSIDE the active session, flatten past its resolved flat time.
// BETWEEN sessions (the 14:45→17:00 CT gap, weekends) any open position is
// flattened too — that is by definition past the previous session's flat, and
// it preserves the old rule's one virtue: nothing rides through the close.
func (at *AutoTrader) enforceEODFlat() bool {
	return at.enforceEODFlatAt(traderNow()) // class 32 trader clock (== time.Now() in production)
}

func (at *AutoTrader) enforceEODFlatAt(now time.Time) bool {
	if at.store == nil || at.trader == nil {
		return false
	}
	// PEP MODE: the session registry flats at 14:45 CT; pep's flat is its own
	// setting (15:00 CT, pulled in to early close − margin) and runs in
	// pepFlatBeat. A pep trader is never flattened here, whatever else its
	// strategy carries.
	if at.pepEnabled() {
		return false
	}
	// m471 L1-1: on a SHORTENED day the flat is (early close − margin) on every
	// session and every path, independent of the registry — the market halts at
	// the close minute itself, and a flat sent then rides the holiday weekend.
	ecFlat, ecDue := earlyCloseFlatDue(now)
	if !at.dayPlanEnabled() && !at.mentorEnabled() {
		// integ P3-4 (2026-11-29): a plain AI trader has no session flat, but
		// nothing it holds may ride a SHORTENED day's halt either (Good Friday
		// 2026 halts 08:15 into a three-day weekend; every 12:00 holiday halts
		// until 17:00). Only the early-close flat applies to it — exits only,
		// never an entry gate. EARLY_CLOSE_FLAT_ALL=off restores the old scope.
		if !ecDue || !earlyCloseFlatAll() {
			return false
		}
	}
	reg := at.sessionRegistry(now)
	flat := "" // resolved wall-clock, for the log only
	if ecDue {
		flat = fmt.Sprintf("%s CT (early close − %dm)", ecFlat, earlyCloseFlatMarginMin)
	} else if sess, ok := reg.ActiveSession(now); ok {
		hhmm, past, okC := at.eodSessionFlatAt(reg, sess, now)
		if !okC {
			return false // malformed registry times — never invent a flatten
		}
		if !past {
			return false
		}
		flat = fmt.Sprintf("%s CT (%s)", hhmm, sess.Name)
	} else {
		// No active session: past every session's flat by definition.
		flat = "no active session"
	}
	// FLAT MEANS FLAT (D1, 2026-09-09) — THE BOOK IS RETIRED FIRST, WHETHER OR
	// NOT A POSITION EXISTS.
	//
	// This function used to read the open positions here and `return false` on
	// len(positions)==0 — BEFORE it reached the cancel below. So a session that
	// ended flat BY LUCK (nothing filled) left every resting arm alive at the
	// broker, past the close, into the next session's tape. Nothing said so:
	// the position was zero, so the book "looked" flat.
	//
	// The research's do-not is explicit — "Canceling remaining entries is part
	// of being flat" — and a resting entry past the close is exactly the risk a
	// session limit exists to end. So the cancel runs unconditionally and FIRST,
	// which also keeps the S-LIST CLOSER's ordering (2026-08-27): cancelling
	// before flattening kills the ≤2m window where a working limit could fill
	// after the flat (deep-verify hole 11). The same ordering guards the
	// session-end branch, the T1 force-flat, and the dormancy path.
	acted := false
	// A SWING4H arm rests past an ordinary flat (its 4h owns it), but not past a
	// shortened day's: the market closes inside its candle and does not reopen
	// until after the holiday (m471 L1-1).
	skipArms := armCancelSkip(skipSwingArms)
	if ecDue {
		skipArms = nil
	}
	n, unacked := at.cancelArmedOrdersSyncFiltered("session close — EOD flat", skipArms)
	if n > 0 {
		at.logWarnf("🔒 EOD-FLAT (%s): %d armed order(s) cancelled — the book is retired at the close, not just the position", flat, n)
		acted = true
	}
	if unacked > 0 {
		// NOT CANCELLED. These rows are held cancel_pending: the cancel was sent
		// (or could not be), no book confirmed it, and only ConfirmCancel may
		// promote them. The flatten proceeds — it is never held hostage by a
		// stuck ack — but the BOOK IS NOT PROVEN EMPTY on their account.
		at.logWarnf("⚠️ EOD-FLAT: %d armed cancel(s) UNCONFIRMED — held cancel_pending, NOT cancelled; flattening anyway, the settlement pass confirms against a snapshot or re-requests", unacked)
		acted = true
	}
	// Positions are read AFTER the cancel: a fill that won the race mid-cancel
	// must be flattened too.
	positions, err := at.store.Position().GetOpenPositions(at.id)
	if err != nil {
		// A24 — a failed read is not "flat". Say so and keep the cycle honest.
		at.logWarnf("⚠️ EOD-FLAT (%s): open-position read failed (%v) — flatness UNVERIFIED this cycle", flat, err)
		return acted
	}
	if len(positions) == 0 {
		// OUR TABLE IS EMPTY. That is one reader, and it is the one documented
		// to lag the broker by up to ~80s (position_desync.go:18). Ask the
		// broker before claiming the book is flat at the close.
		v := at.flatTruthAt(len(positions), now)
		if v.Disagrees() {
			// THE EXPENSIVE DIRECTION, AND IT ALARMS RATHER THAN ACTS.
			//
			// Closing these would mean issuing exits for positions our store has
			// no row for — a broker-side close path that has never run, invented
			// at the close, from a reader we have just discovered we disagree
			// with. A24: UNKNOWN takes no destructive branch. The honest and
			// safe move is to refuse the word "flat", say exactly what each
			// reader answered, and leave the position for the reconciler and the
			// owner rather than guessing at an exit.
			at.logErrorf("🚨 EOD-FLAT (%s): NOT FLAT — our table shows no open position and the BROKER REPORTS %d. %s. The close is proceeding with a position the ledger cannot see; this needs an owner. Nothing is auto-closed from the broker's answer alone.",
				flat, v.BrokerOpen, v.Why())
			telemetry.IncGateBlock(at.id, "flat_claim_refused_broker_disagrees")
			return true
		}
		if !v.ProvenFlat() {
			// UNVERIFIED is not FLAT. No link, or a failed read: say which, and
			// never print the word "flat" on one reader's say-so.
			at.logWarnf("⚠️ EOD-FLAT (%s): local table shows no open position but flatness is UNVERIFIED — %s. The close proceeds; the next cycle re-checks.",
				flat, v.Why())
			return acted
		}
		if acted {
			at.logWarnf("🕒 EOD-FLAT (%s): no open position — arms retired; book flat [%s]", flat, v.Why())
		}
		return acted
	}
	at.logWarnf("🕒 EOD-FLAT (%s): session close — flattening %d open position(s) via the trader close path.", flat, len(positions))
	for _, p := range positions {
		if isSwingPosition(p) {
			if !ecDue {
				at.logInfof("🕒 EOD-FLAT (%s): SWING4H position %d (%s) EXEMPT — held by the 4h (N4)", flat, p.ID, p.CitedScenarioID)
				continue
			}
			// m471 L1-1: the 4h hold is capped at the market close (swingHold),
			// and on a shortened day that close is followed by the holiday —
			// the hold-close on the bar ending AT the close would go into a
			// halted book. The swing is flat with the rest, before the close.
			at.logWarnf("🕒 EOD-FLAT (%s): SWING4H position %d (%s) NOT exempt on a shortened day — the 4h hold ends at the early close; flattening before it", flat, p.ID, p.CitedScenarioID)
		}
		at.flattenPositionAt(p, "🕒 EOD-FLAT", now)
	}
	return true
}

// t1ForceFlatLead is how many minutes BEFORE a T1 (red-news) blackout starts
// that existing positions are force-closed (research v5 C.5: FOMC/NFP positions
// forced closed at T-2 min; the blackout itself starts T1BlackoutMinutes before
// the event, so closing at blackout−2min is strictly earlier = safer).
const t1ForceFlatLead = 2

// limitClosePrice computes the favorable-side limit exit price for the 4.3
// limit-then-market flatten: LONG exits at close + ticks*tick, SHORT at
// close − ticks*tick. Returns 0 when the inputs can't produce a sane price.
func limitClosePrice(close float64, ticks int, tick float64, long bool) float64 {
	if ticks <= 0 || tick <= 0 || close <= 0 {
		return 0
	}
	if long {
		return close + float64(ticks)*tick
	}
	return close - float64(ticks)*tick
}

// flattenPosition (4.3) closes ONE open position. With the dormant default
// (LimitCloseTicks 0) it is byte-identical to the historical market flatten:
// market close + bracket cancel. When enabled it FIRST places a limit exit
// LimitCloseTicks beyond the latest 1m bar close (favorable side; entry-price
// fallback when bars are unavailable), KEEPS the protective bracket during the
// limit's life (the C# cancels it on the limit fill), and schedules a market
// fallback after LimitCloseMarketAfterS — the fallback re-checks the
// original durable position identity, so a filled limit or known replacement
// no-ops. The broker close protocol has no position-ID fence: DB lag can still
// hide a broker-side replacement. This check is not an atomic broker identity
// guarantee (W117-F F6, ports #117 94e08cf0).
//
// m471 L2-1 — ONE EXIT IN FLIGHT. The AddOn sizes every "-lx" limit exit to the
// account's WHOLE position, so two resting at once flatten and then REVERSE the
// position (live 2026-10-30 14:45:21, trader 12345: EOD flat ran twice in one
// second, rows 723/724, an unprotected LONG 1 marked manual). Every caller
// re-runs while close-sync still reads the row OPEN, so an exit in flight is
// recorded by position ID AND by (account, symbol, side) — the second covers a
// caller with no durable ID and a duplicate row of the same position. A repeat
// call never sends a second order: before the in-flight exit's market deadline
// it returns; after it, it escalates THAT exit to the market close (NT8's
// Flatten closes the position and cancels the resting -lx with it); once the
// market close is sent, repeats inside exitInFlightHold send nothing.
func (at *AutoTrader) flattenPosition(p *store.TraderPosition, tag string) {
	at.flattenPositionAt(p, tag, time.Now())
}

// flattenPositionAt is flattenPosition on the caller's clock (class 113): the
// in-flight record's send time, market deadline and hold are read from now.
func (at *AutoTrader) flattenPositionAt(p *store.TraderPosition, tag string, now time.Time) {
	// Copy caller-owned state before a timer captures it.
	position := *p
	p = &position
	if at.config.LimitCloseTicks > 0 {
		at.limitFlattenMu.Lock()
		defer at.limitFlattenMu.Unlock()
		if at.limitFlattenStopped {
			return
		}
		if pending := at.inFlightExitLocked(p, now); pending != nil {
			at.repeatFlattenLocked(pending, tag, now)
			return
		}
	}
	side := flattenSide(p)
	closeMarket := func() bool { return at.sendMarketClose(p.Symbol, side, tag) }

	ticks := at.config.LimitCloseTicks
	if ticks <= 0 {
		// Dormant default — byte-identical to the historical flatten.
		if closeMarket() {
			if err := at.trader.CancelStopOrders(p.Symbol); err != nil {
				at.logWarnf("%s: cancel bracket %s failed (non-fatal): %v", tag, p.Symbol, err)
			}
		}
		return
	}

	// Limit-then-market (active only when EOD_FLAT_LIMIT_TICKS > 0).
	ref := 0.0
	if market.FuturesBarsProvider != nil {
		if bars := market.FuturesBarsProvider(p.Symbol, "1m", 3); len(bars) > 0 {
			ref = bars[len(bars)-1].Close
		}
	}
	if ref <= 0 {
		ref = p.EntryPrice
	}
	limit := limitClosePrice(ref, ticks, market.FuturesTickSize(p.Symbol), side == "LONG")
	type limitCloser interface {
		CloseWithLimit(symbol, side string, quantity float64, limitPrice float64) (map[string]interface{}, error)
	}
	lc, ok := at.trader.(limitCloser)
	if !ok || limit <= 0 {
		// No limit support or no sane reference — market close, bracket cancel.
		if closeMarket() {
			_ = at.trader.CancelStopOrders(p.Symbol)
		}
		return
	}
	// m471 L2 review-1: the in-memory record does not survive a process restart
	// or a new trader instance, and the AddOn ignores cancel_order for a -lx.
	// The fresh book is the record that survives: a -lx already working there
	// (or a book we cannot read) means a second limit exit could reverse the
	// position, so this flatten closes at MARKET (NT8's Flatten also cancels
	// the resting -lx).
	if why := at.limitExitBlockedByBook(p.Symbol, now); why != "" {
		at.logWarnf("%s: %s — closing %s %s at MARKET, NOT a second whole-position limit exit", tag, why, p.Symbol, side)
		_ = at.marketExitLocked(p, tag, now, nil)
		return
	}
	res, err := lc.CloseWithLimit(p.Symbol, side, 0, limit)
	if err != nil {
		at.logWarnf("%s: limit close %s %s failed (%v) — market fallback now", tag, p.Symbol, p.Side, err)
		if closeMarket() {
			_ = at.trader.CancelStopOrders(p.Symbol)
		}
		return
	}
	at.logInfof("%s: limit exit submitted %s %s @ %.2f (market fallback in %ds)",
		tag, p.Symbol, side, limit, at.config.LimitCloseMarketAfterS)
	after := time.Duration(at.config.LimitCloseMarketAfterS) * time.Second
	if after <= 0 {
		after = 10 * time.Second
	}
	closeID, _ := res["signal_id"].(string)
	pending := &pendingLimitFlatten{position: *p, key: flattenKeyOf(p), tag: tag, after: after,
		closeSignalID: closeID, sentAt: now, deadline: now.Add(after)}
	durable := p.ID > 0 && p.TraderID == at.id
	// Recorded BEFORE the identity check: an ID-less exit is still in flight.
	at.registerLimitFlattenLocked(pending, durable)
	if !durable {
		at.logWarnf("%s: no durable position identity for %s; refusing delayed market fallback (a repeat flatten after %ds escalates this exit to market; none sends a second limit)",
			tag, p.Symbol, int(after.Seconds()))
		return
	}
	pending.timer = time.AfterFunc(after, func() { at.finishLimitFlatten(pending) })
}

// exitInFlightHold is the floor on how long a SENT market close keeps its
// in-flight record. Close-sync can lag the broker by up to ~80 s (m471 L2-1),
// so for that long a caller may still read the row OPEN; any send inside the
// hold could land on a position the first close already ended.
const exitInFlightHold = 90 * time.Second

// pendingLimitFlatten owns an immutable snapshot, never a symbol/side surrogate ID.
type pendingLimitFlatten struct {
	position store.TraderPosition
	key      string // flattenKeyOf: ACCOUNT|SYMBOL|SIDE (m471 L2-1)
	tag      string
	after    time.Duration
	timer    *time.Timer // nil: no durable identity, so no timed fallback
	// closeSignalID is the close_position signal id; the AddOn names the
	// resting exit "<closeSignalID>-lx" (m471 L2-3). Empty: the broker did not
	// report one.
	closeSignalID string
	sentAt        time.Time
	deadline      time.Time // sentAt+after: a repeat past it escalates to market
	marketSentAt  time.Time // non-zero: the market close for THIS exit was sent
	// escalateNow (m471 L2 review): the next repeat flatten escalates THIS exit
	// to market at once, deadline or not — set when Stop killed the fallback
	// timer (the -lx may still rest: the AddOn ignores cancel_order for it) and
	// when NT8 rejected the market close (reopenRejectedExit).
	escalateNow bool
	// fallbackRetired: Stop killed this exit's timer. A callback already queued
	// behind the lock must not dispatch, even after a later Start.
	fallbackRetired bool
}

func flattenSide(p *store.TraderPosition) string {
	if strings.EqualFold(p.Side, "LONG") {
		return "LONG"
	}
	return "SHORT"
}

// flattenKeyOf is the (account, symbol, side) identity of an exit. An empty
// account is a caller that cannot name one (the protection reconciler's
// synthesized position); flattenKeysMatch treats it as THIS trader's account.
func flattenKeyOf(p *store.TraderPosition) string {
	return strings.ToUpper(strings.TrimSpace(p.Account)) + "|" + market.Normalize(p.Symbol) + "|" + flattenSide(p)
}

func flattenKeysMatch(a, b string) bool {
	if a == b {
		return true
	}
	ai, bi := strings.IndexByte(a, '|'), strings.IndexByte(b, '|')
	if ai < 0 || bi < 0 || a[ai:] != b[bi:] {
		return false
	}
	return ai == 0 || bi == 0 // one side named no account
}

func (at *AutoTrader) holdFor(pending *pendingLimitFlatten) time.Duration {
	if pending.after > exitInFlightHold {
		return pending.after
	}
	return exitInFlightHold
}

// registerLimitFlattenLocked records an exit in flight. Caller holds limitFlattenMu.
func (at *AutoTrader) registerLimitFlattenLocked(pending *pendingLimitFlatten, byID bool) {
	if at.limitFlattensByKey == nil {
		at.limitFlattensByKey = make(map[string]*pendingLimitFlatten)
	}
	if old := at.limitFlattensByKey[pending.key]; old != nil {
		at.dropLimitFlattenLocked(old)
	}
	at.limitFlattensByKey[pending.key] = pending
	if !byID {
		return
	}
	if at.limitFlattens == nil {
		at.limitFlattens = make(map[int64]*pendingLimitFlatten)
	}
	if old := at.limitFlattens[pending.position.ID]; old != nil {
		at.dropLimitFlattenLocked(old)
	}
	at.limitFlattens[pending.position.ID] = pending
}

// dropLimitFlattenLocked forgets an exit. Caller holds limitFlattenMu.
func (at *AutoTrader) dropLimitFlattenLocked(pending *pendingLimitFlatten) {
	if pending.timer != nil {
		pending.timer.Stop()
	}
	if at.limitFlattens[pending.position.ID] == pending {
		delete(at.limitFlattens, pending.position.ID)
	}
	if at.limitFlattensByKey[pending.key] == pending {
		delete(at.limitFlattensByKey, pending.key)
	}
}

// inFlightExitLocked returns the exit in flight for p — by its ID, else by
// (account, symbol, side) — after retiring market closes past their hold.
// Caller holds limitFlattenMu.
func (at *AutoTrader) inFlightExitLocked(p *store.TraderPosition, now time.Time) *pendingLimitFlatten {
	for _, pending := range at.limitFlattensByKey {
		if !pending.marketSentAt.IsZero() && now.Sub(pending.marketSentAt) >= at.holdFor(pending) {
			at.dropLimitFlattenLocked(pending)
		}
	}
	if p.ID > 0 {
		if pending := at.limitFlattens[p.ID]; pending != nil {
			return pending
		}
	}
	key := flattenKeyOf(p)
	if pending := at.limitFlattensByKey[key]; pending != nil {
		return pending
	}
	for k, pending := range at.limitFlattensByKey {
		if flattenKeysMatch(k, key) {
			return pending
		}
	}
	return nil
}

// repeatFlattenLocked answers a flatten for a position whose exit is already in
// flight: it never places a second exit (m471 L2-1). Caller holds limitFlattenMu.
func (at *AutoTrader) repeatFlattenLocked(pending *pendingLimitFlatten, tag string, now time.Time) {
	p := pending.position
	if !pending.marketSentAt.IsZero() {
		at.logInfof("%s: market close for %s %s already sent %s ago (exit by %s) — not sending another",
			tag, p.Symbol, flattenSide(&p), now.Sub(pending.marketSentAt).Round(time.Second), pending.tag)
		return
	}
	if !pending.escalateNow && now.Before(pending.deadline) {
		at.logInfof("%s: limit exit %s for %s %s already resting (sent %s ago by %s) — not sending a second whole-position exit; its market fallback follows",
			tag, shortID(pending.closeSignalID), p.Symbol, flattenSide(&p), now.Sub(pending.sentAt).Round(time.Second), pending.tag)
		return
	}
	at.logWarnf("%s: limit exit %s for %s %s unresolved after %s — escalating THAT exit to the market close (no second limit)",
		tag, shortID(pending.closeSignalID), p.Symbol, flattenSide(&p), now.Sub(pending.sentAt).Round(time.Second))
	at.escalateLimitFlattenLocked(pending, tag, now)
}

// escalateLimitFlattenLocked sends the market close for an exit in flight.
// NT8's Flatten also cancels the resting -lx. On a send failure the record stays
// so the next caller retries. Caller holds limitFlattenMu.
func (at *AutoTrader) escalateLimitFlattenLocked(pending *pendingLimitFlatten, tag string, now time.Time) bool {
	return at.escalateLimitFlattenIfLocked(pending, tag, now, nil) == nil
}

func (at *AutoTrader) escalateLimitFlattenIfLocked(pending *pendingLimitFlatten, tag string, now time.Time, guard func() error) error {
	p := pending.position
	if err := at.sendMarketCloseIf(p.Symbol, flattenSide(&p), tag, guard); err != nil {
		return err
	}
	_ = at.trader.CancelStopOrders(p.Symbol)
	pending.marketSentAt = now
	pending.escalateNow = false
	if pending.timer != nil {
		pending.timer.Stop()
	}
	return nil
}

// sendMarketClose is the one market close: CloseLong/CloseShort with 0 = all.
func (at *AutoTrader) sendMarketClose(symbol, side, tag string) bool {
	return at.sendMarketCloseIf(symbol, side, tag, nil) == nil
}

// sendMarketCloseIf is sendMarketClose behind a guard (nil = always), asked
// immediately before the close frame is written; ntwire.ErrSendWithheld = not sent.
func (at *AutoTrader) sendMarketCloseIf(symbol, side, tag string, guard func() error) error {
	g, guarded := at.trader.(interface {
		CloseAllIf(side string, guard func() error) error
	})
	var e error
	switch {
	case guard != nil && guarded:
		if side == "LONG" {
			e = g.CloseAllIf("long", guard)
		} else {
			e = g.CloseAllIf("short", guard)
		}
	default:
		if guard != nil { // a broker with no guarded close: ask just before
			if e = guard(); e != nil {
				break
			}
		}
		if side == "LONG" {
			_, e = at.trader.CloseLong(symbol, 0) // 0 = close all
		} else {
			_, e = at.trader.CloseShort(symbol, 0)
		}
	}
	if e != nil && !errors.Is(e, ntwire.ErrSendWithheld) {
		at.logErrorf("%s: close %s %s failed: %v", tag, symbol, side, e)
	}
	return e
}

// flattenPositionAtMarket is the EMERGENCY close (m471 L2-2): always a market
// close plus bracket cancel, whatever EOD_FLAT_LIMIT_TICKS says, through the
// same in-flight record as flattenPosition. A resting limit exit for the same
// (account, symbol, side) is escalated rather than stacked; a market close sent
// inside exitInFlightHold is not re-sent. It returns what happened on the wire,
// so an alert never claims a close that was not sent. guard (look twice; nil =
// always) is asked after the wait for limitFlattenMu, as the last step before a
// close frame is written.
func (at *AutoTrader) flattenPositionAtMarket(p *store.TraderPosition, tag string, now time.Time, guard func() error) marketFlatOutcome {
	position := *p
	p = &position
	at.limitFlattenMu.Lock()
	defer at.limitFlattenMu.Unlock()
	if pending := at.inFlightExitLocked(p, now); pending != nil {
		if !pending.marketSentAt.IsZero() {
			at.logWarnf("%s: market close for %s %s already in flight (sent %s ago by %s) — NOT re-sent this pass",
				tag, p.Symbol, flattenSide(p), now.Sub(pending.marketSentAt).Round(time.Second), pending.tag)
			return marketFlatInFlight
		}
		at.logWarnf("%s: limit exit %s for %s %s is resting — escalating it to the market close now",
			tag, shortID(pending.closeSignalID), p.Symbol, flattenSide(p))
		return marketFlatOutcomeOf(at.escalateLimitFlattenIfLocked(pending, tag, now, guard))
	}
	return marketFlatOutcomeOf(at.marketExitLocked(p, tag, now, guard))
}

// marketFlatOutcome is what flattenPositionAtMarket put on the wire.
type marketFlatOutcome int

const (
	marketFlatFailed   marketFlatOutcome = iota // the close frame was NOT written
	marketFlatSent                              // written now (sent is not filled)
	marketFlatInFlight                          // an earlier market close still stands; nothing written now
	marketFlatWithheld                          // the guard said no; nothing written
)

func marketFlatOutcomeOf(err error) marketFlatOutcome {
	switch {
	case err == nil:
		return marketFlatSent
	case errors.Is(err, ntwire.ErrSendWithheld):
		return marketFlatWithheld
	}
	return marketFlatFailed
}

// marketExitLocked sends a fresh market close plus bracket cancel and records it
// in flight (held for exitInFlightHold). Caller holds limitFlattenMu.
func (at *AutoTrader) marketExitLocked(p *store.TraderPosition, tag string, now time.Time, guard func() error) error {
	if err := at.sendMarketCloseIf(p.Symbol, flattenSide(p), tag, guard); err != nil {
		return err
	}
	if err := at.trader.CancelStopOrders(p.Symbol); err != nil {
		at.logWarnf("%s: cancel bracket %s failed (non-fatal): %v", tag, p.Symbol, err)
	}
	durable := p.ID > 0 && p.TraderID == at.id
	at.registerLimitFlattenLocked(&pendingLimitFlatten{position: *p, key: flattenKeyOf(p), tag: tag,
		after: exitInFlightHold, sentAt: now, deadline: now, marketSentAt: now}, durable)
	return nil
}

// limitExitBlockedByBook (m471 L2 review-1) reads this trader's FRESH broker
// book before a limit exit is placed. It returns why a limit must NOT be sent:
// a "-lx" already working on this instrument (left by a previous process, a
// previous trader instance, or a Stop whose cancel_order the AddOn ignored), or
// a book that cannot rule one out (none received, or older than
// snapshotMaxAge — A24: an unverifiable book is not an empty book). "" = clear.
// A trader with no broker book (not NT8) has only the in-memory record.
func (at *AutoTrader) limitExitBlockedByBook(symbol string, now time.Time) string {
	if at.armedTrader() == nil {
		return ""
	}
	book, have, age := at.liveBook(now)
	if !have {
		return "no order snapshot has been received on this link, so a limit exit already working cannot be ruled out"
	}
	if maxAge := snapshotMaxAge(); maxAge > 0 && age > maxAge {
		return fmt.Sprintf("the order book is %s old (bound %s), so a limit exit already working cannot be ruled out",
			age.Round(time.Second), maxAge.Round(time.Second))
	}
	root := instrumentRoot(symbol)
	for _, o := range book {
		if !o.IsWorking() || !isLimitExit(o.Name) {
			continue
		}
		// An order with no symbol (an older AddOn) cannot be proven to be on
		// another instrument — it counts.
		if s := strings.TrimSpace(o.Symbol); s != "" && instrumentRoot(s) != root {
			continue
		}
		return fmt.Sprintf("limit exit %s (order %s) is already WORKING at the broker (book age %s)",
			shortID(o.Name), shortID(o.OrderID), age.Round(time.Second))
	}
	return ""
}

// reopenRejectedExit (m471 L2 review-2) is called for every
// position_close_rejected frame: NT8 refused the close, so the position is STILL
// OPEN and the exit is NOT in flight. A market close recorded for that (account,
// symbol, side) loses its exitInFlightHold, and a resting limit record is
// marked for immediate escalation, so the very next pass re-sends at MARKET —
// never a second limit. It returns how many records it reopened.
func (at *AutoTrader) reopenRejectedExit(r ntwire.PositionCloseRejectedPayload) int {
	probe := store.TraderPosition{Account: r.Account, Symbol: r.Symbol, Side: r.PositionSide}
	key := flattenKeyOf(&probe)
	at.limitFlattenMu.Lock()
	defer at.limitFlattenMu.Unlock()
	n := 0
	for k, pending := range at.limitFlattensByKey {
		if !flattenKeysMatch(k, key) {
			continue
		}
		at.logWarnf("%s: NT8 REJECTED the close of %s %s (%s) — the exit is no longer in flight; the next pass re-sends it at MARKET",
			pending.tag, pending.position.Symbol, flattenSide(&pending.position), strings.TrimSpace(r.Reason))
		pending.marketSentAt = time.Time{}
		pending.escalateNow = true
		n++
	}
	return n
}

// cancelLimitExitLocked sends cancel_order for the exit's resting -lx (m471
// L2-3), by the close signal id the AddOn names it from. SENT is not CONFIRMED:
// until a fresh book stops listing the -lx, adjudicateAccountContract reads a
// working -lx with no position as LIVE, so no entry places beside it.
func (at *AutoTrader) cancelLimitExitLocked(pending *pendingLimitFlatten, why string) {
	p := pending.position
	if pending.closeSignalID == "" {
		at.logWarnf("%s: %s — the resting limit exit for %s %s has no recorded signal id and cannot be cancelled by name; while the book shows it working with no position, no entry places",
			pending.tag, why, p.Symbol, flattenSide(&p))
		return
	}
	c, ok := at.trader.(interface{ CancelOrder(signalID string) error })
	if !ok {
		at.logWarnf("%s: %s — this broker cannot cancel limit exit %s-lx by signal; while the book shows it working with no position, no entry places",
			pending.tag, why, shortID(pending.closeSignalID))
		return
	}
	if err := c.CancelOrder(pending.closeSignalID); err != nil {
		at.logErrorf("%s: %s — cancel_order for limit exit %s-lx failed: %v; while the book shows it working with no position, no entry places",
			pending.tag, why, shortID(pending.closeSignalID), err)
		return
	}
	at.logWarnf("%s: %s — cancel_order SENT for resting limit exit %s-lx (%s %s); SENT is not CONFIRMED — until the book stops listing it, no entry places",
		pending.tag, why, shortID(pending.closeSignalID), p.Symbol, flattenSide(&p))
}

func (at *AutoTrader) stopLimitFlattens() {
	at.limitFlattenMu.Lock()
	defer at.limitFlattenMu.Unlock()
	at.limitFlattenStopped = true
	// m471 L2 review-1: the records are KEPT across Stop/Start. The AddOn ignores
	// the cancel_order below for a -lx, so the exit may still rest after Start;
	// dropping its record let the next flatten place a SECOND whole-position
	// limit beside it (the 2026-10-30 reversal). Each kept exit loses its timer
	// and escalates to market on the next flatten after Start; a sent market
	// close keeps its hold. A new process or instance has no records — the
	// fresh-book check in flattenPositionAt covers that path.
	retire := func(pending *pendingLimitFlatten) {
		if pending.timer != nil {
			pending.timer.Stop()
		}
		pending.fallbackRetired = true
		pending.escalateNow = true
	}
	for _, pending := range at.limitFlattensByKey {
		if pending.marketSentAt.IsZero() && !pending.fallbackRetired {
			at.cancelLimitExitLocked(pending, "trader stopping")
		}
		retire(pending)
	}
	for _, pending := range at.limitFlattens {
		retire(pending)
	}
}

func (at *AutoTrader) finishLimitFlatten(pending *pendingLimitFlatten) {
	// Holding the lock through dispatch makes Stop wait for an already-running
	// callback and prevents any old callback from dispatching after Stop returns.
	at.limitFlattenMu.Lock()
	defer at.limitFlattenMu.Unlock()
	p := pending.position
	if at.limitFlattenStopped || pending.fallbackRetired || at.limitFlattens[p.ID] != pending {
		return
	}
	if !pending.marketSentAt.IsZero() {
		return // a repeat caller already escalated THIS exit to market
	}
	// From here on an unresolved exit KEEPS its record (deadline passed): a
	// repeat flatten escalates it to market instead of sending a second limit.
	if at.store == nil {
		return
	}
	open, err := at.store.Position().GetOpenPositions(at.id)
	if err != nil {
		return
	}
	for _, po := range open {
		if po.ID != p.ID && po.Account == p.Account && market.Normalize(po.Symbol) == market.Normalize(p.Symbol) && strings.EqualFold(po.Side, p.Side) {
			at.logWarnf("%s: ambiguous open position rows for %s; refusing delayed fallback", pending.tag, p.Symbol)
			return
		}
	}
	for _, po := range open {
		if po.ID != p.ID || po.EntryOrderID != p.EntryOrderID || po.EntryTime != p.EntryTime ||
			po.Account != p.Account || po.ExchangeID != p.ExchangeID || po.ExchangePositionID != p.ExchangePositionID ||
			po.Symbol != p.Symbol || !strings.EqualFold(po.Side, p.Side) {
			continue
		}
		at.logWarnf("%s: limit unfilled after %ds — market flatten position %d %s %s", pending.tag, int(pending.after.Seconds()), p.ID, p.Symbol, p.Side)
		var cerr error
		if strings.EqualFold(p.Side, "LONG") {
			_, cerr = at.trader.CloseLong(p.Symbol, 0)
		} else {
			_, cerr = at.trader.CloseShort(p.Symbol, 0)
		}
		if cerr != nil {
			at.logErrorf("%s: fallback close position %d failed; preserving protection: %v", pending.tag, p.ID, cerr)
			return
		}
		_ = at.trader.CancelStopOrders(p.Symbol)
		pending.marketSentAt = time.Now()
		return
	}
	// The original position is no longer open: the -lx filled, or the bracket,
	// a manual close or another flatten ended it, or a replacement took its row.
	// A -lx that did not fill would outlive it and open a position (m471 L2-3).
	at.cancelLimitExitLocked(pending, fmt.Sprintf("position %d no longer open", p.ID))
	at.dropLimitFlattenLocked(pending)
}

// t1ForceFlatDue reports whether nowMin (CT minute-of-day) falls inside
// [window.Start − lead, window.End] for any T1 window, returning the matching
// label ("" = not due). Wrap-aware, same range math as kernel.InT1Blackout.
func t1ForceFlatDue(nowMin int, windows []kernel.CTWindow, lead int) string {
	for _, w := range windows {
		start := (w.Start - lead + 1440) % 1440
		in := false
		if w.End >= start {
			in = nowMin >= start && nowMin <= w.End
		} else {
			in = nowMin >= start || nowMin <= w.End
		}
		if in {
			return w.Label
		}
	}
	return ""
}

// enforceT1ForceFlat closes any open position from t1ForceFlatLead minutes
// before each T1 blackout window through the end of that window. Same shape as
// enforceEODFlatAt: gated dormant (day_plan), never invents a flatten outside
// an active session, close is retried each cycle while positions remain open
// (GetOpenPositions only returns open ones, so retries are naturally
// idempotent). Windows come from currentT1Windows — so the fail-closed static
// fallback protects this path too.
func (at *AutoTrader) enforceT1ForceFlat() bool {
	return at.enforceT1ForceFlatAt(time.Now())
}

func (at *AutoTrader) enforceT1ForceFlatAt(now time.Time) bool {
	if (!at.dayPlanEnabled() && !at.mentorEnabled()) || at.store == nil || at.trader == nil {
		return false
	}
	if at.pepEnabled() {
		return false // PEP MODE: pep's exits are its own (pepFlatBeat); no news flat
	}
	if _, ok := at.sessionRegistry(now).ActiveSession(now); !ok {
		return false // no active session — never flatten from an invented clock
	}
	windows := at.currentT1Windows(now)
	if len(windows) == 0 {
		return false
	}
	due := t1ForceFlatDue(ctMinutesNow(now), windows, t1ForceFlatLead)
	if due == "" {
		return false
	}
	// NEWS-HYGIENE (2026-08-29) — cancel FIRST, BEFORE the open-position
	// check: a FLAT trader with a working armed limit must not let that
	// limit fill into the print. The pre-wave order only cancelled when a
	// position existed, so a resting limit survived the whole window.
	n, unacked := at.cancelArmedOrdersSync("news_window")
	if n > 0 {
		at.logWarnf("🔒 T1-FORCE-FLAT: %d armed order(s) cancelled before the red-news window", n)
	}
	if unacked > 0 {
		at.logWarnf("⚠️ T1-FORCE-FLAT: %d armed cancel(s) UNCONFIRMED — held cancel_pending, NOT cancelled; the settlement pass owns them", unacked)
	}
	positions, err := at.store.Position().GetOpenPositions(at.id)
	if err != nil {
		// A24 — an unreadable book is not an empty one, and this is the
		// two-minutes-before-red-news path. The EOD flatten closed this hole on
		// 2026-09-09; its sibling two functions away collapsed the same failure
		// into "flat" and let the position ride the print in silence.
		at.logWarnf("⚠️ T1-FORCE-FLAT (%s): open-position read failed (%v) — flatness UNVERIFIED going into the red-news window", due, err)
		return n+unacked > 0
	}
	if len(positions) == 0 {
		// Two minutes before a red-news print is the worst moment to believe one
		// reader. Same check as the EOD path, same reason.
		v := at.flatTruthAt(len(positions), now)
		if v.Disagrees() {
			at.logErrorf("🚨 T1-FORCE-FLAT (%s): NOT FLAT — our table shows no open position and the BROKER REPORTS %d. %s. Entering the red-news window with a position the ledger cannot see; this needs an owner. Nothing is auto-closed from the broker's answer alone.",
				due, v.BrokerOpen, v.Why())
			telemetry.IncGateBlock(at.id, "flat_claim_refused_broker_disagrees")
			return true
		}
		if !v.ProvenFlat() {
			at.logWarnf("⚠️ T1-FORCE-FLAT (%s): local table shows no open position but flatness is UNVERIFIED — %s. Entering the red-news window unproven.",
				due, v.Why())
		}
		return n+unacked > 0 // the arm-cancel above is the whole job
	}
	at.logWarnf("📰 T1-FORCE-FLAT (%s): flattening %d open position(s) — red-news forced close at T-%dmin (research v5 C.5).", due, len(positions), t1ForceFlatLead)
	for _, p := range positions {
		at.flattenPositionAt(p, "📰 T1-FORCE-FLAT", now)
	}
	return true
}

// recordExcursionForClosedSymbol (P2.4) processes the just-closed trade for the
// AI-emitted-close path. W5 — the SAME analytics also fire from the loop poll for
// real exits (NT8 OCO / EOD-flat / manual), so no exit path is missed.
func (at *AutoTrader) recordExcursionForClosedSymbol(symbol string) {
	if !at.dayPlanEnabled() || at.store == nil {
		return
	}
	closed, err := at.store.Position().GetClosedPositions(at.id, 1)
	if err != nil || len(closed) == 0 {
		return
	}
	if p := closed[0]; p.Symbol == symbol {
		at.recordClosedTradeAnalytics(p)
	}
}

// recordClosedTradeAnalytics (W5) computes MAE/MFE + the A–F adherence grade +
// the matched-random reaction verdict for ONE closed trade. Idempotent (a graded
// row is skipped), so the AI-close call and the loop poll never double-process.
// Gated on day_plan → dormant for crypto / plan-off.
// Clock seam (class 60): the entry point owns the wall clock and does nothing
// else; the rule lives in the …At body so a test can state its own hour.
func (at *AutoTrader) recordClosedTradeAnalytics(p *store.TraderPosition) {
	at.recordClosedTradeAnalyticsAt(time.Now(), p)
}

func (at *AutoTrader) recordClosedTradeAnalyticsAt(now time.Time, p *store.TraderPosition) {
	recordResearchOutcomeAt(p, now)
	if p == nil || p.AdherenceGrade != "" { // already processed
		return
	}
	// SEAM ROWS ARE NEVER GRADED (owner ruling 2026-09-03) — skip them BEFORE the
	// excursion path. A test-seam close never receives a grade (the grade flag is
	// this path's idempotency marker), so without this guard the loop poll
	// re-processes the same seam row every cycle and floods the log with three
	// lines each cycle — "no 1m coverage" WARN + "excursion closed" INFO +
	// "adherence SKIPPED" INFO (row 572 logged 251..1167 times per boot). A seam
	// row is never a real trade; it is skipped silently here.
	if store.IsSeamSource(p.Source) || store.IsSeamSource(p.CloseReason) {
		return
	}
	if !at.dayPlanEnabled() || at.store == nil || market.FuturesBarsProvider == nil {
		return
	}
	if p.EntryPrice <= 0 || p.EntryTime <= 0 {
		return
	}
	exitMs := p.ExitTime
	if exitMs <= 0 {
		exitMs = now.UnixMilli()
	}
	bars := market.FuturesBarsProvider(at.futuresSymbol(), "1m", kernel.AISVPBarCount)
	// E4 (wave 1A, 2026-09-02) — the same path computation the excursion table
	// uses, so trader_positions.mae/mfe and trade_excursions cannot disagree.
	// It INCLUDES the bar containing the fill; ComputeExcursion dropped it
	// whenever a fill did not land exactly on a bar boundary.
	path := kernel.ComputePathExcursion(p.EntryPrice, p.Side, 0, 0, bars, p.EntryTime, exitMs, "1m")
	if !path.Computed {
		// No coverage. The columns stay NULL: an uncomputed excursion is not a
		// zero, and writing 0 here is what made 517 closed rows unreadable.
		// LOG-NOISE-2: the wording no longer claims mae/mfe were "left NULL" —
		// a row may already carry stored values; this window just has no 1m
		// coverage, so the stored values are KEPT, not re-computed.
		at.logWarnf("📐 excursion for %s pos=%d has no 1m coverage for this window — stored values kept / not computed", p.Symbol, p.ID)
	} else if err := at.store.Position().UpdateExcursion(p.ID, path.MAEPts, path.MFEPts); err != nil {
		at.logWarnf("📐 excursion update failed for %s: %v", p.Symbol, err)
		return
	}
	ex := kernel.Excursion{MAE: path.MAEPts, MFE: path.MFEPts}
	// E3 (wave 1A) — the excursion row's exit half. This funnel is reached by
	// EVERY exit path (AI close, NT8 OCO, EOD-flat, manual), which is why the
	// hook lives here and not in one of them.
	at.excursionOnClose(p)

	// P5.5 — ADHERENCE GRADE (A–F), separate from P&L.
	inKZ, inNoTrade := kernel.SessionWindowFacts(at.sessionRegistry(now), time.UnixMilli(p.EntryTime))
	trig, trigWhy := at.entryTriggerVerdict(p, bars) // R22 F8: "" = not required / not verifiable
	grade, _ := kernel.GradeAdherence(kernel.AdherenceInput{
		Trigger:    trig,
		Cited:      p.CitedScenarioID != "",
		Matched:    p.PlanMatched,
		OffPlan:    p.CitedScenarioID == "",
		InNoTrade:  inNoTrade,
		InKillzone: inKZ,
		Band:       p.PlanBand, // B3 (F6): forward-only — legacy rows carry ""
	})
	if err := at.store.Position().SetAdherence(p.ID, grade); err != nil {
		at.logWarnf("🎓 adherence grade update failed for %s: %v", p.Symbol, err)
		return
	}
	at.logInfof("📐🎓 %s close: MAE %.2f / MFE %.2f pts · adherence %s (%s) cited=%q matched=%v trigger=%s",
		p.Symbol, ex.MAE, ex.MFE, grade, kernel.AdherenceLabel(grade), p.CitedScenarioID, p.PlanMatched, orNA(trig))
	if trig == kernel.TriggerMissed {
		telemetry.IncGateBlock(at.id, "adherence_trigger_missed")
		at.logWarnf("📐🎓 %s pos=%d entered BEFORE its cited scenario's trigger (%s) — graded %s, not \"followed the plan\": %s", p.Symbol, p.ID, p.CitedScenarioID, grade, trigWhy)
	}

	// W6 — close+P&L alert (P1 informational: m420b/B2).
	at.emitAlert("P1", "close", fmt.Sprintf("close:%d", p.ID),
		fmt.Sprintf("Closed %s — P&L %.2f", p.Symbol, p.EffectivePnL()),
		fmt.Sprintf("adherence %s (%s)", grade, kernel.AdherenceLabel(grade)))

	// P5.6 — matched-random reaction verdict for the traded level type.
	at.recordMatchedRandomForClose(p, ex)

	// P0 pnl-record-integrity (2026-08-20) — the class-killer: every close is
	// verified recorded-vs-recomputed (stored prices × ROW qty × point value);
	// any delta > $0.50 WARNs to log_events + dashboard. Wrong PnL can never
	// again sit silent (the #526 −$1,458-on-a-−$69 trade class).
	if pv := market.FuturesPointValue(p.Symbol); pv > 0 && p.EntryPrice > 0 && p.ExitPrice > 0 {
		pts := p.ExitPrice - p.EntryPrice
		if p.Side == "SHORT" {
			pts = -pts
		}
		recomputed := pts * p.Quantity * pv
		if d := p.EffectivePnL() - recomputed; d > 0.5 || d < -0.5 {
			at.logWarnf("⚖️ pnl_integrity MISMATCH on close #%d: recorded %.2f vs recomputed %.2f (Δ %+.2f) — stored prices × row qty disagree with the recorded P&L; investigate the writer path.",
				p.ID, p.EffectivePnL(), recomputed, d)
			telemetry.IncGateBlock(at.id, "pnl_integrity_mismatch")
		}
	}

	// Phase 3.6 (final-bundle) — watcher scoring backfill: stamp this position's
	// watch assessments with the final outcome and, best-effort, the excursion
	// AFTER each read (1m bars may have rotated out of the cache — rows keep 0).
	outcome := "win"
	if p.EffectivePnL() < 0 {
		outcome = "loss"
	}
	_ = at.store.WatchAssessment().BackfillClose(p.ID, fmt.Sprintf("%s:%+.2f", outcome, p.EffectivePnL()))
	if rows, err := at.store.WatchAssessment().ByPosition(p.ID); err == nil && len(rows) > 0 && len(bars) > 0 {
		for _, row := range rows {
			if row.MFEAfterPts != 0 || row.MAEAfterPts != 0 {
				continue // idempotent
			}
			exAfter := kernel.ComputeExcursion(row.PriceAtRead, p.Side, bars, row.Timestamp, exitMs)
			_ = at.store.WatchAssessment().SetExcursionAfter(row.ID, exAfter.MFE, exAfter.MAE)
		}
	}
}

// maybeRecordClosedTradeAnalytics (W5) is the LOOP POLL that catches trades closed
// on the REAL exit paths (NT8 OCO SL/TP, EOD-flat, manual) — none of which run the
// AI decision cycle. It grades every ungraded close since the analytics epoch
// (set on first run so pre-existing history is ignored). Idempotent via the grade
// flag; gated on day_plan.
// Clock seam (class 60): the entry point owns the wall clock and does nothing
// else; the rule lives in the …At body so a test can state its own hour.
func (at *AutoTrader) maybeRecordClosedTradeAnalytics() {
	at.maybeRecordClosedTradeAnalyticsAt(time.Now())
}

func (at *AutoTrader) maybeRecordClosedTradeAnalyticsAt(now time.Time) {
	if !at.dayPlanEnabled() || at.store == nil {
		return
	}
	const key = "dayplan_analytics_since"
	sinceStr, _ := at.store.GetSystemConfig(key)
	if sinceStr == "" {
		// First run: stamp the epoch + skip all pre-existing closes (not day-plan trades).
		_ = at.store.SetSystemConfig(key, strconv.FormatInt(now.UnixMilli(), 10))
		return
	}
	sinceMs, err := strconv.ParseInt(sinceStr, 10, 64)
	if err != nil {
		return
	}
	rows, err := at.store.Position().GetUngradedClosedPositions(at.id, sinceMs, 20)
	if err != nil {
		return
	}
	for _, p := range rows {
		at.recordClosedTradeAnalyticsAt(now, p)
	}
}

// tickOnce runs one loop iteration: a grid cycle, or (for AI strategies) a
// decision cycle gated by bar-close cadence.
// tickOnce runs one cycle. It returns TRUE when the cycle took the closed-market
// path — the caller needs that to decide whether an "overrun" is a fault or the
// deliberate backoff (E5, owner ruling 2026-09-07).
func (at *AutoTrader) tickOnce(isGrid bool) (closedSkip bool) {
	if panicInTickOnce.Load() {
		panic("test-injected panic in tickOnce")
	}
	// E5: one flag, one lifetime. Cleared at entry and read at every exit, so a
	// cycle that returns early (grid, stale_dodge, cadence) can never inherit
	// the previous cycle's closed-market verdict.
	at.lastTickClosedSkip = false
	defer func() { closedSkip = at.lastTickClosedSkip }()
	if isGrid {
		if err := at.RunGridCycle(); err != nil {
			at.logErrorf("❌ Grid execution failed: %v", err)
		}
		return
	}
	// CLASS 32 (owner ruling 2026-08-31) — scheduled session reads are
	// WALL-CLOCK work, evaluated on EVERY tick BEFORE the data-gated skips.
	// The bar-close gate and the no-new-data dedup idle the whole tick for
	// minutes-to-hours whenever the tape is quiet (tonight the 16:00-17:00
	// CME halt froze the bars, and the 16:30 ASIA read sat behind
	// cycle_skip=no_new_data from 16:26 until the ~17:00:03 reopen tick —
	// 30 minutes late, no error, no alarm, no plan at the open). A
	// scheduled read must never inherit the market's calendar.
	at.evaluateWallClockWeeklyRead() // CLASS 36 — weekly first (Sunday: weekly lands → ASIA follows)
	at.evaluateWallClockSessionReads()
	// U2 (watcher-eyes hotfix): a post_exit kick is a PROMISED immediate rescan
	// — it bypasses the bar-close gate and the no-new-data dedup exactly once
	// (the dodge bypass rides skipDodgeOnce, set together in noteKick).
	bypassCadence := at.skipCadenceOnce
	at.skipCadenceOnce = false
	active := at.barCloseCadenceActive()
	// P10 (owner ruling 2026-08-19): the bar-close gate is a MODE now, not a
	// hard gate. mode=bar_close keeps the legacy behavior byte-identical (E14);
	// mode=interval (default) runs a full cycle every tick on the latest bar
	// state — forming bar included — subject only to the no-new-data dedup.
	if !bypassCadence && active && at.cadenceMode() == CadenceBarClose {
		latest, have := at.latestClosedPrimaryBarMs()
		run, newLast := barCloseGate(true, at.lastBarCloseMs, latest, have)
		at.lastBarCloseMs = newLast
		if !run {
			return // bar-close mode: no new primary-TF bar closed → idle this tick
		}
	}
	if !bypassCadence && active && at.cadenceMode() == CadenceInterval && at.skipNoNewData(traderNow()) {
		return
	}
	// Discard-burn 2.1 — DODGE: starting a cycle just before the decision-TF's
	// close is a near-guaranteed supersession discard (the AI call spans the
	// close). Defer the start to close+1s instead of burning the call. A cycle
	// kicked BY the dodge runs immediately (skipDodgeOnce) so it can never
	// re-defer at the next boundary. Futures-only (crypto never discards).
	if at.skipDodgeOnce {
		at.skipDodgeOnce = false
	} else if at.exchange == "ninjatrader" && staleDodgeEnabled() {
		if deferMs, dodge := at.staleDodgeCheck(time.Now()); dodge {
			if at.scheduleKick(time.Duration(deferMs)*time.Millisecond, "stale_dodge") {
				at.logInfof("⏳ stale_dodge deferred_ms=%d — cycle start within avg_call×%.1f of the %s close; deferring to close+1s (avg_call=%dms over last %d)",
					deferMs, staleDodgeSafetyFactor, at.primaryTimeframe(), at.avgAICallMs(), at.aiCallN)
				return
			}
		}
	}
	if err := at.runCycle(); err != nil {
		at.logErrorf("❌ Execution failed: %v", err)
	}
	return
}

// eodSessionFlatAt is the in-session EOD-flat rule, ONE definition for the
// flatten (enforceEODFlatAt) and the entry refusal (forceFlatWindowAt): the
// active session's end − eod_flat_offset_min, pulled IN by a half-day early
// close. P4 (ledger-close 2026-08-19): the flat resolves against
// early_close_CT − eod_flat_offset (the dispatch 4.4 contract) — with the
// default offset 0 this is byte-identical to the original effectiveEODFlatCT
// pull-in. ok=false on malformed registry times (never invent a flatten).
func (at *AutoTrader) eodSessionFlatAt(reg kernel.SessionRegistry, sess *kernel.SessionDef, now time.Time) (hhmm string, past, ok bool) {
	offset := at.config.StrategyConfig.DayPlan.EODFlatOffsetFor(sess.Name)
	flatMin, hhmm, okC := sessionCutoffCT(sess, offset)
	if !okC {
		return "", false, false
	}
	// m471 L1-1: a half-day flat is never AT the early close — the market halts
	// that minute. It lands at least earlyCloseFlatMarginMin before it, whatever
	// the (default 0) eod_flat_offset_min says.
	hdOffset := offset
	if hdOffset < earlyCloseFlatMarginMin {
		hdOffset = earlyCloseFlatMarginMin
	}
	if adj, adjHHMM, okH := halfDayCutoffMin(reg, kernel.CMETradingDateKey(now), hdOffset); okH && halfDayPullsIn(sess, adj, flatMin) {
		flatMin, hhmm = adj, adjHHMM
	}
	return hhmm, pastSessionCutoff(now, sess, flatMin), true
}

// earlyCloseFlatMarginMin is how long before a shortened day's stated close
// (kernel/session_calendar.json: the day after Thanksgiving, Christmas Eve ...)
// the Day-Plan / mentor book is flat (m471 L1-1). The same safety rail pep has
// carried since its own early-close defect (pepEarlyCloseMarginMin), one number
// for both: CME halts AT the close minute (CMEClosedReason), and a flat sent
// then rests into a closed market until the post-holiday reopen.
const earlyCloseFlatMarginMin = pepEarlyCloseMarginMin

// mentorEarlyCloseLeadMin is the mentor's last-entry lead into a shortened
// day's early close — the same 15 minutes its ordinary cutoff (15:45) keeps
// before the 16:00 halt. It must exceed earlyCloseFlatMarginMin, so mentor
// entries stop BEFORE the flat (pinned by a test).
const mentorEarlyCloseLeadMin = 15

// earlyCloseOfTradingDay returns the shortened close of now's trading date as
// minutes since CT midnight, with its "HH:MM" form — only while now is ON that
// date before the 17:00 reopen (the evening belongs to the next trading date).
// ok=false on an ordinary day.
func earlyCloseOfTradingDay(now time.Time) (closeMin int, hhmm string, ok bool) {
	key := kernel.CMETradingDateKey(now)
	if now.In(kernel.CTLocation()).Format("2006-01-02") != key {
		return 0, "", false // 17:00+ — tomorrow's trading date, not today's close
	}
	early, okE := kernel.SessionEarlyCloseCTForKey(key)
	if !okE {
		return 0, "", false
	}
	m, okM := hhmmToMin(early)
	if !okM {
		return 0, "", false // garbage never invents a cutoff
	}
	return m, early, true
}

// earlyCloseFlatAll (integ P3-4) reports whether the early-close flat covers
// EVERY trader type (default) or, with EARLY_CLOSE_FLAT_ALL=off (also "0",
// "false", "no"), only Day-Plan and mentor traders as before 2026-11-29.
func earlyCloseFlatAll() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("EARLY_CLOSE_FLAT_ALL"))) {
	case "off", "0", "false", "no":
		return false
	}
	return true
}

// earlyCloseEntryBlockedAt (final review P2-1, 2026-11-29) is the ENTRY half of
// the every-trader early-close flat (integ P3-4): from mentorEarlyCloseLeadMin
// minutes before a shortened day's close through the close, no NEW entry on the
// decision and agent paths. Without it a plain AI trader — which has no Day Plan
// last-entry and no mentor cutoff — was flattened at close − 5m and could open
// again on the next decision, into the halt (12:00 holidays) or across Good
// Friday 2026's 08:15 halt into a three-day weekend. The lead is the mentor's
// (15m), which exceeds the flat margin, so nothing opens only to be flattened.
// Exits never cross the admission chain; an ordinary day has no early close, so
// it is inert there; EARLY_CLOSE_FLAT_ALL=off makes it inert everywhere (the
// pre-2026-11-29 behaviour).
func earlyCloseEntryBlockedAt(now time.Time) (string, bool) {
	if !earlyCloseFlatAll() {
		return "", false
	}
	closeMin, early, ok := earlyCloseOfTradingDay(now)
	if !ok {
		return "", false
	}
	cut := closeMin - mentorEarlyCloseLeadMin
	if ctMinutesNow(now) < cut {
		return "", false
	}
	return fmt.Sprintf("past %02d:%02d CT (shortened day: CME early close %s CT, entries stop %dm before) — no new entries until the next reopen; exits continue",
		cut/60, cut%60, early, mentorEarlyCloseLeadMin), true
}

// earlyCloseFlatDue reports whether now is at/after a shortened day's flat
// (early close − earlyCloseFlatMarginMin) on that same trading date. The flat
// "HH:MM" is returned for the log.
func earlyCloseFlatDue(now time.Time) (flatHHMM string, due bool) {
	closeMin, _, ok := earlyCloseOfTradingDay(now)
	if !ok {
		return "", false
	}
	f := closeMin - earlyCloseFlatMarginMin
	return fmt.Sprintf("%02d:%02d", f/60, f%60), ctMinutesNow(now) >= f
}

// forceFlatWindowAt (W1b E13) — the two FORCE-FLAT windows as an entry
// REFUSAL, on every path and every trigger. runCycle enforces them only as
// CANCELS (enforceT1ForceFlatAt, enforceEODFlatAt), and a cancel covers only
// what exists when the scan runs: a scan that cancelled nothing went on to
// author and place, and the live-bar event pass — which never calls either
// enforce — re-armed within a second what the scan had just emptied.
//
//   - the T1 force-flat LEAD: t1ForceFlatDue's [W.Start − t1ForceFlatLead,
//     W.End]. Inside the blackout itself the no-trade band refuses first, so
//     this is what closes [W.Start − 2m, W.Start). The lead is
//     session-INDEPENDENT and is evaluated BEFORE the active-session check
//     (m308): it refuses between sessions and while the session is off, where
//     the mentor waives the band.
//   - the in-session EOD flat (eodSessionFlatAt), which is earlier than the
//     last-entry cutoff only when a session's eod_flat_offset_min exceeds its
//     last_entry_offset_min (nothing validates that pair). It requires an
//     active session — between sessions there is no in-session flat to be past.
//
// Preconditions: Day Plan on. Calendar windows come from currentT1Windows
// (which, since m308, reads even with no active session — the strategy's
// t1_currencies alone scopes the blackout), whose static fallback keeps this
// fail-closed when the slice is missing — or, when the caller has just read
// them for the session gate at the same now, from t1 (nil = not read; read
// here).
func (at *AutoTrader) forceFlatWindowAt(now time.Time, t1 *[]kernel.CTWindow) (string, bool) {
	if !at.dayPlanEnabled() {
		return "", false
	}
	var windows []kernel.CTWindow
	if t1 != nil {
		windows = *t1
	} else {
		windows = at.currentT1Windows(now)
	}
	// m308 — the T1 force-flat LEAD is session-INDEPENDENT (it is just the
	// T-2m window before the blackout): evaluate it BEFORE the active-session
	// check so it refuses between sessions / while the session is off, where
	// the mentor waives the band.
	if label := t1ForceFlatDue(ctMinutesNow(now), windows, t1ForceFlatLead); label != "" {
		return fmt.Sprintf("📰 T1 force-flat window: %s (entries refused from T-%dm before the blackout — the window positions are flattened in)", label, t1ForceFlatLead), true
	}
	reg := at.sessionRegistry(now)
	sess, ok := reg.ActiveSession(now)
	if !ok {
		return "", false
	}
	if hhmm, past, okC := at.eodSessionFlatAt(reg, sess, now); okC && past {
		return fmt.Sprintf("🕒 EOD flat: past the %s flat %s CT — entries refused after the flat, not only at last-entry", sess.Name, hhmm), true
	}
	return "", false
}
