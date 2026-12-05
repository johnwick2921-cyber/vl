package updaterworker

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"vl/internal/nt8watchlog"
	"vl/internal/updaterjob"
	"vl/internal/updaterwire"
	"vl/logger"
)

// ── NT8 AUTO-START (fix/nt8-autostart-1205, owner order 2026-12-05) ─────────
//
// "why it has to keep nt8 on". Two incidents:
//
//   - 2026-11-25: a PC restart; NinjaTrader was not reopened and the bot was
//     blind for days.
//   - 2026-12-05 13:18:20 CT (Update v2026.11.30.1, job 6461660a): NT8 crashed
//     right after the updater restarted it (a bars request during connect,
//     fixed in AddOn 2026-12-05-a); boot_verify then waited 10 min for an ack
//     no closed NinjaTrader could send, rolled back, and the rollback's NT8
//     re-restart never started NinjaTrader (its stop failed on a closed NT8 and
//     the failure was swallowed — see stepRollback) → recovery_needed "NinjaTrader
//     did not come back after the rollback".
//
// Three pieces, all here, all in the WORKER (the process that already holds the
// Windows interop — winSeam / isRunning / startAndVerifyNT8 — knows whether an
// Update holds NT8, and runs while the bot is down or being swapped; the bot has
// no Windows interop and is the thing being restarted during an Update):
//
//  1. ackWaitNT8 — while an Update step waits for an AddOn ack (addon_reconnect,
//     boot_verify, the rollback's reconnect) and NinjaTrader is NOT running, start
//     it ONCE and keep waiting (the wait is extended by nt8ReconnectWait).
//  2. the watchdog — NT8 not running + the CME calendar says open or opening within
//     30 min → start it (≤ once per 10 min, ≤ 6 tries per hour, then stop and P0
//     "NT8 could not be started"); NT8 running but its data connection not
//     Connected for 10 min → P0 "NT8 is open but not logged in/connected". Never
//     during an Update (a running job, or any hold on disk — except the one
//     recovery_needed case below, whose old AddOn is already restored). Never
//     stops or kills NinjaTrader. NT8_AUTOSTART=off disables every auto-start.
//  3. auto-recovery — a job that ended recovery_needed with rollbackAddonDown
//     clears itself once the AddOn acks the OLD build again: the same proof
//     verifyRollbackAddon waited for, read later.
//
// Owner pushes go through internal/nt8watchlog (a ledger the bot pushes from).

// nt8AutostartEnv is the owner switch. Default ON; "off" (or 0/false/no) disables
// every automatic NinjaTrader start (the Update's own restart step is unchanged).
const nt8AutostartEnv = "NT8_AUTOSTART"

// nt8AutostartFromEnv reads the switch NOW.
func nt8AutostartFromEnv() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(nt8AutostartEnv))) {
	case "off", "0", "false", "no":
		return false
	}
	return true
}

// nt8AutostartEnabled is the switch read (a test seam over nt8AutostartFromEnv).
var nt8AutostartEnabled = nt8AutostartFromEnv

const (
	// ackWaitProbeEvery bounds the tasklist probes inside an ack wait.
	ackWaitProbeEvery = 30 * time.Second
	// wdTick is the watchdog's cadence.
	wdTick = time.Minute
	// wdMinGap / wdMaxPerHour are the start rate limits.
	wdMinGap     = 10 * time.Minute
	wdMaxPerHour = 6
	// wdMarketLead: start when the market is open OR opens within this.
	wdMarketLead = 30 * time.Minute
	// wdNotConnectedAfter: NT8 running but not connected this long → alert.
	wdNotConnectedAfter = 10 * time.Minute
)

// ctClock renders a time as HH:MM CT for owner text.
func ctClock(t time.Time) string { return t.In(logger.CTLocation()).Format("15:04") + " CT" }

// pushNT8Event appends one owner-push event to the ledger the bot reads. It never
// fails the caller: a failed append is logged (the receipt/log stay the record).
func (w *Worker) pushNT8Event(kind, id, text string) {
	e := nt8watchlog.Event{ID: id, Kind: kind, At: w.host.Now(), Text: text}
	if err := nt8watchlog.Append(nt8watchlog.Path(w.dataDir()), e); err != nil {
		w.logf("updater: nt8 event %s could not be recorded for the owner push: %v (text: %s)", kind, err, text)
		return
	}
	w.logf("updater: owner push queued (%s): %s", kind, text)
}

// nt8AutomationArmed: the automatic NinjaTrader starts run only in a worker that
// `vl-updater serve` built (cfg.NT8Watchdog) or one whose Windows seam a test has
// bound to a fake (runWin) — a worker built any other way (a unit test with the
// production seam) can never reach the real NinjaTrader through this file.
func (w *Worker) nt8AutomationArmed() bool { return w.cfg.NT8Watchdog || w.runWin != nil }

// ── 1. the Update step's one-time start while waiting for an ack ────────────

// ackWaitNT8 is one ack wait's NT8 guard. check() is called on every re-read
// that did not find the ack; it probes at most every ackWaitProbeEvery and
// starts NinjaTrader at most once per wait.
type ackWaitNT8 struct {
	w         *Worker
	jobID     string
	step      string
	ev        map[string]string
	started   bool
	lastProbe time.Time
}

func (w *Worker) newAckWait(jobID, step string, ev map[string]string) *ackWaitNT8 {
	return &ackWaitNT8{w: w, jobID: jobID, step: step, ev: ev}
}

// check returns true when it has just started NinjaTrader (the caller extends
// its deadline and keeps waiting). A probe error never starts anything.
func (a *ackWaitNT8) check(ctx context.Context) bool {
	if a == nil || a.started {
		return false
	}
	if !a.w.nt8AutomationArmed() {
		return false
	}
	if !nt8AutostartEnabled() {
		a.ev["nt8_autostart"] = "off (" + nt8AutostartEnv + "=off)"
		return false
	}
	now := a.w.host.Now()
	if !a.lastProbe.IsZero() && now.Sub(a.lastProbe) < ackWaitProbeEvery {
		return false
	}
	a.lastProbe = now
	r := newNT8Restart(a.w.winSeam(), addonExe(), a.w.host.Sleep)
	running, err := r.isRunning(ctx)
	if err != nil {
		a.ev["nt8_autostart_probe_error"] = clipText(err.Error())
		return false
	}
	if running {
		return false
	}
	a.started = true
	a.w.logf("updater: job %s: %s: NinjaTrader is NOT running while waiting for the AddOn ack — starting it (once) and waiting on", a.jobID, a.step)
	sev := map[string]string{}
	serr := a.w.startAndVerifyNT8(ctx, r, sev)
	for k, v := range sev {
		a.ev["nt8_autostart_"+k] = v
	}
	if serr != nil {
		a.ev["nt8_autostart"] = "start failed at " + ctClock(now) + ": " + clipText(serr.Error())
		a.w.logf("updater: job %s: %s: the NinjaTrader start failed: %v — still waiting for the ack", a.jobID, a.step, serr)
		return false
	}
	a.ev["nt8_autostart"] = "started at " + ctClock(now)
	a.w.pushNT8Event(nt8watchlog.KindStarted, "job-"+a.jobID+"-"+a.step,
		"🔁 vl — NT8 was closed during the Update ("+a.step+") — started it again at "+ctClock(now)+". The Update keeps waiting for the AddOn.")
	return true
}

// ── 2. the watchdog ─────────────────────────────────────────────────────────

// wdIn is one watchdog decision's inputs (all READ this tick).
type wdIn struct {
	Now          time.Time
	Enabled      bool
	JobActive    string // the worker's running job id ("" = none)
	HoldBlocks   string // "" = no hold blocks a start; else why
	Running      bool
	ProbeErr     error
	MarketKnown  bool // a calendar is wired
	MarketWindow bool // open, or opens within wdMarketLead
}

// wdState is the watchdog's memory (in-process: a worker restart forgets it).
type wdState struct {
	attempts []time.Time // start attempts, pruned to the last hour
	gaveUp   bool        // 6 tries in an hour failed; quiet until NT8 is seen running
	// not-connected episode
	notConnSince   time.Time
	notConnAlerted bool
	// last logged skip reason (log on change)
	lastWhy string
	// where the market window came from this tick (logged with a start)
	calSource string
}

type wdAction int

const (
	wdNone wdAction = iota
	wdStart
	wdGiveUp
)

// decideNT8Watchdog is the PURE rule. It mutates st only for the attempt window
// and the give-up latch; the caller records an attempt when it starts.
func decideNT8Watchdog(in wdIn, st *wdState) (wdAction, string) {
	// prune the hour window
	kept := st.attempts[:0]
	for _, t := range st.attempts {
		if in.Now.Sub(t) < time.Hour {
			kept = append(kept, t)
		}
	}
	st.attempts = kept
	switch {
	case !in.Enabled:
		return wdNone, nt8AutostartEnv + "=off"
	case in.JobActive != "":
		return wdNone, "an Update job (" + in.JobActive + ") owns NinjaTrader"
	case in.HoldBlocks != "":
		return wdNone, in.HoldBlocks
	case in.ProbeErr != nil:
		return wdNone, "the NinjaTrader probe failed: " + clipText(in.ProbeErr.Error())
	case in.Running:
		st.gaveUp = false
		return wdNone, "NinjaTrader is running"
	case !in.MarketKnown:
		return wdNone, "no market calendar is wired — never starting NinjaTrader on an unread schedule"
	case !in.MarketWindow:
		return wdNone, "the market is closed and does not open within 30 min"
	case st.gaveUp:
		return wdNone, fmt.Sprintf("gave up after %d tries in an hour", wdMaxPerHour)
	case len(st.attempts) >= wdMaxPerHour:
		st.gaveUp = true
		return wdGiveUp, fmt.Sprintf("%d start tries in the last hour did not keep NinjaTrader running", len(st.attempts))
	case len(st.attempts) > 0 && in.Now.Sub(st.attempts[len(st.attempts)-1]) < wdMinGap:
		return wdNone, "the last start try was less than 10 min ago"
	}
	return wdStart, "NinjaTrader is not running and the market is open or opens within 30 min"
}

// botHealthReader is the OPTIONAL read of the bot's /api/health facts the
// watchdog uses: the "nt8" map (link + feed_status per running trader) and the
// bot's CME calendar (cme_open, cme_reopens_at). HTTPApp implements it; a
// reader that does not is "unknown" (no not-connected alert is raised on it, and
// the market window falls back to the weekly schedule).
type botHealthReader interface {
	BotHealth(ctx context.Context) (BotHealthView, error)
}

// BotHealthView mirrors the /api/health fields read here.
type BotHealthView struct {
	NT8          map[string]NT8LinkView `json:"nt8"`
	CMEOpen      *bool                  `json:"cme_open"`
	CMEReopensAt string                 `json:"cme_reopens_at"`
}

// NT8LinkView mirrors one /api/health nt8 entry (the two fields read here).
type NT8LinkView struct {
	Link       string `json:"link"`
	FeedStatus string `json:"feed_status"`
}

// BotHealth is GET /api/health (no token: health is public).
func (a *HTTPApp) BotHealth(ctx context.Context) (BotHealthView, error) {
	b, err := a.get(ctx, "/api/health", false)
	if err != nil {
		return BotHealthView{}, err
	}
	var v BotHealthView
	if err := json.Unmarshal(b, &v); err != nil {
		return BotHealthView{}, fmt.Errorf("health: %w", err)
	}
	return v, nil
}

// weeklyGlobexOpen is the plain CME Globex weekly schedule in Chicago time:
// Sunday 17:00 → Friday 16:00, with the 16:00–17:00 daily break. It knows no
// holiday — it is only the fallback while the bot (and its calendar) is down.
func weeklyGlobexOpen(t time.Time) bool {
	ct := t.In(logger.CTLocation())
	h := ct.Hour()
	switch ct.Weekday() {
	case time.Saturday:
		return false
	case time.Sunday:
		return h >= 17
	case time.Friday:
		return h < 16
	}
	return h != 16
}

// marketWindow: open now, or opening within wdMarketLead. The bot's own
// calendar answers first; the weekly schedule when the bot cannot.
func (w *Worker) marketWindow(ctx context.Context, now time.Time) (window, known bool, source string) {
	if w.cfg.MarketOpenWithin != nil {
		return w.cfg.MarketOpenWithin(now, wdMarketLead), true, "override"
	}
	if hr, ok := w.app.(botHealthReader); ok {
		if h, err := hr.BotHealth(ctx); err == nil && h.CMEOpen != nil {
			if *h.CMEOpen {
				return true, true, "bot calendar: open"
			}
			if at, perr := time.Parse(time.RFC3339, h.CMEReopensAt); perr == nil {
				return !at.After(now.Add(wdMarketLead)), true, "bot calendar: reopens " + ctClock(at)
			}
		}
	}
	return weeklyGlobexOpen(now) || weeklyGlobexOpen(now.Add(wdMarketLead)), true, "weekly Globex schedule (bot calendar unread)"
}

// connectedNow reads whether any running trader sees NT8 linked with its price
// feed Connected. known=false when nothing could be read (no trader, no reader).
func (w *Worker) connectedNow(ctx context.Context) (connected, known bool, detail string) {
	hr, ok := w.app.(botHealthReader)
	if !ok {
		return false, false, "no health reader"
	}
	h, err := hr.BotHealth(ctx)
	if err != nil {
		return false, false, "health: " + clipText(err.Error())
	}
	links := h.NT8
	if len(links) == 0 {
		return false, false, "no running trader reports NT8"
	}
	var parts []string
	allDown := true
	for id, l := range links {
		if l.Link == "up" && l.FeedStatus == "Connected" {
			return true, true, ""
		}
		// DOWN is a value READ as down: the link down, or a price status that is
		// not Connected. "UNKNOWN (no feed_status received)" (an AddOn that has not
		// reported yet) is unknown, never down.
		switch {
		case l.Link == "down":
		case l.Link == "up" && (l.FeedStatus == "Disconnected" || l.FeedStatus == "ConnectionLost" || l.FeedStatus == "Connecting" || l.FeedStatus == "Disconnecting"):
		default:
			allDown = false
		}
		short := id
		if len(short) > 12 {
			short = short[len(short)-12:]
		}
		parts = append(parts, fmt.Sprintf("…%s link=%s feed=%s", short, orNA(l.Link), orNA(l.FeedStatus)))
	}
	if !allDown {
		return false, false, strings.Join(parts, "; ")
	}
	return false, true, strings.Join(parts, "; ")
}

// watchdogHold says whether a hold on disk blocks a watchdog start. A hold
// means an Update (or the operator) owns NinjaTrader — EXCEPT a hold kept by a
// recovery_needed job whose reason is rollbackAddonDown: its rollback is proven
// and the OLD AddOn is already restored on disk, so opening NinjaTrader is
// exactly the step its recovery asks for.
func (w *Worker) watchdogHold() string {
	s, st := ReadHoldFor(w.dataDir(), "")
	switch s {
	case HoldAbsent:
		return ""
	case HoldCorrupt:
		return "the hold file is unreadable (it holds)"
	}
	if st.Hold.Owner == HoldOwner && updaterwire.ValidJobID(st.Hold.JobID) {
		if j, err := updaterjob.Read(w.dataDir(), st.Hold.JobID); err == nil && autoRecoverable(j) {
			return ""
		}
	}
	return "a maintenance hold is on disk (" + holdSummary(s, st) + ")"
}

// watchdogTick runs one watchdog pass.
func (w *Worker) watchdogTick(ctx context.Context, st *wdState) {
	if !w.nt8AutomationArmed() {
		return
	}
	w.mu.Lock()
	active := w.active
	w.mu.Unlock()
	now := w.host.Now()
	in := wdIn{Now: now, Enabled: nt8AutostartEnabled(), JobActive: active}
	if in.Enabled && in.JobActive == "" {
		in.HoldBlocks = w.watchdogHold()
	}
	r := newNT8Restart(w.winSeam(), addonExe(), w.host.Sleep)
	if in.Enabled && in.JobActive == "" && in.HoldBlocks == "" {
		in.Running, in.ProbeErr = r.isRunning(ctx)
		in.MarketWindow, in.MarketKnown, st.calSource = w.marketWindow(ctx, now)
	}
	act, why := decideNT8Watchdog(in, st)
	switch act {
	case wdStart:
		st.attempts = append(st.attempts, now)
		w.logf("updater: nt8 watchdog: %s (calendar: %s) — starting NinjaTrader (try %d of at most %d per hour)", why, st.calSource, len(st.attempts), wdMaxPerHour)
		ev := map[string]string{}
		if err := w.startAndVerifyNT8(ctx, r, ev); err != nil {
			w.logf("updater: nt8 watchdog: the start failed: %v (next try no sooner than %s)", err, wdMinGap)
		} else {
			w.pushNT8Event(nt8watchlog.KindStarted, "wd-"+strconv.FormatInt(now.Unix(), 10),
				"🔁 vl — NT8 was closed — started it again at "+ctClock(now)+". If NinjaTrader asks for a login, log in so the bot gets bars.")
		}
		st.lastWhy = ""
		return
	case wdGiveUp:
		w.logf("updater: nt8 watchdog: %s — giving up until NinjaTrader is seen running", why)
		w.pushNT8Event(nt8watchlog.KindStartFailed, "wd-"+strconv.FormatInt(now.Unix(), 10),
			"🚨 vl — NT8 could not be started: "+why+" (last try "+ctClock(st.attempts[len(st.attempts)-1])+"). The bot is blind and cannot trade — open NinjaTrader on the Windows PC by hand.")
		st.lastWhy = ""
		return
	}
	if why != st.lastWhy {
		st.lastWhy = why
		w.logf("updater: nt8 watchdog: no start — %s", why)
	}
	// NT8 running: is it connected? (only inside the market window; only when read)
	if in.Running && in.ProbeErr == nil && in.MarketKnown && in.MarketWindow {
		connected, known, detail := w.connectedNow(ctx)
		switch {
		case !known:
			// unknown is not "down": no episode starts or ends on it
		case connected:
			st.notConnSince, st.notConnAlerted = time.Time{}, false
		default:
			if st.notConnSince.IsZero() {
				st.notConnSince = now
			}
			if !st.notConnAlerted && now.Sub(st.notConnSince) >= wdNotConnectedAfter {
				st.notConnAlerted = true
				w.pushNT8Event(nt8watchlog.KindNotConnected, "wd-"+strconv.FormatInt(st.notConnSince.Unix(), 10),
					"🚨 vl — NT8 is open but not logged in/connected since "+ctClock(st.notConnSince)+" ("+detail+"). Starting NinjaTrader cannot log in for you: in NinjaTrader connect the Tradovate data connection.")
			}
		}
		return
	}
	if !in.Running || in.ProbeErr != nil {
		st.notConnSince, st.notConnAlerted = time.Time{}, false
	}
}

// ── 3. auto-recovery of rollbackAddonDown ───────────────────────────────────

// autoRecoverable: a recovery_needed job whose ONLY unproven part is the AddOn's
// return on the old build after a proven rollback.
func autoRecoverable(j updaterjob.Job) bool {
	return j.State == updaterjob.StateRecoveryNeeded && j.RecoveryReason == rollbackAddonDown
}

// recoveredEventID is the ledger id of a job's self-clear (nt8watchlog
// KindRecovered): the bot's job view reads it (api handleUpdatesJob), because a
// finished job file is IMMUTABLE (updaterjob.Write refuses to extend it) and
// Release 1 must read every file — so the record lives beside it, not in it.
func recoveredEventID(jobID string) string { return "job-" + jobID }

// tryAutoRecover clears every auto-recoverable job whose proof now holds. The job
// file stays recovery_needed (finished files are immutable; the state table has
// no edge out of it; Release 1 must read it); what its recovery steps asked a
// human to do LAST — prove the AddOn is back on the previous build, clear this
// job's hold, release its lock — is done here, and recorded in the nt8watchlog
// ledger (the owner push + the job view's recovery_reason) and the worker log.
func (w *Worker) tryAutoRecover(ctx context.Context) {
	w.mu.Lock()
	busy := w.active != ""
	w.mu.Unlock()
	if busy {
		return
	}
	jobs, _, err := updaterjob.ListTolerant(w.dataDir())
	if err != nil {
		return
	}
	for _, j := range jobs {
		if !autoRecoverable(j) {
			continue
		}
		if _, done := nt8watchlog.Find(nt8watchlog.Path(w.dataDir()), nt8watchlog.KindRecovered, recoveredEventID(j.JobID)); done {
			continue
		}
		if s, _ := ReadHoldFor(w.dataDir(), j.JobID); s != HoldOurs {
			continue // a human already acted (or another hold is there): never touch it
		}
		why := w.autoRecoverProof(ctx, j)
		if why != "" {
			continue
		}
		w.autoRecover(j)
	}
}

// autoRecoverProof is "" when the AddOn now acks THIS job's hold on the OLD
// build over a NEW connection and the bot serves the pre-update build.
func (w *Worker) autoRecoverProof(ctx context.Context, j updaterjob.Job) string {
	m, err := w.app.Maintenance(ctx)
	if err != nil {
		return "maintenance: " + err.Error()
	}
	a := m.AddonAck
	if b := ackFor(a, j.JobID); b != "" {
		return b
	}
	oldSeq := uint64(0)
	if j.Addon != nil {
		oldSeq = j.Addon.OldAcceptSeq
	}
	oldBuild := ""
	if j.NT8 != nil {
		oldBuild = j.NT8.AckedBuildID
		if oldBuild == "" {
			oldBuild = j.NT8.OldInstallBuildID
		}
	}
	if !validBuildID(oldBuild) || a.BuildID != oldBuild || a.AcceptSeq <= oldSeq {
		return fmt.Sprintf("addon_ack: build %q seq %d, want the old build %q over a seq > %d", a.BuildID, a.AcceptSeq, oldBuild, oldSeq)
	}
	if j.Install == nil {
		return "the job names no pre-update build"
	}
	h, err := w.app.Health(ctx)
	if err != nil || !revisionsAgree(h, j.Install.SHA) {
		return fmt.Sprintf("health serves %q, not the pre-update %s", h, j.Install.SHA)
	}
	return ""
}

func (w *Worker) autoRecover(j updaterjob.Job) {
	start := w.host.Now()
	err := w.autoRecoveryReleaseHold(j.JobID)
	hold := "released"
	if err != nil {
		hold = "release failed: " + clipText(err.Error())
	}
	lrec := w.lockReleaseReceipt(lockSessionFor(j.JobID), w.host.Now())
	lock := lrec.Evidence["outcome"]
	if err == nil && !lrec.OK {
		err = fmt.Errorf("the main-tree lock: %s", lrec.Err)
	}
	if err != nil {
		w.logf("updater: job %s: auto-recovery failed (hold %s, lock %s): %v — recovery_needed stays, the steps in `vl-updater recovery` apply", j.JobID, hold, orNA(lock), err)
		return
	}
	w.mu.Lock()
	if w.stopped == "recovery_needed: "+j.JobID {
		w.stopped = ""
	}
	w.mu.Unlock()
	old := ""
	if j.NT8 != nil {
		old = j.NT8.AckedBuildID
	}
	w.logf("updater: job %s: RECOVERED automatically at %s — the AddOn acks this job's hold on the previous build %s over a new connection and health serves %s; hold %s, lock %s",
		j.JobID, ctClock(start), orNA(old), j.Install.SHA, hold, orNA(lock))
	w.pushNT8Event(nt8watchlog.KindRecovered, recoveredEventID(j.JobID),
		"✅ vl — the Update "+j.ReleaseID+" finished its rollback at "+ctClock(start)+": NinjaTrader is back on the previous AddOn, the maintenance hold is released and trading resumed on the previous build.")
}

// ── the loop ────────────────────────────────────────────────────────────────

// runNT8Watchdog ticks until ctx ends. Started by Start (production) — tests
// drive watchdogTick / tryAutoRecover directly.
func (w *Worker) runNT8Watchdog(ctx context.Context) {
	st := &wdState{}
	for {
		if err := w.host.Sleep(ctx, wdTick); err != nil {
			return
		}
		w.wdMu.Lock()
		w.tryAutoRecover(ctx)
		w.watchdogTick(ctx, st)
		w.wdMu.Unlock()
	}
}

func onOff(b bool) string {
	if b {
		return "on"
	}
	return "off"
}

// rollbackRestartNT8 (fix/nt8-autostart-1205) restarts NinjaTrader after the
// rollback so the OLD AddOn loads: a running NinjaTrader is closed (graceful,
// then forced) and proven fully exited; a closed one (it crashed) is not stopped
// at all. Then it is started and proven running. Every error is RETURNED — the
// old code's shadowed error made a failed stop read "restarted".
func (w *Worker) rollbackRestartNT8(ctx context.Context, ev map[string]string) error {
	r := newNT8Restart(w.winSeam(), addonExe(), w.host.Sleep)
	running, err := r.isRunning(ctx)
	if err != nil {
		// one retry: never Start-Process over a NinjaTrader that may be up
		if serr := w.host.Sleep(ctx, nt8RestartPoll); serr != nil {
			return serr
		}
		if running, err = r.isRunning(ctx); err != nil {
			return fmt.Errorf("could not tell whether NinjaTrader is running: %w", err)
		}
	}
	if running {
		ev["was_running"] = "true"
		if err := r.stop(ctx); err != nil {
			return err
		}
		exited, lastErr := w.nt8PollRunning(ctx, r, false, w.host.Now().Add(nt8ExitWait))
		if !exited {
			if lastErr != nil {
				return fmt.Errorf("NinjaTrader did not confirm a full exit within %s of the stop: %w", nt8ExitWait, lastErr)
			}
			return fmt.Errorf("NinjaTrader did not fully exit within %s of the stop — not starting a second instance", nt8ExitWait)
		}
	} else {
		ev["was_running"] = "false (already closed — nothing to stop)"
	}
	return w.startAndVerifyNT8(ctx, r, ev)
}
