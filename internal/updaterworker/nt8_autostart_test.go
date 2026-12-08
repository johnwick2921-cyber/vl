package updaterworker

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"vl/internal/nt8watchlog"
	"vl/internal/updaterjob"
	"vl/internal/updaterjob/release1schema"
	"vl/logger"
)

// fix/nt8-autostart-1205 (owner order 2026-12-05 "why it has to keep nt8 on").
// Every pin here runs the PRODUCTION step / watchdog code over the rig's fake
// Windows seam (runWin) — no real NinjaTrader is ever probed or started.

// winCalls counts the fake Windows commands the worker issued.
type winCalls struct {
	starts, closes, stops, probes int
	startAt                       []time.Time // the rig clock at each Start-Process
}

// countWin wraps the rig's fake Windows seam with counters.
func countWin(r *rig) *winCalls {
	c := &winCalls{}
	inner := r.w.runWin
	r.w.runWin = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		joined := name + " " + strings.Join(args, " ")
		switch {
		case strings.Contains(joined, "Start-Process"):
			c.starts++
			c.startAt = append(c.startAt, r.clock.Now())
		case strings.Contains(joined, "CloseMainWindow"):
			c.closes++
		case strings.Contains(joined, "Stop-Process"):
			c.stops++
		case strings.Contains(name, "tasklist"):
			c.probes++
		}
		return inner(ctx, name, args...)
	}
	return c
}

func ledger(t *testing.T, r *rig) []nt8watchlog.Event {
	t.Helper()
	evs, _, _, err := nt8watchlog.ReadFrom(nt8watchlog.Path(r.data), 0)
	if err != nil {
		t.Fatal(err)
	}
	return evs
}

func ledgerKinds(evs []nt8watchlog.Event) string {
	var k []string
	for _, e := range evs {
		k = append(k, e.Kind)
	}
	return strings.Join(k, ",")
}

func lastReceipt(j updaterjob.Job, step string) (updaterjob.Receipt, bool) {
	for i := len(j.Receipts) - 1; i >= 0; i-- {
		if j.Receipts[i].Step == step {
			return j.Receipts[i], true
		}
	}
	return updaterjob.Receipt{}, false
}

func enableAutostart(t *testing.T, on bool) {
	t.Helper()
	orig := nt8AutostartEnabled
	nt8AutostartEnabled = func() bool { return on }
	t.Cleanup(func() { nt8AutostartEnabled = orig })
}

// ── 1. the Update's own waits ───────────────────────────────────────────────

// INCIDENT REPLAY (2026-12-05 13:18:20): NinjaTrader dies right after the new
// bot booted, before boot_verify sees the AddOn ack. The wait must START it once
// and keep waiting — the job completes on the release, it does not roll back.
// Mutant "update step fails instead of starting NT8" (drop aw.check) → RED: the
// job rolls back.
func TestBootVerifyStartsAClosedNT8AndKeepsWaiting(t *testing.T) {
	enableAutostart(t, true)
	r := newRig(t, withCSChanged())
	calls := countWin(r)
	r.w.crash = func(q string) {
		if q == "boot_verified/started" {
			r.set(func() { r.nt8Running = false; r.addonConnected = false }) // NT8 crashed
		}
	}
	j := r.runToEnd(t)
	r.noViolations(t)
	if j.State != updaterjob.StateComplete {
		t.Fatalf("job %s (error %q, reason %q), want complete: a crashed NT8 must be started, not rolled back on", j.State, j.Error, j.RecoveryReason)
	}
	rc, ok := lastReceipt(j, "boot_verify")
	if !ok || !rc.OK || !strings.HasPrefix(rc.Evidence["nt8_autostart"], "started at ") {
		t.Fatalf("boot_verify receipt must record the start: %+v", rc)
	}
	if calls.starts != 2 { // the forward restart + this one
		t.Fatalf("Start-Process calls = %d, want 2 (the restart step + ONE start in the wait)", calls.starts)
	}
	if k := ledgerKinds(ledger(t, r)); k != nt8watchlog.KindStarted {
		t.Fatalf("owner push ledger = %q, want one %s", k, nt8watchlog.KindStarted)
	}
}

// The same crash between the restart and the reconnect ack (addon_reconnect).
func TestAddonReconnectStartsAClosedNT8AndKeepsWaiting(t *testing.T) {
	enableAutostart(t, true)
	r := newRig(t, withCSChanged())
	calls := countWin(r)
	r.w.crash = func(q string) {
		if q == "addon_reconnected/started" {
			r.set(func() { r.nt8Running = false; r.addonConnected = false })
		}
	}
	j := r.runToEnd(t)
	r.noViolations(t)
	if j.State != updaterjob.StateComplete {
		t.Fatalf("job %s (error %q), want complete", j.State, j.Error)
	}
	rc, _ := lastReceipt(j, "addon_reconnect")
	if !strings.HasPrefix(rc.Evidence["nt8_autostart"], "started at ") || calls.starts != 2 {
		t.Fatalf("addon_reconnect must start NT8 once: evidence %v, starts %d", rc.Evidence, calls.starts)
	}
}

// NT8_AUTOSTART=off: the wait never starts NinjaTrader (and says so). Mutant
// "NT8_AUTOSTART ignored" → RED.
func TestAckWaitHonoursNT8AutostartOff(t *testing.T) {
	enableAutostart(t, false)
	r := newRig(t, withCSChanged())
	calls := countWin(r)
	r.w.crash = func(q string) {
		if q == "boot_verified/started" {
			r.set(func() { r.nt8Running = false; r.addonConnected = false })
		}
	}
	j := r.runToEnd(t)
	if j.State == updaterjob.StateComplete {
		t.Fatalf("with %s=off a closed NT8 cannot ack: the job must not complete", nt8AutostartEnv)
	}
	if calls.starts != 1 { // the restart step only
		t.Fatalf("Start-Process calls = %d, want 1 (no automatic start when off)", calls.starts)
	}
}

// A running NinjaTrader that simply has not acked yet is NEVER started again.
func TestAckWaitNeverStartsARunningNT8(t *testing.T) {
	enableAutostart(t, true)
	r := newRig(t, withCSChanged())
	calls := countWin(r)
	r.set(func() { r.noReconnect = true }) // NT8 up, the AddOn never acks
	j := r.runToEnd(t)
	if j.State != updaterjob.StateRolledBack {
		t.Fatalf("job %s, want rolled_back (reconnect timeout)", j.State)
	}
	if calls.starts != 1 { // the forward restart only (no previous DLL: no re-restart)
		t.Fatalf("Start-Process calls = %d, want 1 — a RUNNING NT8 is never started by the wait", calls.starts)
	}
}

// INCIDENT REPLAY (rollback, 2026-12-05 13:28:50): NinjaTrader had already
// crashed when the rollback re-restarted it. The old code's stop (CloseMainWindow
// on no process) failed, the error was SHADOWED, the start never ran and the
// receipt read "restarted" in 0.3 s; the reconnect then timed out →
// recovery_needed. Now a closed NinjaTrader is started and the rollback is proven.
func TestRollbackStartsANT8ThatAlreadyCrashed(t *testing.T) {
	enableAutostart(t, true)
	r := newRig(t, withCSChanged())
	writeFile(r.t, filepath.Join(r.nt8docs, "bin", "Custom", "VL.AddOn.dll"), "old AddOn DLL\n")
	r.set(func() { r.noReconnect = true; r.closeFailsWhenNotRunning = true })
	r.w.crash = func(q string) {
		if q == "rolling_back/started" {
			r.set(func() { r.nt8Running = false; r.addonConnected = false }) // NT8 crashed
		}
	}
	j := r.runToEnd(t)
	r.noViolations(t)
	if j.State != updaterjob.StateRolledBack {
		t.Fatalf("job %s (reason %q), want rolled_back: the crashed NT8 must be started on the old AddOn", j.State, j.RecoveryReason)
	}
	rc, _ := lastReceipt(j, "nt8_rerestart")
	if rc.Evidence["outcome"] != "restarted" || !strings.HasPrefix(rc.Evidence["was_running"], "false") {
		t.Fatalf("nt8_rerestart evidence %v, want restarted from a closed NT8", rc.Evidence)
	}
}

// The shadowed error, pinned on its own: a re-restart whose START fails must
// read failed, never "restarted".
func TestRollbackReRestartFailureIsNeverRestarted(t *testing.T) {
	enableAutostart(t, true) // round 2: off would now SKIP the re-restart (its own pin); the AddOn never reconnects, so NinjaTrader stays up and the wait starts nothing
	r := newRig(t, withCSChanged())
	writeFile(r.t, filepath.Join(r.nt8docs, "bin", "Custom", "VL.AddOn.dll"), "old AddOn DLL\n")
	r.set(func() { r.noReconnect = true })
	inner := r.w.runWin
	r.w.runWin = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		r.mu.Lock()
		restored := r.addonRestored
		r.mu.Unlock()
		if restored && strings.Contains(strings.Join(args, " "), "Start-Process") {
			return []byte("access denied"), errFakeStart
		}
		return inner(ctx, name, args...)
	}
	j := r.runToEnd(t)
	if j.State != updaterjob.StateRecoveryNeeded {
		t.Fatalf("job %s, want recovery_needed", j.State)
	}
	rc, _ := lastReceipt(j, "nt8_rerestart")
	if rc.OK || rc.Evidence["outcome"] != "failed" {
		t.Fatalf("a failed re-restart reads %+v — must be failed, never restarted", rc)
	}
}

var errFakeStart = &fakeStartErr{}

type fakeStartErr struct{}

func (*fakeStartErr) Error() string { return "fake Start-Process failure (rollback)" }

// ── 2. the watchdog ─────────────────────────────────────────────────────────

func TestDecideNT8Watchdog(t *testing.T) {
	now := time.Date(2026, 12, 7, 9, 0, 0, 0, logger.CTLocation()) // a Monday
	base := wdIn{Now: now, Enabled: true, MarketKnown: true, MarketWindow: true}
	cases := []struct {
		name  string
		in    func(wdIn) wdIn
		st    wdState
		want  wdAction
		fresh bool // round 2: the FIRST not-running sample (no confirmed streak yet)
	}{
		{"closed + open market, confirmed 2 min apart → start", func(i wdIn) wdIn { return i }, wdState{}, wdStart, false},
		{"closed + open market, FIRST sample → confirm, no start", func(i wdIn) wdIn { return i }, wdState{}, wdNone, true},
		{"closed, streak only 1 min old → no start", func(i wdIn) wdIn { return i }, wdState{notRunningSince: now.Add(-time.Minute)}, wdNone, false},
		{"ntau.exe (NT8's own updater) running", func(i wdIn) wdIn { i.Installer = "ntau.exe"; return i }, wdState{}, wdNone, false},
		{"msiexec.exe running", func(i wdIn) wdIn { i.Installer = "msiexec.exe"; return i }, wdState{}, wdNone, false},
		{"installer probe error", func(i wdIn) wdIn { i.InstallerErr = errFakeStart; return i }, wdState{}, wdNone, false},
		{"NT8_AUTOSTART=off", func(i wdIn) wdIn { i.Enabled = false; return i }, wdState{}, wdNone, false},
		{"an Update job runs", func(i wdIn) wdIn { i.JobActive = "j1"; return i }, wdState{}, wdNone, false},
		{"a hold is on disk", func(i wdIn) wdIn { i.HoldBlocks = "a maintenance hold"; return i }, wdState{}, wdNone, false},
		{"probe error", func(i wdIn) wdIn { i.ProbeErr = errFakeStart; return i }, wdState{}, wdNone, false},
		{"running", func(i wdIn) wdIn { i.Running = true; return i }, wdState{}, wdNone, false},
		{"no calendar", func(i wdIn) wdIn { i.MarketKnown = false; return i }, wdState{}, wdNone, false},
		{"market closed (weekend)", func(i wdIn) wdIn { i.MarketWindow = false; return i }, wdState{}, wdNone, false},
		{"last try 9 min ago", func(i wdIn) wdIn { return i }, wdState{attempts: []time.Time{now.Add(-9 * time.Minute)}}, wdNone, false},
		{"last try 10 min ago", func(i wdIn) wdIn { return i }, wdState{attempts: []time.Time{now.Add(-10 * time.Minute)}}, wdStart, false},
		{"6 tries in the hour → give up", func(i wdIn) wdIn { return i }, wdState{attempts: []time.Time{
			now.Add(-59 * time.Minute), now.Add(-50 * time.Minute), now.Add(-40 * time.Minute),
			now.Add(-30 * time.Minute), now.Add(-20 * time.Minute), now.Add(-10 * time.Minute)}}, wdGiveUp, false},
		{"6 tries but the oldest is > 1 h old", func(i wdIn) wdIn { return i }, wdState{attempts: []time.Time{
			now.Add(-61 * time.Minute), now.Add(-50 * time.Minute), now.Add(-40 * time.Minute),
			now.Add(-30 * time.Minute), now.Add(-20 * time.Minute), now.Add(-10 * time.Minute)}}, wdStart, false},
		{"gave up stays quiet", func(i wdIn) wdIn { return i }, wdState{gaveUp: true}, wdNone, false},
	}
	for _, c := range cases {
		st := c.st
		if st.notRunningSince.IsZero() && !c.fresh {
			st.notRunningSince = now.Add(-wdConfirm) // a streak confirmed 2 min ago
		}
		if got, why := decideNT8Watchdog(c.in(base), &st); got != c.want {
			t.Errorf("%s: action %d (%s), want %d", c.name, got, why, c.want)
		}
	}
	st := wdState{gaveUp: true}
	decideNT8Watchdog(wdIn{Now: now, Enabled: true, Running: true}, &st)
	if st.gaveUp {
		t.Fatal("NinjaTrader seen running must clear the give-up latch")
	}
}

func TestWeeklyGlobexWindow(t *testing.T) {
	ct := logger.CTLocation()
	at := func(d, h, m int) time.Time { return time.Date(2026, 12, d, h, m, 0, 0, ct) } // Dec 2026: 5 Sat, 6 Sun, 7 Mon, 11 Fri
	win := func(t time.Time) bool { return weeklyGlobexOpen(t) || weeklyGlobexOpen(t.Add(wdMarketLead)) }
	for _, c := range []struct {
		name string
		t    time.Time
		want bool
	}{
		{"Sat 12:00", at(5, 12, 0), false},
		{"Sun 16:00", at(6, 16, 0), false},
		{"Sun 16:30 (opens within 30 min)", at(6, 16, 30), true},
		{"Sun 17:00", at(6, 17, 0), true},
		{"Mon 09:00", at(7, 9, 0), true},
		{"Mon 16:10 (daily break, 50 min to reopen)", at(7, 16, 10), false},
		{"Mon 16:30 (daily break, 30 min to reopen)", at(7, 16, 30), true},
		{"Fri 15:59", at(11, 15, 59), true},
		{"Fri 16:00", at(11, 16, 0), false},
		{"Fri 20:00", at(11, 20, 0), false},
	} {
		if got := win(c.t); got != c.want {
			t.Errorf("%s: window %v, want %v", c.name, got, c.want)
		}
	}
}

// wdRig: a rig with NO job, NinjaTrader closed, the market window forced.
func wdRig(t *testing.T, window bool) (*rig, *winCalls) {
	enableAutostart(t, true)
	r := newRig(t)
	r.set(func() { r.nt8Running = false; r.addonConnected = false })
	r.w.cfg.MarketOpenWithin = func(time.Time, time.Duration) bool { return window }
	return r, countWin(r)
}

func TestWatchdogStartsAClosedNT8WhenTheMarketIsOpen(t *testing.T) {
	r, calls := wdRig(t, true)
	st := &wdState{}
	r.w.watchdogTick(t.Context(), st) // round 2: the first not-running sample only
	r.clock.Advance(wdConfirm)
	r.w.watchdogTick(t.Context(), st)
	if calls.starts != 1 {
		t.Fatalf("Start-Process calls = %d, want 1", calls.starts)
	}
	evs := ledger(t, r)
	if len(evs) != 1 || evs[0].Kind != nt8watchlog.KindStarted || !strings.Contains(evs[0].Text, "NT8 was closed — started it again at ") {
		t.Fatalf("owner push = %+v, want one %q", evs, "NT8 was closed — started it again at HH:MM")
	}
	// it never stops or kills NinjaTrader
	if calls.closes != 0 || calls.stops != 0 {
		t.Fatalf("the watchdog closed/stopped NinjaTrader (%d/%d) — it must never", calls.closes, calls.stops)
	}
	// running now: the next tick does nothing
	r.w.watchdogTick(t.Context(), st)
	if calls.starts != 1 {
		t.Fatalf("a running NT8 was started again (%d)", calls.starts)
	}
}

// Mutant "no rate limit" → RED.
func TestWatchdogRateLimitAndGiveUp(t *testing.T) {
	r, calls := wdRig(t, true)
	r.set(func() { r.startDoesNotBringUp = true }) // every start "succeeds" but NT8 never stays up
	st := &wdState{}
	for i := 0; i < 70; i++ { // 70 one-minute ticks (each failed start also spends its own verify wait)
		r.w.watchdogTick(t.Context(), st)
		r.clock.Advance(time.Minute)
	}
	for i := 1; i < len(calls.startAt); i++ {
		if gap := calls.startAt[i].Sub(calls.startAt[i-1]); gap < wdMinGap {
			t.Fatalf("starts %d and %d are %s apart, want ≥ %s", i, i+1, gap, wdMinGap)
		}
	}
	if calls.starts != wdMaxPerHour {
		t.Fatalf("Start-Process calls in 70 min = %d, want %d (≤1 per 10 min, ≤6 per hour, then stop)", calls.starts, wdMaxPerHour)
	}
	var failed int
	for _, e := range ledger(t, r) {
		if e.Kind == nt8watchlog.KindStartFailed {
			failed++
			if !strings.Contains(e.Text, "NT8 could not be started") {
				t.Fatalf("give-up text %q", e.Text)
			}
		}
	}
	if failed != 1 {
		t.Fatalf("%s pushes = %d, want exactly 1", nt8watchlog.KindStartFailed, failed)
	}
}

// Mutant "watchdog starts during maintenance hold" → RED.
func TestWatchdogNeverStartsUnderAnUpdateHold(t *testing.T) {
	r, calls := wdRig(t, true)
	if _, err := HoldForJob(r.data, "job-hold-0001abcd", boxReleaseID, r.clock.Now()); err != nil {
		t.Fatal(err)
	}
	r.w.watchdogTick(t.Context(), &wdState{})
	if calls.starts != 0 || calls.probes != 0 {
		t.Fatalf("under an Update hold the watchdog started/probed NT8 (%d/%d)", calls.starts, calls.probes)
	}
	// a running job blocks too
	r.w.mu.Lock()
	r.w.active = "job-run-0001abcd"
	r.w.mu.Unlock()
	if err := ReleaseJob(r.data, "job-hold-0001abcd"); err != nil {
		t.Fatal(err)
	}
	r.w.watchdogTick(t.Context(), &wdState{})
	if calls.starts != 0 {
		t.Fatalf("with a running Update job the watchdog started NT8 (%d)", calls.starts)
	}
}

// Mutant "watchdog starts on a closed weekend" → RED (the production window:
// no override, the bot reports no calendar → the weekly Globex schedule).
func TestWatchdogNeverStartsOnAClosedWeekend(t *testing.T) {
	r, calls := wdRig(t, true)
	r.w.cfg.MarketOpenWithin = nil
	r.clock.mu.Lock()
	r.clock.t = time.Date(2026, 12, 5, 12, 0, 0, 0, logger.CTLocation()) // Saturday noon
	r.clock.mu.Unlock()
	r.w.watchdogTick(t.Context(), &wdState{})
	if calls.starts != 0 {
		t.Fatalf("Saturday noon: the watchdog started NT8 (%d)", calls.starts)
	}
	// the bot's own calendar answers first: a holiday it calls closed → no start
	f := false
	r.set(func() {
		r.healthCMEOpen = &f
		r.healthReopens = time.Date(2026, 12, 8, 23, 0, 0, 0, time.UTC).Format(time.RFC3339)
	})
	r.clock.mu.Lock()
	r.clock.t = time.Date(2026, 12, 7, 10, 0, 0, 0, logger.CTLocation()) // a Monday the bot calls closed
	r.clock.mu.Unlock()
	r.w.watchdogTick(t.Context(), &wdState{})
	if calls.starts != 0 {
		t.Fatalf("the bot's calendar says closed: the watchdog started NT8 (%d)", calls.starts)
	}
	// Sunday 16:31 CT (weekly schedule, the bot quiet): opens within 30 min → start
	r.set(func() { r.healthCMEOpen = nil; r.healthReopens = "" })
	r.clock.mu.Lock()
	r.clock.t = time.Date(2026, 12, 6, 16, 31, 0, 0, logger.CTLocation())
	r.clock.mu.Unlock()
	sun := &wdState{}
	r.w.watchdogTick(t.Context(), sun) // round 2: confirmed on a tick 2 min later
	r.clock.Advance(wdConfirm)
	r.w.watchdogTick(t.Context(), sun)
	if calls.starts != 1 {
		t.Fatalf("Sunday 16:31: want one start, got %d", calls.starts)
	}
}

// Mutant "NT8_AUTOSTART ignored" → RED.
func TestWatchdogHonoursNT8AutostartOff(t *testing.T) {
	r, calls := wdRig(t, true)
	t.Setenv(nt8AutostartEnv, "off")
	nt8AutostartEnabled = nt8AutostartFromEnv // the real env reader, under NT8_AUTOSTART=off (wdRig's cleanup restores it)
	r.w.watchdogTick(t.Context(), &wdState{})
	if calls.starts != 0 || calls.probes != 0 {
		t.Fatalf("NT8_AUTOSTART=off: the watchdog started/probed NT8 (%d/%d)", calls.starts, calls.probes)
	}
}

func TestNT8AutostartEnvReader(t *testing.T) {
	for v, want := range map[string]bool{"": true, "on": true, "1": true, "off": false, "OFF": false, "0": false, "false": false, "no": false} {
		t.Setenv(nt8AutostartEnv, v)
		if got := nt8AutostartFromEnv(); got != want {
			t.Errorf("%s=%q → %v, want %v", nt8AutostartEnv, v, got, want)
		}
	}
}

// A worker with the PRODUCTION Windows seam and no serve flag can never start
// NinjaTrader through this file (the unit-test safety net).
func TestAutomationDisarmedWithoutServeOrAFakeSeam(t *testing.T) {
	w := &Worker{}
	if w.nt8AutomationArmed() {
		t.Fatal("a bare worker must not be armed")
	}
	w.cfg.NT8Watchdog = true
	if !w.nt8AutomationArmed() {
		t.Fatal("serve's worker must be armed")
	}
}

// NT8 running but its data connection not Connected for 10 min → ONE P0.
func TestWatchdogAlertsOpenButNotConnected(t *testing.T) {
	r, calls := wdRig(t, true)
	r.set(func() {
		r.nt8Running = true
		r.healthNT8 = map[string]NT8LinkView{"trader-a": {Link: "up", FeedStatus: "Disconnected"}}
	})
	st := &wdState{}
	for i := 0; i < 9; i++ {
		r.w.watchdogTick(t.Context(), st)
		r.clock.Advance(time.Minute)
	}
	if n := len(ledger(t, r)); n != 0 {
		t.Fatalf("alerted before 10 min (%d events)", n)
	}
	for i := 0; i < 5; i++ {
		r.w.watchdogTick(t.Context(), st)
		r.clock.Advance(time.Minute)
	}
	evs := ledger(t, r)
	if len(evs) != 1 || evs[0].Kind != nt8watchlog.KindNotConnected || !strings.Contains(evs[0].Text, "NT8 is open but its DATA CONNECTION is not Connected") {
		t.Fatalf("want exactly one %s, got %+v", nt8watchlog.KindNotConnected, evs)
	}
	if calls.starts != 0 || calls.closes != 0 || calls.stops != 0 {
		t.Fatal("a running NT8 must never be started, closed or stopped")
	}
	// an UNKNOWN feed status (no feed_status received yet) is not "down": no new
	// episode starts on it
	st2 := &wdState{}
	r.set(func() {
		r.healthNT8 = map[string]NT8LinkView{"trader-a": {Link: "up", FeedStatus: "UNKNOWN (no feed_status received)"}}
	})
	r.w.watchdogTick(t.Context(), st2)
	if !st2.notConnSince.IsZero() {
		t.Fatal("an unknown feed status must not start a not-connected episode")
	}
	// connected again ends the episode; a new outage alerts again
	r.set(func() { r.healthNT8 = map[string]NT8LinkView{"trader-a": {Link: "up", FeedStatus: "Connected"}} })
	r.w.watchdogTick(t.Context(), st)
	if !st.notConnSince.IsZero() {
		t.Fatal("Connected must end the not-connected episode")
	}
}

// ── 3. recovery_needed clears itself ────────────────────────────────────────

// INCIDENT REPLAY: the rollback ended recovery_needed "NinjaTrader did not come
// back after the rollback". Once NinjaTrader is back and the AddOn acks THIS
// job's hold on the OLD build over a new connection, the job clears itself: the
// hold and the lock are released, a receipt and the reason record it, the
// worker unlatches — and the file stays readable by Release 1 (no new key).
func TestRecoveryNeededClearsItselfWhenTheOldAddOnAcks(t *testing.T) {
	enableAutostart(t, true) // round 2: off would skip the re-restart; the re-restarted NT8 stays up without reconnecting, so the wait starts nothing
	r := newRig(t, withCSChanged())
	writeFile(r.t, filepath.Join(r.nt8docs, "bin", "Custom", "VL.AddOn.dll"), "old AddOn DLL\n")
	r.set(func() { r.noReconnect = true; r.noRollbackReconnect = true })
	j := r.runToEnd(t)
	if j.State != updaterjob.StateRecoveryNeeded || j.RecoveryReason != rollbackAddonDown {
		t.Fatalf("fixture: job %s (%q)", j.State, j.RecoveryReason)
	}
	if s, _ := ReadHoldFor(r.data, boxJobID); s != HoldOurs {
		t.Fatalf("fixture: hold %s, want ours", s)
	}
	// not back yet: nothing changes
	r.w.tryAutoRecover(t.Context())
	if s, _ := ReadHoldFor(r.data, boxJobID); s != HoldOurs {
		t.Fatal("cleared before the AddOn acked the old build")
	}
	// NinjaTrader back on the OLD AddOn, new connection — but its ack names
	// ANOTHER job: not this job's proof, nothing changes
	r.set(func() {
		r.addonSeq++
		r.addonConnected = true
		r.addonConnectedAt = r.clock.Now()
		r.ackJob = "job-other-0001abcd"
	})
	r.clock.Advance(time.Second)
	r.w.tryAutoRecover(t.Context())
	if s, _ := ReadHoldFor(r.data, boxJobID); s != HoldOurs {
		t.Fatal("cleared on an ack that is not this job's hold")
	}
	r.set(func() { r.ackJob = "" })
	r.w.tryAutoRecover(t.Context())
	if s, _ := ReadHoldFor(r.data, boxJobID); s != HoldAbsent {
		t.Fatalf("hold %s after the proof, want released", s)
	}
	r.mu.Lock()
	holder := r.lockHolder
	r.mu.Unlock()
	if holder != "" {
		t.Fatalf("lock still held by %q", holder)
	}
	k := r.job()
	if k.State != updaterjob.StateRecoveryNeeded || k.RecoveryReason != rollbackAddonDown {
		t.Fatalf("the finished job file must stay as written (immutable): %s %q", k.State, k.RecoveryReason)
	}
	r.w.mu.Lock()
	stopped := r.w.stopped
	r.w.mu.Unlock()
	if stopped != "" {
		t.Fatalf("the worker is still latched: %q", stopped)
	}
	e, ok := nt8watchlog.Find(nt8watchlog.Path(r.data), nt8watchlog.KindRecovered, recoveredEventID(boxJobID))
	if !ok || !strings.Contains(e.Text, "finished its rollback") {
		t.Fatalf("no %s record: %+v\nlog:\n%s", nt8watchlog.KindRecovered, e, r.log.String())
	}
	b, err := os.ReadFile(filepath.Join(r.data, "updater", "jobs", boxJobID+".json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := release1schema.Check(b); err != nil {
		t.Fatalf("Release 1 cannot read the job: %v", err)
	}
	// idempotent: a second pass records nothing more
	r.w.tryAutoRecover(t.Context())
	if n := strings.Count(ledgerKinds(ledger(t, r)), nt8watchlog.KindRecovered); n != 1 {
		t.Fatalf("%d recovered records, want 1", n)
	}
}

// A recovery_needed job for ANY other reason is never touched, and a hold that
// is not the job's own is never released.
func TestRecoveryNeededOtherReasonsAreNeverAutoCleared(t *testing.T) {
	j := updaterjob.Job{State: updaterjob.StateRecoveryNeeded, RecoveryReason: "the NT8 restart left NinjaTrader down: x"}
	if autoRecoverable(j) {
		t.Fatal("only rollbackAddonDown may clear itself")
	}
	j.RecoveryReason = rollbackAddonDown
	if !autoRecoverable(j) {
		t.Fatal("rollbackAddonDown is the one self-clearing reason")
	}
}

// The watchdog may open NinjaTrader under the hold of a rollbackAddonDown job
// (its old AddOn is restored — opening NT8 is the recovery step) and under no
// other hold.
func TestWatchdogStartsUnderARollbackAddonDownHoldOnly(t *testing.T) {
	enableAutostart(t, true)
	r := newRig(t, withCSChanged())
	writeFile(r.t, filepath.Join(r.nt8docs, "bin", "Custom", "VL.AddOn.dll"), "old AddOn DLL\n")
	r.set(func() { r.noReconnect = true; r.noRollbackReconnect = true })
	if j := r.runToEnd(t); j.RecoveryReason != rollbackAddonDown {
		t.Fatalf("fixture %q", j.RecoveryReason)
	}
	enableAutostart(t, true)
	r.set(func() { r.nt8Running = false; r.addonConnected = false })
	r.w.cfg.MarketOpenWithin = func(time.Time, time.Duration) bool { return true }
	calls := countWin(r)
	st := &wdState{}
	r.w.watchdogTick(t.Context(), st)
	r.clock.Advance(wdConfirm)
	r.w.watchdogTick(t.Context(), st)
	if calls.starts != 1 {
		t.Fatalf("under the rollbackAddonDown hold the watchdog must open NT8 (starts %d)", calls.starts)
	}
}
