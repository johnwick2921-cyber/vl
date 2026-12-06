package updaterworker

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"vl/internal/nt8watchlog"
	"vl/internal/updaterjob"
	"vl/internal/updaterjob/release1schema"
	"vl/internal/updaterwire"
	ninjatrader "vl/provider/ninjatrader"
)

// release1Readable: the job file this round writes (new evidence keys, the new
// recovery reasons) stays readable by Release 1 (530f233cf, the updater that
// installs this release) — the job schema is unchanged.
func release1Readable(t *testing.T, r *rig) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(r.data, "updater", "jobs", boxJobID+".json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := release1schema.Check(b); err != nil {
		t.Fatalf("Release 1 cannot read the job: %v", err)
	}
}

// fix/nt8-autostart-1205 ROUND 2 (independent review). Every pin runs the
// PRODUCTION step / watchdog / self-clear code over the rig's fake Windows seam.
// The rig models production: accept_seq is PER BOT PROCESS (box.kill resets it,
// provider/ninjatrader/maintenance_wire.go), and a running AddOn keeps reporting
// the build it LOADED until NinjaTrader restarts.

// offFile is the operator off-switch the worker reads every tick (P2-1).
func offFile(r *rig) string { return filepath.Join(r.data, "updater", "nt8-autostart.off") }

// writeOffFile lays the off switch down the way an operator would, keeping the
// updater dir's 0700 / file 0600 (updaterjob refuses a looser data dir).
func writeOffFile(t *testing.T, r *rig) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(offFile(r)), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(offFile(r), []byte("owner: keep NinjaTrader closed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// startsAfterRestore counts Start-Process calls made once the old DLL is back.
func startsAfterRestore(r *rig) *int {
	n := new(int)
	inner := r.w.runWin
	r.w.runWin = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		r.mu.Lock()
		restored := r.addonRestored
		r.mu.Unlock()
		if restored && strings.Contains(strings.Join(args, " "), "Start-Process") {
			*n++
		}
		return inner(ctx, name, args...)
	}
	return n
}

// newAddOnCrashesNT8 models the 2026-12-05 shape: the NEW AddOn crashes
// NinjaTrader every time it loads (13:18:20, a bars request during connect);
// the OLD one, restored by the rollback, does not.
func newAddOnCrashesNT8(r *rig) {
	r.pollHook = func() {
		r.mu.Lock()
		if !r.addonRestored && r.nt8Running {
			r.nt8Running, r.addonConnected = false, false
		}
		r.mu.Unlock()
	}
}

// P1-1 / M3 — THE 2026-12-05 SEQUENCE END TO END. NinjaTrader crashes on the
// new AddOn after the new bot booted; the wait's one start crashes again;
// boot_verify rolls back: the bot is KILLED and relaunched (its accept_seq
// counter restarts at 0), the rollback starts the closed NinjaTrader on the OLD
// AddOn, and that AddOn connects to the relaunched bot as accept_seq 1 — the same
// number the pre-update connection had. The old proof (`seq > OldAcceptSeq`,
// numbers from two different bot processes) read 1 > 1 = false and ended
// recovery_needed for ever. The rollback must be PROVEN.
func TestRollback1205OldAddOnBackAsSeqOneAfterTheBotRestart(t *testing.T) {
	enableAutostart(t, true)
	r := newRig(t, withCSChanged())
	writeFile(r.t, filepath.Join(r.nt8docs, "bin", "Custom", "VL.AddOn.dll"), "old AddOn DLL\n")
	r.w.crash = func(q string) {
		if q == "boot_verified/started" {
			r.set(func() { r.nt8Running, r.addonConnected = false, false })
			newAddOnCrashesNT8(r)
		}
	}
	j := r.runToEnd(t)
	r.noViolations(t)
	if j.Addon == nil || j.Addon.OldAcceptSeq != 1 {
		t.Fatalf("fixture: the pre-update connection must be accept_seq 1, got %+v", j.Addon)
	}
	r.mu.Lock()
	restarts, seq, build := r.restarts, r.addonSeq, r.addonBuild
	r.mu.Unlock()
	if restarts < 2 {
		t.Fatalf("fixture: the bot must be relaunched by the activate AND the rollback (%d)", restarts)
	}
	if seq != 1 || build != boxOldBuild {
		t.Fatalf("fixture: the old AddOn must be back as accept_seq 1 on %s, got seq %d build %s", boxOldBuild, seq, build)
	}
	if j.State != updaterjob.StateRolledBack {
		t.Fatalf("job %s (reason %q): the old AddOn acks this job's hold on the old build after the re-restart — the rollback is proven", j.State, j.RecoveryReason)
	}
	rc, ok := lastReceipt(j, "addon_rollback_reconnect")
	if !ok || !rc.OK || rc.Evidence["outcome"] != "reconnected" || rc.Evidence["acked_build_id"] != boxOldBuild {
		t.Fatalf("addon_rollback_reconnect receipt %+v", rc)
	}
	release1Readable(t, r)
}

// P1-1 — the self-clear after a bot restart. The rollback ended
// recovery_needed (the AddOn did not come back in time); later the bot restarts
// (its accept_seq counts from 0 again) and the OLD AddOn connects as seq 1 — not
// above the pre-update seq 1. The self-clear proves it by this job's held ack,
// the old build, health on the pre-update build and an ack received after the
// rollback's NinjaTrader restart began — never by comparing seq numbers from
// two bot processes.
func TestRecoveryNeededClearsItselfAfterTheBotRestartResetTheSeq(t *testing.T) {
	enableAutostart(t, true)
	r := newRig(t, withCSChanged())
	writeFile(r.t, filepath.Join(r.nt8docs, "bin", "Custom", "VL.AddOn.dll"), "old AddOn DLL\n")
	r.set(func() { r.noReconnect = true; r.noRollbackReconnect = true })
	j := r.runToEnd(t)
	if j.State != updaterjob.StateRecoveryNeeded || j.RecoveryReason != rollbackAddonDown {
		t.Fatalf("fixture: job %s (%q)", j.State, j.RecoveryReason)
	}
	if j.Addon == nil || j.Addon.OldAcceptSeq != 1 {
		t.Fatalf("fixture: OldAcceptSeq %+v, want 1", j.Addon)
	}
	// the bot restarts later (a crash, the owner) — then the old AddOn connects
	r.clock.Advance(3 * time.Minute)
	r.set(func() {
		r.addonSeq = 1 // the relaunched bot's FIRST accept
		r.addonConnected = true
		r.addonConnectedAt = r.clock.Now()
		r.addonBuild = boxOldBuild
	})
	r.clock.Advance(6 * time.Second)
	r.w.tryAutoRecover(t.Context())
	if s, _ := ReadHoldFor(r.data, boxJobID); s != HoldAbsent {
		t.Fatalf("hold %s: the old AddOn acks this job's hold on the old build as accept_seq 1 of a relaunched bot — the job must clear itself", s)
	}
	if _, ok := nt8watchlog.Find(nt8watchlog.Path(r.data), nt8watchlog.KindRecovered, recoveredEventID(boxJobID)); !ok {
		t.Fatal("no recovered record")
	}
}

// recoveryFixture: a rollbackAddonDown job; NinjaTrader then back on the OLD
// AddOn over a new connection of the same bot process (seq above the old one, so
// only the rule under test can hold the clear).
func recoveryFixture(t *testing.T) *rig {
	t.Helper()
	enableAutostart(t, true)
	r := newRig(t, withCSChanged())
	writeFile(r.t, filepath.Join(r.nt8docs, "bin", "Custom", "VL.AddOn.dll"), "old AddOn DLL\n")
	r.set(func() { r.noReconnect = true; r.noRollbackReconnect = true })
	if j := r.runToEnd(t); j.State != updaterjob.StateRecoveryNeeded || j.RecoveryReason != rollbackAddonDown {
		t.Fatalf("fixture: job %s (%q)", j.State, j.RecoveryReason)
	}
	r.clock.Advance(time.Minute)
	r.set(func() {
		r.addonSeq = 5
		r.addonConnected = true
		r.addonConnectedAt = r.clock.Now()
		r.addonBuild = boxOldBuild
	})
	r.clock.Advance(6 * time.Second)
	return r
}

// P2-4 M2 — the self-clear needs /api/health on the pre-update build. Mutant
// "autoRecoverProof without the health-revision check" → RED.
func TestAutoRecoverNeedsHealthOnThePreUpdateBuild(t *testing.T) {
	r := recoveryFixture(t)
	r.set(func() { r.healthRev = strings.Repeat("e", 40) })
	r.w.tryAutoRecover(t.Context())
	if s, _ := ReadHoldFor(r.data, boxJobID); s != HoldOurs {
		t.Fatalf("hold %s: health serves another build — never cleared", s)
	}
	r.set(func() { r.healthRev = "" })
	r.w.tryAutoRecover(t.Context())
	if s, _ := ReadHoldFor(r.data, boxJobID); s != HoldAbsent {
		t.Fatalf("hold %s after health serves the pre-update build, want released", s)
	}
}

// P3-5 — the hold released but the lock release failed: recorded, and the lock
// release is retried on the next pass (the hold is no longer ours then — the
// old code skipped the job for ever and left the lock held and the worker
// latched).
func TestAutoRecoverRetriesAFailedLockRelease(t *testing.T) {
	r := recoveryFixture(t)
	r.set(func() { r.lockReleaseErr = errors.New("vl-lock.sh release: exit 1 (fake)") })
	r.w.tryAutoRecover(t.Context())
	if s, _ := ReadHoldFor(r.data, boxJobID); s != HoldAbsent {
		t.Fatalf("fixture: hold %s, want released before the lock", s)
	}
	r.mu.Lock()
	holder := r.lockHolder
	r.mu.Unlock()
	if holder == "" {
		t.Fatal("fixture: the lock must still be held after the failed release")
	}
	if _, ok := nt8watchlog.Find(nt8watchlog.Path(r.data), nt8watchlog.KindRecovered, recoveredEventID(boxJobID)); ok {
		t.Fatal("RECOVERED recorded while the lock is still held")
	}
	if !strings.Contains(r.log.String(), "lock") {
		t.Fatalf("the failed lock release is not recorded in the log:\n%s", r.log.String())
	}
	r.set(func() { r.lockReleaseErr = nil })
	r.clock.Advance(time.Minute)
	r.w.tryAutoRecover(t.Context())
	r.mu.Lock()
	holder = r.lockHolder
	r.mu.Unlock()
	if holder != "" {
		t.Fatalf("the lock release was not retried: still held by %q", holder)
	}
	if _, ok := nt8watchlog.Find(nt8watchlog.Path(r.data), nt8watchlog.KindRecovered, recoveredEventID(boxJobID)); !ok {
		t.Fatal("no RECOVERED record after the retried lock release")
	}
	r.w.mu.Lock()
	stopped := r.w.stopped
	r.w.mu.Unlock()
	if stopped != "" {
		t.Fatalf("worker still latched: %q", stopped)
	}
}

// P2-4 M4 — a crash loop inside ONE ack wait starts NinjaTrader at most once.
// Mutant "ackWaitNT8 without the a.started once-guard" → RED (a start every
// probe).
func TestAckWaitStartsOnceInACrashLoop(t *testing.T) {
	enableAutostart(t, true)
	r := newRig(t, withCSChanged()) // no previous DLL: no rollback re-restart
	calls := countWin(r)
	r.w.crash = func(q string) {
		if q == "boot_verified/started" {
			r.set(func() { r.nt8Running, r.addonConnected = false, false })
			newAddOnCrashesNT8(r)
		}
	}
	j := r.runToEnd(t)
	if j.State == updaterjob.StateComplete {
		t.Fatalf("fixture: a NinjaTrader that crashes on every load cannot ack")
	}
	if calls.starts != 2 {
		t.Fatalf("Start-Process calls = %d, want 2 (the restart step + ONE start in the boot_verify wait, whatever the crash loop does)", calls.starts)
	}
}

// P2-4 M6 — the rollback re-restart never starts NinjaTrader on a probe it
// could not read. Mutant "rollbackRestartNT8 treats a tasklist error as not
// running" → RED (a second NinjaTrader may be started over a running one).
func TestRollbackReRestartNeverStartsOnAProbeError(t *testing.T) {
	enableAutostart(t, true)
	r := newRig(t, withCSChanged())
	writeFile(r.t, filepath.Join(r.nt8docs, "bin", "Custom", "VL.AddOn.dll"), "old AddOn DLL\n")
	r.set(func() { r.noReconnect = true })
	inner := r.w.runWin
	var startsRestored int
	r.w.runWin = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		r.mu.Lock()
		restored := r.addonRestored
		r.mu.Unlock()
		if restored && strings.Contains(name, "tasklist") {
			return []byte("ERROR: RPC server unavailable"), errors.New("exit status 1")
		}
		if restored && strings.Contains(strings.Join(args, " "), "Start-Process") {
			startsRestored++
		}
		return inner(ctx, name, args...)
	}
	j := r.runToEnd(t)
	if startsRestored != 0 {
		t.Fatalf("Start-Process after the restore = %d with every tasklist failing — must be 0", startsRestored)
	}
	if j.State != updaterjob.StateRecoveryNeeded {
		t.Fatalf("job %s, want recovery_needed", j.State)
	}
	rc, _ := lastReceipt(j, "nt8_rerestart")
	if rc.OK || !strings.Contains(rc.Err, "could not tell whether NinjaTrader is running") {
		t.Fatalf("nt8_rerestart %+v, want a failed receipt naming the unreadable probe", rc)
	}
}

// P2-1 — the watchdog starts only after "not running" on two consecutive ticks
// at least 2 min apart (NinjaTrader's own auto-update closes it for ~33 s; the
// owner's own restart races too). Mutant "debounce removed" → RED.
func TestWatchdogConfirmsNotRunningTwoMinutesApart(t *testing.T) {
	r, calls := wdRig(t, true)
	st := &wdState{}
	r.w.watchdogTick(t.Context(), st)
	if calls.starts != 0 {
		t.Fatalf("started on the FIRST not-running sample (%d)", calls.starts)
	}
	r.clock.Advance(time.Minute)
	r.w.watchdogTick(t.Context(), st)
	if calls.starts != 0 {
		t.Fatalf("started 1 min after the first sample (%d), want ≥ 2 min", calls.starts)
	}
	// NinjaTrader seen running in between: the streak starts again
	r.set(func() { r.nt8Running = true })
	r.clock.Advance(time.Minute)
	r.w.watchdogTick(t.Context(), st)
	r.set(func() { r.nt8Running = false })
	r.clock.Advance(time.Minute)
	r.w.watchdogTick(t.Context(), st) // first sample of a NEW streak
	r.clock.Advance(time.Minute)
	r.w.watchdogTick(t.Context(), st)
	if calls.starts != 0 {
		t.Fatalf("a running sample must restart the 2-min confirmation (starts %d)", calls.starts)
	}
	r.clock.Advance(time.Minute)
	r.w.watchdogTick(t.Context(), st)
	if calls.starts != 1 {
		t.Fatalf("not running on two ticks 2 min apart: want one start, got %d", calls.starts)
	}
}

// P2-1 — never while NinjaTrader's own updater (ntau.exe) or its MSI
// (msiexec.exe) is running. Mutant "MSI skip removed" → RED.
func TestWatchdogNeverStartsWhileTheNT8InstallerRuns(t *testing.T) {
	for _, img := range []string{"msiexec.exe", "ntau.exe"} {
		t.Run(img, func(t *testing.T) {
			r, calls := wdRig(t, true)
			r.set(func() { r.installerImage = img })
			st := &wdState{}
			for i := 0; i < 6; i++ {
				r.w.watchdogTick(t.Context(), st)
				r.clock.Advance(time.Minute)
			}
			if calls.starts != 0 {
				t.Fatalf("%s running: the watchdog started NinjaTrader (%d)", img, calls.starts)
			}
			// a probe that cannot read the installer state never starts either
			r.set(func() { r.installerImage = ""; r.installerProbeErr = true })
			for i := 0; i < 4; i++ {
				r.w.watchdogTick(t.Context(), st)
				r.clock.Advance(time.Minute)
			}
			if calls.starts != 0 {
				t.Fatalf("installer probe error: the watchdog started NinjaTrader (%d)", calls.starts)
			}
			r.set(func() { r.installerProbeErr = false })
			for i := 0; i < 3; i++ {
				r.w.watchdogTick(t.Context(), st)
				r.clock.Advance(time.Minute)
			}
			if calls.starts != 1 {
				t.Fatalf("installer gone + 2 min confirmed: want one start, got %d", calls.starts)
			}
		})
	}
}

// P2-1 — the operator off-switch FILE, read every tick, gates the watchdog.
// Mutant "off-file ignored" → RED.
func TestWatchdogHonoursTheOffFile(t *testing.T) {
	r, calls := wdRig(t, true)
	writeOffFile(t, r)
	st := &wdState{}
	for i := 0; i < 5; i++ {
		r.w.watchdogTick(t.Context(), st)
		r.clock.Advance(time.Minute)
	}
	if calls.starts != 0 || calls.probes != 0 {
		t.Fatalf("off-switch file present: the watchdog started/probed NinjaTrader (%d/%d)", calls.starts, calls.probes)
	}
	// read EVERY tick: moved away (never deleted), the watchdog works again
	if err := os.Rename(offFile(r), offFile(r)+".was"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		r.w.watchdogTick(t.Context(), st)
		r.clock.Advance(time.Minute)
	}
	if calls.starts != 1 {
		t.Fatalf("off-switch file gone: want one start, got %d", calls.starts)
	}
}

// P2-1 (P3-3) — the off switch also gates the Update's own automatic starts:
// the ack wait never starts NinjaTrader with the file present.
func TestAckWaitHonoursTheOffFile(t *testing.T) {
	enableAutostart(t, true)
	r := newRig(t, withCSChanged())
	writeOffFile(t, r)
	calls := countWin(r)
	r.w.crash = func(q string) {
		if q == "boot_verified/started" {
			r.set(func() { r.nt8Running, r.addonConnected = false, false })
		}
	}
	j := r.runToEnd(t)
	if j.State == updaterjob.StateComplete {
		t.Fatal("with the off file a closed NinjaTrader cannot ack: the job must not complete")
	}
	if calls.starts != 1 {
		t.Fatalf("Start-Process calls = %d, want 1 (the restart step only)", calls.starts)
	}
}

// P2-1 (P3-3) — the off switch gates the rollback's NinjaTrader re-restart; a
// rollback that therefore cannot load the old AddOn ends recovery_needed with a
// reason that says so (never "did not come back", never a silent pass).
func TestRollbackReRestartHonoursTheOffSwitch(t *testing.T) {
	for _, how := range []string{"env", "file"} {
		t.Run(how, func(t *testing.T) {
			enableAutostart(t, how != "env")
			r := newRig(t, withCSChanged())
			if how == "file" {
				writeOffFile(t, r)
			}
			writeFile(r.t, filepath.Join(r.nt8docs, "bin", "Custom", "VL.AddOn.dll"), "old AddOn DLL\n")
			r.set(func() { r.noReconnect = true })
			calls := countWin(r)
			j := r.runToEnd(t)
			if j.State != updaterjob.StateRecoveryNeeded {
				t.Fatalf("job %s (%q), want recovery_needed", j.State, j.RecoveryReason)
			}
			if !strings.Contains(j.RecoveryReason, "auto-start is off") || !strings.Contains(j.RecoveryReason, "previous AddOn") {
				t.Fatalf("recovery reason %q must say the off switch kept the previous AddOn from loading", j.RecoveryReason)
			}
			if calls.starts != 1 || calls.closes != 1 { // the forward restart only
				t.Fatalf("off: the rollback restarted NinjaTrader (starts %d, closes %d) — want the forward restart only", calls.starts, calls.closes)
			}
			rc, _ := lastReceipt(j, "nt8_rerestart")
			if rc.OK || !strings.HasPrefix(rc.Evidence["outcome"], "skipped") {
				t.Fatalf("nt8_rerestart %+v, want a skipped (not ok) receipt", rc)
			}
			release1Readable(t, r)
			if !autoRecoverable(j) {
				t.Fatal("the old DLL is restored: an off-switch rollback clears itself once the owner opens NinjaTrader")
			}
		})
	}
}

// P3-6 — a re-restart that FAILED after the old DLL was restored leaves a hold
// the watchdog may open NinjaTrader under (its old AddOn is on disk); the job
// then clears itself on the same proof.
func TestWatchdogStartsUnderAReRestartFailedHoldWithTheOldDLLRestored(t *testing.T) {
	enableAutostart(t, true)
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
	if j.State != updaterjob.StateRecoveryNeeded || !strings.HasPrefix(j.RecoveryReason, "NT8 could not be restarted to load the old AddOn") {
		t.Fatalf("fixture: job %s (%q)", j.State, j.RecoveryReason)
	}
	r.w.runWin = inner
	r.set(func() { r.nt8Running, r.addonConnected = false, false })
	r.w.cfg.MarketOpenWithin = func(time.Time, time.Duration) bool { return true }
	calls := countWin(r)
	st := &wdState{}
	for i := 0; i < 3; i++ {
		r.w.watchdogTick(t.Context(), st)
		r.clock.Advance(time.Minute)
	}
	if calls.starts != 1 {
		t.Fatalf("the old DLL is restored: the watchdog must open NinjaTrader under this hold (starts %d)", calls.starts)
	}
	r.clock.Advance(10 * time.Second)
	r.w.tryAutoRecover(t.Context())
	if s, _ := ReadHoldFor(r.data, boxJobID); s != HoldAbsent {
		t.Fatalf("hold %s: the old AddOn acks this job's hold on the old build — the job clears itself", s)
	}
}

// P3-4 — the not-connected P0 names WHICH link is down: the AddOn's TCP link to
// the bot, or NinjaTrader's data connection. The AddOn-link variant carries the
// bot's own link-down spell id, so the bot does not push it when its
// nt8-link-down P0 already told the owner (one P0 per outage).
func TestNotConnectedAlertNamesWhichLinkIsDown(t *testing.T) {
	spell := time.Date(2026, 12, 7, 14, 50, 0, 0, time.UTC)
	for _, c := range []struct {
		name     string
		view     NT8LinkView
		wantText string
		wantID   string
	}{
		{"AddOn link down", NT8LinkView{Link: "down", FeedStatus: "Connected", LinkDownSince: spell.Format(time.RFC3339)},
			"AddOn link down", nt8watchlog.LinkDownEpisodeID(spell)},
		{"data connection down", NT8LinkView{Link: "up", FeedStatus: "ConnectionLost"},
			"DATA CONNECTION is not Connected", "wd-"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, _ := wdRig(t, true)
			r.set(func() {
				r.nt8Running = true
				r.healthNT8 = map[string]NT8LinkView{"trader-a": c.view}
			})
			st := &wdState{}
			for i := 0; i < 12; i++ {
				r.w.watchdogTick(t.Context(), st)
				r.clock.Advance(time.Minute)
			}
			evs := ledger(t, r)
			if len(evs) != 1 || evs[0].Kind != nt8watchlog.KindNotConnected {
				t.Fatalf("want one %s, got %+v", nt8watchlog.KindNotConnected, evs)
			}
			if !strings.Contains(evs[0].Text, c.wantText) || !strings.HasPrefix(evs[0].ID, c.wantID) {
				t.Fatalf("event %+v: want text with %q and id %q…", evs[0], c.wantText, c.wantID)
			}
			if c.name == "AddOn link down" && strings.Contains(evs[0].Text, "connect the Tradovate data connection") {
				t.Fatalf("an AddOn-link outage must not tell the owner to connect the data connection: %q", evs[0].Text)
			}
			// the bot-side pump: superseded by the nt8-link-down key of the SAME spell
			sup := nt8watchlog.SupersededBy(evs[0].Key())
			if c.name == "AddOn link down" && sup != nt8watchlog.BotLinkDownKind+"|"+nt8watchlog.LinkDownEpisodeID(spell) {
				t.Fatalf("SupersededBy(%q) = %q", evs[0].Key(), sup)
			}
			if c.name != "AddOn link down" && sup != "" {
				t.Fatalf("a data-connection outage is not the bot's link-down P0: SupersededBy = %q", sup)
			}
		})
	}
}

// GUIDE CONTENT LAW: the Updates guide names the round-2 rules from the code's
// own constants — the off-switch file, the installer images, the 2-minute
// confirmation, the AddOn build — and tells the owner THIS install runs on the
// old updater (no automatic start inside its own steps).
func TestGuideSaysTheRound2Rules(t *testing.T) {
	g := updatesGuide(t)
	for _, want := range []string{
		"data/" + updaterwireDir() + "/" + nt8AutostartOffFile,
		nt8InstallerImages[0], nt8InstallerImages[1],
		"two checks at least " + strconv.Itoa(int(wdConfirm/time.Minute)) + " minutes apart",
		"Today’s AddOn is " + ninjatrader.ExpectedAddonBuild,
		"530f233cf",
		"keep NinjaTrader open and watch this one install",
		"no longer compares connection numbers",
		"AddOn link down",
	} {
		if !strings.Contains(g, want) {
			t.Errorf("the Updates guide must say %q", want)
		}
	}
}

func updaterwireDir() string { return updaterwire.UpdaterDirName }
