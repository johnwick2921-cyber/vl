package updaterworker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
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
//     during an Update (a running job, or any hold on disk — except the
//     recovery_needed cases below, whose old AddOn is already restored). Never
//     stops or kills NinjaTrader. NT8_AUTOSTART=off (or the off-switch file)
//     disables every auto-start.
//  3. auto-recovery — a job that ended recovery_needed with rollbackAddonDown
//     clears itself once the AddOn acks the OLD build again: the same proof
//     verifyRollbackAddon waited for, read later.
//
// REVIEW ROUND 2 (independent review, 2026-12-05):
//   - P1-1: the rollback / self-clear proof never compares accept_seq numbers
//     (per bot process; the rollback restarts the bot — the old AddOn came back
//     as seq 1 of the relaunched bot, the pre-update connection had been 1).
//     It is rollbackAckProof: this job's held ack, the previous build, received
//     after the rollback's NinjaTrader restart began, health on the pre-update
//     build.
//   - P2-1: a start needs "not running" on two reads ≥ wdConfirm apart (the ack
//     waits: ≥ ackWaitProbeEvery), never while NinjaTrader's own updater
//     (ntau.exe) or its MSI (msiexec.exe) runs; the off switch is also a FILE
//     (data/updater/nt8-autostart.off, read every tick) and gates the rollback's
//     NinjaTrader restart too (recovery_needed says so, and clears itself).
//   - P3-4: the not-connected P0 names the AddOn link vs the data connection,
//     and the AddOn-link one is not pushed twice for one outage.
//   - P3-5/P3-6: a failed lock release in the self-clear is recorded and
//     retried; a rollback whose re-restart failed (or was switched off) with the
//     old DLL restored is watchdog- and self-clear-eligible.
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

// nt8AutostartOffFile is the operator's off switch ON DISK (round 2, P2-1):
// <data>/updater/nt8-autostart.off. Its presence turns every automatic
// NinjaTrader start off exactly like NT8_AUTOSTART=off — the watchdog, the
// Update waits' one start, and the rollback's NinjaTrader re-restart — and it is
// read on EVERY tick/use, so the owner can lay it down (or move it away) without
// restarting the worker.
const nt8AutostartOffFile = "nt8-autostart.off"

// autostartOff is "" when automatic NinjaTrader starts are allowed NOW, else
// why not. A file that cannot be read (anything but "does not exist") reads OFF:
// an unread switch never starts NinjaTrader.
func (w *Worker) autostartOff() string {
	if !nt8AutostartEnabled() {
		return nt8AutostartEnv + "=off"
	}
	p := filepath.Join(w.dataDir(), updaterwire.UpdaterDirName, nt8AutostartOffFile)
	_, err := os.Lstat(p)
	switch {
	case err == nil:
		return "the off-switch file " + p + " is present"
	case errors.Is(err, os.ErrNotExist):
		return ""
	}
	return "the off-switch file " + p + " cannot be read (" + clipText(err.Error()) + ")"
}

// nt8InstallerImages are the Windows images that mean NinjaTrader is being
// updated BY ITSELF (round 2, P2-1): ntau.exe is NinjaTrader's own auto-updater
// (bin\ntau.exe; it writes Documents\NinjaTrader 8\NTAutoUpdateLog_<n>.txt:
// 2026-11-28 17:35:03 it closed NinjaTrader, 17:35:13 forced it, ran
// msiexec.exe on NinjaTrader.Install.msi 17:35:13–17:35:38 and relaunched
// NinjaTrader at 17:35:46), and msiexec.exe is the Windows Installer running
// that MSI. A start while either runs races the installer.
var nt8InstallerImages = []string{"ntau.exe", "msiexec.exe"}

// nt8InstallerRunning returns the first installer image tasklist sees ("" =
// none). A probe error is returned (the caller never starts on it).
func nt8InstallerRunning(ctx context.Context, r nt8Restart) (string, error) {
	for _, img := range nt8InstallerImages {
		up, err := r.imageRunning(ctx, img)
		if err != nil {
			return "", fmt.Errorf("%s: %w", img, err)
		}
		if up {
			return img, nil
		}
	}
	return "", nil
}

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
	// wdConfirm (round 2, P2-1): "not running" must be read on two consecutive
	// ticks at least this far apart before a start — NinjaTrader's own
	// auto-update closes it for ~33 s, and the owner's own restart races too.
	wdConfirm = 2 * time.Minute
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
	// notRunningAt is the first of the consecutive "not running" probes (round
	// 2): a start needs a second one ≥ ackWaitProbeEvery later, the same
	// confirmation the watchdog asks for (NinjaTrader's own updater closes it).
	notRunningAt time.Time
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
	if off := a.w.autostartOff(); off != "" {
		a.ev["nt8_autostart"] = "off (" + off + ")"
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
		a.notRunningAt = time.Time{}
		return false
	}
	if running {
		a.notRunningAt = time.Time{}
		return false
	}
	if inst, ierr := nt8InstallerRunning(ctx, r); ierr != nil || inst != "" {
		if ierr != nil {
			a.ev["nt8_autostart_installer_probe_error"] = clipText(ierr.Error())
		} else {
			a.ev["nt8_autostart_waits_for"] = inst + " (NinjaTrader's own update) at " + ctClock(now)
		}
		a.notRunningAt = time.Time{}
		return false
	}
	if a.notRunningAt.IsZero() {
		a.notRunningAt = now // confirm on the next probe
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
	OffWhy       string // why !Enabled (NT8_AUTOSTART=off, or the off-switch file)
	JobActive    string // the worker's running job id ("" = none)
	HoldBlocks   string // "" = no hold blocks a start; else why
	Running      bool
	ProbeErr     error
	Installer    string // an NT8 installer image running ("" = none; read only when NT8 is not running)
	InstallerErr error  // the installer probe failed (never starts on it)
	MarketKnown  bool   // a calendar is wired
	MarketWindow bool   // open, or opens within wdMarketLead
}

// wdState is the watchdog's memory (in-process: a worker restart forgets it).
type wdState struct {
	attempts []time.Time // start attempts, pruned to the last hour
	gaveUp   bool        // 6 tries in an hour failed; quiet until NT8 is seen running
	// not-connected episode
	notConnSince   time.Time
	notConnAlerted bool
	// notRunningSince: the first "not running" sample of the current unbroken
	// streak (round 2, P2-1); zero after any other reading or a start.
	notRunningSince time.Time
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
	// Every reading below that is not "NinjaTrader read NOT running, nothing
	// else in the way" breaks the confirmation streak.
	streak := st.notRunningSince
	st.notRunningSince = time.Time{}
	switch {
	case !in.Enabled:
		why := in.OffWhy
		if why == "" {
			why = nt8AutostartEnv + "=off"
		}
		return wdNone, "auto-start is off: " + why
	case in.JobActive != "":
		return wdNone, "an Update job (" + in.JobActive + ") owns NinjaTrader"
	case in.HoldBlocks != "":
		return wdNone, in.HoldBlocks
	case in.ProbeErr != nil:
		return wdNone, "the NinjaTrader probe failed: " + clipText(in.ProbeErr.Error())
	case in.Running:
		st.gaveUp = false
		return wdNone, "NinjaTrader is running"
	case in.InstallerErr != nil:
		return wdNone, "the NinjaTrader installer check failed (" + clipText(in.InstallerErr.Error()) + ") — never starting over an install it cannot see"
	case in.Installer != "":
		return wdNone, "NinjaTrader's own update is running (" + in.Installer + ") — it closes and relaunches NinjaTrader itself"
	case !in.MarketKnown:
		return wdNone, "no market calendar is wired — never starting NinjaTrader on an unread schedule"
	case !in.MarketWindow:
		return wdNone, "the market is closed and does not open within 30 min"
	}
	st.notRunningSince = streak
	if st.notRunningSince.IsZero() {
		st.notRunningSince = in.Now
	}
	if in.Now.Sub(st.notRunningSince) < wdConfirm {
		return wdNone, "NinjaTrader is not running since the sample at " + ctClock(st.notRunningSince) + " — confirming on a tick ≥ 2 min after it"
	}
	switch {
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

// NT8LinkView mirrors one /api/health nt8 entry (the fields read here).
type NT8LinkView struct {
	Link       string `json:"link"`
	FeedStatus string `json:"feed_status"`
	// LinkDownSince (round 2, P3-4) is the bot's own NT8-link-down spell start
	// (RFC3339; absent while the link is up or unmeasured) — the SAME instant
	// the bot's nt8-link-down P0 keys its episode on ("linkdown:<unix>"), so the
	// worker's alert for that outage carries that id and the bot pushes it only
	// when nt8-link-down has not already told the owner.
	LinkDownSince string `json:"link_down_since,omitempty"`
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

// nt8Conn is one read of the NT8 link + data connection (connectedNow).
type nt8Conn struct {
	connected, known bool
	// linkDown: every reading trader has the AddOn's TCP link DOWN (NinjaTrader
	// runs, the AddOn is not linked to the bot) — as opposed to the link up with
	// the data connection not Connected (round 2, P3-4: two different outages,
	// two different owner actions).
	linkDown bool
	// linkDownSince: the bot's own link-down spell start (earliest reported).
	linkDownSince time.Time
	detail        string
}

// connectedNow reads whether any running trader sees NT8 linked with its price
// feed Connected. known=false when nothing could be read (no trader, no reader).
func (w *Worker) connectedNow(ctx context.Context) nt8Conn {
	hr, ok := w.app.(botHealthReader)
	if !ok {
		return nt8Conn{detail: "no health reader"}
	}
	h, err := hr.BotHealth(ctx)
	if err != nil {
		return nt8Conn{detail: "health: " + clipText(err.Error())}
	}
	links := h.NT8
	if len(links) == 0 {
		return nt8Conn{detail: "no running trader reports NT8"}
	}
	var parts []string
	allDown, allLinkDown := true, true
	var since time.Time
	for id, l := range links {
		if l.Link == "up" && l.FeedStatus == "Connected" {
			return nt8Conn{connected: true, known: true}
		}
		if l.Link != "down" {
			allLinkDown = false
		} else if t, perr := time.Parse(time.RFC3339, l.LinkDownSince); perr == nil && (since.IsZero() || t.Before(since)) {
			since = t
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
		return nt8Conn{detail: strings.Join(parts, "; ")}
	}
	c := nt8Conn{known: true, linkDown: allLinkDown, detail: strings.Join(parts, "; ")}
	if allLinkDown {
		c.linkDownSince = since
	}
	return c
}

// notConnectedEvent is the P0 for "NinjaTrader runs but the bot gets nothing"
// (round 2, P3-4): it names WHICH link is down. The AddOn-link variant carries
// the bot's own link-down spell id ("linkdown:<unix>", the id of its
// nt8-link-down P0 for the same outage) so the bot's pump does not push it when
// nt8-link-down already told the owner (nt8watchlog.SupersededBy) — one P0 per
// outage.
func notConnectedEvent(c nt8Conn, since time.Time) (id, text string) {
	if c.linkDown {
		id = "wd-" + strconv.FormatInt(since.Unix(), 10)
		if !c.linkDownSince.IsZero() {
			id = nt8watchlog.LinkDownEpisodeID(c.linkDownSince)
		}
		return id, "🚨 vl — NT8 is open but the VL AddOn is NOT linked to the bot (AddOn link down) since " + ctClock(since) + " (" + c.detail + "). NinjaTrader runs, but the AddOn's connection to the bot is down, so the bot gets no bars and cannot trade. In NinjaTrader check the Control Center log for the VL AddOn; restarting NinjaTrader reloads it."
	}
	return "wd-" + strconv.FormatInt(since.Unix(), 10), "🚨 vl — NT8 is open but its DATA CONNECTION is not Connected since " + ctClock(since) + " (" + c.detail + "). The AddOn is linked to the bot, but NinjaTrader's price feed is down: starting NinjaTrader cannot log in for you — in NinjaTrader connect the Tradovate data connection."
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
	off := w.autostartOff()
	in := wdIn{Now: now, Enabled: off == "", OffWhy: off, JobActive: active}
	if in.Enabled && in.JobActive == "" {
		in.HoldBlocks = w.watchdogHold()
	}
	r := newNT8Restart(w.winSeam(), addonExe(), w.host.Sleep)
	if in.Enabled && in.JobActive == "" && in.HoldBlocks == "" {
		in.Running, in.ProbeErr = r.isRunning(ctx)
		if in.ProbeErr == nil && !in.Running {
			in.Installer, in.InstallerErr = nt8InstallerRunning(ctx, r)
		}
		in.MarketWindow, in.MarketKnown, st.calSource = w.marketWindow(ctx, now)
	}
	act, why := decideNT8Watchdog(in, st)
	switch act {
	case wdStart:
		st.attempts = append(st.attempts, now)
		st.notRunningSince = time.Time{} // the next start is confirmed afresh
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
		c := w.connectedNow(ctx)
		switch {
		case !c.known:
			// unknown is not "down": no episode starts or ends on it
		case c.connected:
			st.notConnSince, st.notConnAlerted = time.Time{}, false
		default:
			if st.notConnSince.IsZero() {
				st.notConnSince = now
			}
			if !st.notConnAlerted && now.Sub(st.notConnSince) >= wdNotConnectedAfter {
				st.notConnAlerted = true
				id, text := notConnectedEvent(c, st.notConnSince)
				w.pushNT8Event(nt8watchlog.KindNotConnected, id, text)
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
// return on the old build after a proven rollback. Round 2 (P3-6): besides
// rollbackAddonDown, a rollback whose NinjaTrader re-restart FAILED, or was
// skipped by the off switch, qualifies once its OLD DLL is restored on disk
// (addon_restore "restored") — opening NinjaTrader is then exactly the step its
// recovery asks for, and the same proof clears it.
func autoRecoverable(j updaterjob.Job) bool {
	if j.State != updaterjob.StateRecoveryNeeded {
		return false
	}
	switch {
	case j.RecoveryReason == rollbackAddonDown:
		return true
	case strings.HasPrefix(j.RecoveryReason, rollbackReRestartFailed), strings.HasPrefix(j.RecoveryReason, rollbackAutostartOffPrefix):
		return oldAddonRestored(j)
	}
	return false
}

// oldAddonRestored: the rollback's addon_restore receipt says the previous DLL
// is back in bin/Custom.
func oldAddonRestored(j updaterjob.Job) bool {
	rc, ok := lastReceiptOf(j, "addon_restore")
	return ok && rc.OK && rc.Evidence["outcome"] == "restored"
}

func lastReceiptOf(j updaterjob.Job, step string) (updaterjob.Receipt, bool) {
	for i := len(j.Receipts) - 1; i >= 0; i-- {
		if j.Receipts[i].Step == step {
			return j.Receipts[i], true
		}
	}
	return updaterjob.Receipt{}, false
}

// rollbackRestartedAt is when the rollback's NinjaTrader restart began, read
// from the job file: the nt8_rerestart receipt's start (also written when the
// restart failed or was skipped), else the end of the addon_restore (the old DLL
// on disk). Zero = no proof floor (the self-clear then never fires).
func rollbackRestartedAt(j updaterjob.Job) time.Time {
	if rc, ok := lastReceiptOf(j, "nt8_rerestart"); ok {
		return rc.StartedAt
	}
	if rc, ok := lastReceiptOf(j, "addon_restore"); ok && rc.OK {
		return rc.EndedAt
	}
	return time.Time{}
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
	ledger := nt8watchlog.Path(w.dataDir())
	for _, j := range jobs {
		if !autoRecoverable(j) {
			continue
		}
		if _, done := nt8watchlog.Find(ledger, nt8watchlog.KindRecovered, recoveredEventID(j.JobID)); done {
			continue
		}
		hs, _ := ReadHoldFor(w.dataDir(), j.JobID)
		if hs != HoldOurs {
			// Round 2 (P3-5): THIS self-clear released the hold on an earlier
			// pass and only its lock release failed (recorded in the ledger) —
			// retry the lock release; any other hold state was a human's act.
			if _, pending := nt8watchlog.Find(ledger, nt8watchlog.KindRecoverLockPending, recoveredEventID(j.JobID)); pending && hs == HoldAbsent {
				w.autoRecoverLock(j, "released on an earlier pass")
			}
			continue
		}
		if why := w.autoRecoverProof(ctx, j); why != "" {
			continue
		}
		w.autoRecover(j)
	}
}

// autoRecoverProof is "" when the AddOn now acks THIS job's hold on the OLD
// build, received after the rollback's NinjaTrader restart began, and the bot
// serves the pre-update build. Round 2 (P1-1): never an accept_seq comparison —
// j.Addon.OldAcceptSeq is a number from the pre-update bot process and the
// rollback restarted the bot (its counter starts at 0 again).
func (w *Worker) autoRecoverProof(ctx context.Context, j updaterjob.Job) string {
	m, err := w.app.Maintenance(ctx)
	if err != nil {
		return "maintenance: " + err.Error()
	}
	oldBuild := rollbackOldBuild(j)
	if !validBuildID(oldBuild) {
		return fmt.Sprintf("the job names no valid previous AddOn build (%q)", oldBuild)
	}
	if why := rollbackAckProof(m.AddonAck, j.JobID, oldBuild, rollbackRestartedAt(j), w.host.Now()); why != "" {
		return why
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
	if err := w.autoRecoveryReleaseHold(j.JobID); err != nil {
		w.logf("updater: job %s: auto-recovery: the hold release failed: %v — recovery_needed stays, retried next tick (the steps in `vl-updater recovery` apply)", j.JobID, err)
		return
	}
	w.autoRecoverLock(j, "released")
}

// autoRecoverLock releases the job's main-tree lock and, once it is released,
// finishes the self-clear (unlatch + the RECOVERED record). A failed lock
// release (round 2, P3-5) is RECORDED (worker log + a KindRecoverLockPending
// ledger line, once) and retried on every later pass — never left behind.
func (w *Worker) autoRecoverLock(j updaterjob.Job, hold string) {
	start := w.host.Now()
	lrec := w.lockReleaseReceipt(lockSessionFor(j.JobID), w.host.Now())
	lock := lrec.Evidence["outcome"]
	if !lrec.OK {
		w.logf("updater: job %s: auto-recovery: hold %s, but the main-tree lock release failed (%s: %s) — recorded, retried every pass until it is released", j.JobID, hold, orNA(lock), lrec.Err)
		if _, pending := nt8watchlog.Find(nt8watchlog.Path(w.dataDir()), nt8watchlog.KindRecoverLockPending, recoveredEventID(j.JobID)); !pending {
			w.pushNT8Event(nt8watchlog.KindRecoverLockPending, recoveredEventID(j.JobID),
				"⚠️ vl — the Update "+j.ReleaseID+" finished its rollback at "+ctClock(start)+" and its maintenance hold is released (trading resumed on the previous build), but its main-tree lock could not be released ("+clipText(lrec.Err)+"). The updater retries every minute; a new Update waits until it is released.")
		}
		return
	}
	w.mu.Lock()
	if w.stopped == "recovery_needed: "+j.JobID {
		w.stopped = ""
	}
	w.mu.Unlock()
	sha := ""
	if j.Install != nil {
		sha = j.Install.SHA
	}
	w.logf("updater: job %s: RECOVERED automatically at %s — the AddOn acks this job's hold on the previous build %s (received after the rollback's NinjaTrader restart) and health serves %s; hold %s, lock %s",
		j.JobID, ctClock(start), orNA(rollbackOldBuild(j)), orNA(sha), hold, orNA(lock))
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

func orIf(cond bool, yes, no string) string {
	if cond {
		return yes
	}
	return no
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
