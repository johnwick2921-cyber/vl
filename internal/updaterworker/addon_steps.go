package updaterworker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"vl/internal/addonbuild"
	"vl/internal/updaterjob"
)

// ── W-ADDON-ONE-CLICK: the AddOn build/place/restart/reconnect steps ─────────
//
// These replace the nt8_updated PARK. Nothing here deletes: the old DLL is
// MOVED to a backups dir by addonbuild.Place, and a revert MOVEs it back
// (Host.AddonRestore). Every step runs BEFORE activation, so a refusal or
// timeout ends reverted_clean (or rolled_back for the reconnect timeout, which
// already restarted NT8) — never a held system, never a silent pass.

const (
	addonTypeName = "VLTraderTCPClient" // the AddOn's public type, present in the compiled DLLs
	addonDllName  = "VL.AddOn.dll"
)

// addonDocsDir resolves VL_NT8_DOCS_DIR, else addonbuild.Detect() (the single
// NT8 Documents folder with bin/Custom, from /mnt/c/Users/*/Documents/NinjaTrader 8
// and the OneDrive-redirected nt8OneDriveGlob, /mnt/c/Users/*/OneDrive/*/NinjaTrader 8;
// none refuses naming the globs it searched; >1 refuses naming the folders).
func addonDocsDir() (string, error) {
	if v := strings.TrimSpace(os.Getenv("VL_NT8_DOCS_DIR")); v != "" {
		return v, nil
	}
	return addonbuild.Detect()
}

// winSeam is the Windows subprocess seam (dotnet.exe build, powershell.exe restart).
// It is wrapped with the m388 WSL interop-timeout retry: a transient
// "UtilAcceptVsock … accept4 failed 110" (Windows and WSL briefly fail to talk
// to each other) is retried a bounded number of times; any other failure stays
// immediate. Before a retry of a Start-Process the worker checks whether NT8 is
// already running (m388 follow-up) so it never launches a second NinjaTrader.
func (w *Worker) winSeam() nt8RunSeam {
	raw := w.runWin
	if raw == nil {
		raw = execWindows
	}
	return retryWSLInterop(raw, w.host.Sleep, w.logf, func(ctx context.Context, name string, args []string) bool {
		return w.nt8StartLanded(ctx, raw, name, args)
	})
}

// addonConfig assembles the addonbuild.Config for THIS job. WorkDir is a
// worker-made dir under /tmp — never the NT8 folder. SourceDir is the
// RELEASE's ninjascript/*.cs (the NEW AddOn sources), never the install's —
// EXCEPT for a catch-up job, which rebuilds the VERIFIED installed release's
// own ninjascript (m355: <VL_RELEASE_DIR>/<running revision>/ninjascript —
// NEVER the install tree's, which is not a proof and can be stale).
func (w *Worker) addonConfig(j updaterjob.Job) (addonbuild.Config, error) {
	docsDir, err := addonDocsDir()
	if err != nil {
		return addonbuild.Config{}, err
	}
	src := ""
	if j.Catchup {
		src, err = w.catchupAddonSource()
		if err != nil {
			return addonbuild.Config{}, err
		}
	} else {
		if j.Release == nil || j.Release.Dir == "" {
			return addonbuild.Config{}, errors.New("addon build without a verified release dir")
		}
		src = filepath.Join(j.Release.Dir, "ninjascript")
	}
	return addonbuild.Config{
		DocsDir:   docsDir,
		Exe:       addonExe(),
		DotnetExe: "dotnet.exe", // bare name — addonbuild.Build resolves it (W-UPDATER-WINPATH)
		SourceDir: src,
		WorkDir:   filepath.Join(os.TempDir(), "vl-addon-build", j.JobID),
		Run:       w.winSeam(),
	}, nil
}

// stepAddonBuild compiles the release's ninjascript/*.cs into VL.AddOn.dll. In an
// install it runs after the hold, the drain, the gate and the backup (advance): a
// build error ends reverted_clean, so nothing is installed, killed or placed and
// the hold already taken is released (stepRevertClean; a release that fails is
// recovery_needed). The page shows the compiler error. A release whose signed manifest lists no
// ninjascript/*.cs cannot be compiled from its own unproven sources: refused.
// A CATCH-UP job builds the VERIFIED installed release's own ninjascript
// (m355: <VL_RELEASE_DIR>/<running revision>/ninjascript, re-proved through its
// verdict + SSHSIG) instead — the running release's proven sources, never the
// install tree's stale copy.
func (w *Worker) stepAddonBuild(ctx context.Context, j updaterjob.Job) stepResult {
	start := w.host.Now()
	ev := map[string]string{}
	res := addonbuild.Result{}
	err := func() error {
		if j.Catchup {
			ev["catchup"] = "true"
			cfg, err := w.addonConfig(j)
			if err != nil {
				return fmt.Errorf("addon config: %w", err)
			}
			var berr error
			res, berr = addonbuild.Build(ctx, cfg)
			return berr
		}
		f, ferr := w.facts(j)
		if ferr != nil {
			return fmt.Errorf("release re-verify: %w", ferr)
		}
		if len(csFromArtifacts(f.Artifacts)) == 0 {
			return errors.New("the release lists no ninjascript/*.cs — the AddOn source cannot be proven")
		}
		cfg, err := w.addonConfig(j)
		if err != nil {
			return fmt.Errorf("addon config: %w", err)
		}
		var berr error
		res, berr = addonbuild.Build(ctx, cfg)
		return berr
	}()
	ev["dll"], ev["sha256"], ev["built_by"] = res.DllPath, res.Sha256, res.BuiltBy
	if res.Ps1Error != "" {
		ev["ps1_error"] = clipText(res.Ps1Error)
	}
	out := stepResult{receipts: []Receipt{w.receipt("addon_build", start, ev, err)}, err: err}
	if err != nil {
		out.failTo, out.reason = updaterjob.StateRevertedClean, "the AddOn build failed: "+clipText(err.Error())
		return out
	}
	out.set = func(k *updaterjob.Job) {
		if k.Addon == nil {
			k.Addon = &updaterjob.AddonState{}
		}
		k.Addon.DllPath, k.Addon.Sha256, k.Addon.BuiltBy = res.DllPath, res.Sha256, res.BuiltBy
	}
	return out
}

// addonMigrationNeeded reports whether NinjaTrader.Custom.dll (the F5-compiled
// copy) already contains the AddOn's type. That is the one-time-migration
// hazard: if it does, placing VL.AddOn.dll would make NT8 load the AddOn twice
// after the restart. The hazard is Custom.dll containing the type ALONE — on a
// first one-click install VL.AddOn.dll does not exist yet, so checking BOTH
// DLLs would miss it and the AddOn would be placed while Custom.dll still holds
// the type. If Custom.dll has the type → do NOT place.
func addonMigrationNeeded(docsDir string) (bool, error) {
	hasType := func(p string) (bool, error) {
		b, err := os.ReadFile(p)
		if err != nil {
			if os.IsNotExist(err) {
				return false, nil
			}
			return false, err
		}
		return strings.Contains(string(b), addonTypeName), nil
	}
	return hasType(filepath.Join(docsDir, "bin", "Custom", "NinjaTrader.Custom.dll"))
}

// addonMigrationBlocker is the plain, owner-facing message a refused first
// install ends with: the owner runs the one-time F5, then clicks Update again.
const addonMigrationBlocker = "One-time step: open NinjaTrader → NinjaScript Editor → press F5 once, then click Update again."

// migrateAddonSources MOVEs the release's own AddOn sources (bin/Custom/AddOns/
// VL*.cs, plus their .bak files) out into
// <docs>/vl-addon-backups/<job>/migrated-sources/, so a rebuild (or the owner's
// F5) recompiles NinjaTrader.Custom.dll WITHOUT the AddOn types. Scope is the
// AddOns folder ONLY: other VL*.cs elsewhere (e.g. Strategies/vltrader.cs, the
// legacy CSV strategy) are NOT the release's files and are left untouched.
// Nothing is deleted: the sources are only moved.
func migrateAddonSources(docsDir, jobID string) error {
	addons := filepath.Join(docsDir, "bin", "Custom", "AddOns")
	matches, _ := filepath.Glob(filepath.Join(addons, "VL*.cs*"))
	if len(matches) == 0 {
		return nil
	}
	dst := filepath.Join(docsDir, "vl-addon-backups", jobID, "migrated-sources")
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return fmt.Errorf("mkdir migrated-sources: %w", err)
	}
	for _, m := range matches {
		if err := os.Rename(m, filepath.Join(dst, filepath.Base(m))); err != nil {
			return fmt.Errorf("move %s: %w", m, err)
		}
	}
	return nil
}

// restoreMigratedSources MOVEs the migrated AddOn sources back into AddOns —
// the reverse of migrateAddonSources, used when the inline no-F5 rebuild fails
// so the old files are exactly as they were (moves only, never deletes).
func restoreMigratedSources(docsDir, jobID string) {
	src := filepath.Join(docsDir, "vl-addon-backups", jobID, "migrated-sources")
	matches, _ := filepath.Glob(filepath.Join(src, "*"))
	for _, m := range matches {
		_ = os.Rename(m, filepath.Join(docsDir, "bin", "Custom", "AddOns", filepath.Base(m)))
	}
}

// addonPlaceDeferredRunning is the error (and job reason) of a catch-up place deferred
// because NinjaTrader is running without an AddOn ack (review P2-B).
const addonPlaceDeferredRunning = "NinjaTrader is running without an AddOn ack: the AddOn place is deferred — nothing was placed (the file NinjaTrader loaded stays); the catch-up is owed again at the next check"

// stepAddonPlace MOVEs the old DLL out, copies the new one in, verifies its
// sha256. Guard: a first install whose Custom.dll still holds the AddOn type is
// refused BEFORE anything is placed — the sources are migrated out and the job
// ends reverted_clean with the one-time F5 blocker.
func (w *Worker) stepAddonPlace(ctx context.Context, j updaterjob.Job) stepResult {
	start := w.host.Now()
	ev := map[string]string{}
	// m343 guard #3: a job that has already boot-verified must never touch the
	// AddOn again (no late place/revert/catch-up overwrite).
	if j.AddonProven() {
		return stepResult{receipts: []Receipt{w.receipt("addon_place", start,
			map[string]string{"skipped": "boot_verified"}, nil)}}
	}
	// Catch-up records the pre-restart accept_seq from the live hello (there is
	// no nt8 decision to read it from).
	var preSeq uint64
	if j.Catchup {
		if m, merr := w.app.Maintenance(ctx); merr == nil && m.AddonAck != nil {
			preSeq = m.AddonAck.AcceptSeq
		}
	}
	deferred := false
	recoveryNeeded := false
	// failedBackup is the backup a FAILED addonbuild.Place already made (it moved
	// the old DLL there before the copy failed): recorded with the failure edge so
	// the revert moves the old DLL back (review P3-4).
	failedBackup := ""
	backupDir, err := func() (string, error) {
		if j.Addon == nil || j.Addon.DllPath == "" || j.Addon.Sha256 == "" {
			return "", errors.New("addon_place without a built DLL")
		}
		cfg, err := w.addonConfig(j)
		if err != nil {
			return "", fmt.Errorf("addon config: %w", err)
		}
		migrate, err := addonMigrationNeeded(cfg.DocsDir)
		if err != nil {
			return "", fmt.Errorf("one-time migration check: %w", err)
		}
		if migrate {
			ev["migration_needed"] = "true"
			// NT8 is CLOSED for this job when an install took the nt8_absent
			// drain (j.NT8.Absent), or when a catch-up was created with NT8
			// already closed (!CatchupNT8Open — a catch-up never sets j.NT8).
			nt8Closed := (j.Catchup && !j.CatchupNT8Open) || (!j.Catchup && j.NT8 != nil && j.NT8.Absent)
			if nt8Closed {
				// NT8 CLOSED (release #35, no F5): migrate + rebuild + place
				// now, in one go. The rebuild ACCEPTS the new Custom.dll only
				// when compile errors = 0 AND the public type list equals the
				// old one's minus the release's AddOn types. On failure the old
				// files are restored and the job falls back to the F5 blocker
				// as the last resort.
				{
					// The NT8-closed state was read BEFORE the build (a catch-up's
					// status read, or an install's nt8_absent drain); the owner may
					// have opened NT8 since. CTO #35: this re-check runs for BOTH
					// a catch-up and an install. NEVER rebuild
					// Custom.dll (or place the AddOn) under a running NT8 — if
					// it is running now, defer to the restart path, which stops
					// NT8 first and migrates while it is closed.
					running, rerr := newNT8Restart(w.winSeam(), addonExe(), w.host.Sleep).isRunning(ctx)
					if rerr != nil {
						return "", fmt.Errorf("NT8 running check before the Custom.dll rebuild: %w", rerr)
					}
					if running {
						ev["nt8_started_mid_catchup"] = "true"
						ev["migration_deferred"] = "true"
						deferred = true
					}
				}
				if !deferred {
					if err := migrateAddonSources(cfg.DocsDir, j.JobID); err != nil {
						return "", fmt.Errorf("one-time migration: %w", err)
					}
					creb, cerr := addonbuild.RebuildCustom(ctx, cfg)
					if cerr != nil {
						restoreMigratedSources(cfg.DocsDir, j.JobID)
						ev["custom_rebuild"] = "failed"
						ev["custom_rebuild_error"] = clipText(cerr.Error())
						return "", errors.New(addonMigrationBlocker)
					}
					cbak, perr := addonbuild.PlaceCustom(cfg, creb.DllPath, creb.Sha256, j.JobID)
					if perr != nil {
						restoreMigratedSources(cfg.DocsDir, j.JobID)
						return "", fmt.Errorf("Custom.dll place failed: %w", perr)
					}
					ev["custom_rebuild"] = "accepted"
					ev["custom_rebuild_built_by"] = creb.BuiltBy
					ev["custom_backup"] = cbak
					// fall through: place VL.AddOn.dll, the AddOn now lives
					// only there.
				}
			} else {
				// NT8 OPEN (release #35 FOLD 2): Custom.dll is loaded in memory
				// and cannot be rebuilt in place. Defer the WHOLE migration to
				// the restart step, which stops NT8, then migrates + rebuilds +
				// places while it is closed, then starts it again.
				ev["migration_deferred"] = "true"
				deferred = true
			}
		}
		if deferred {
			return "", nil
		}
		// review P2-B: a catch-up decided with NinjaTrader closed (no ack) and no
		// one-time move owed re-checks NOW whether NinjaTrader is running. Running
		// without an ack (opened since, its AddOn not linked), it has loaded — or is
		// loading — the CURRENT file: placing under it would leave a file it never
		// loaded, and a later ack from the old DLL could be taken for the new one.
		// DEFER: nothing is placed, the job ends reverted_clean, and the catch-up is
		// owed again at the next check. A failed read fails closed the same way.
		catchupClosedPlace := j.Catchup && !j.CatchupNT8Open && !migrate
		if catchupClosedPlace {
			running, rerr := newNT8Restart(w.winSeam(), addonExe(), w.host.Sleep).isRunning(ctx)
			if rerr != nil {
				ev["place_deferred"] = "the NinjaTrader running check failed"
				return "", fmt.Errorf("whether NinjaTrader is running could not be read before the place (nothing placed; the catch-up is owed again): %w", rerr)
			}
			if running {
				ev["place_deferred"] = "NinjaTrader is running without an AddOn ack"
				return "", errors.New(addonPlaceDeferredRunning)
			}
		}
		// m355 rule 3 — NEVER DOWNGRADE: a catch-up does not place a build that
		// is older than what the box runs (the ack) or loads (the placed DLL);
		// an EQUAL one is placed. Refused here means VL.AddOn.dll is not touched.
		if j.Catchup {
			if derr := w.catchupNeverDowngrade(ctx, cfg.DocsDir, w.wantAddonBuild(j)); derr != nil {
				return "", derr
			}
		}
		b, err := addonbuild.Place(cfg, j.Addon.DllPath, j.Addon.Sha256, j.JobID)
		if err != nil {
			if b != "" {
				failedBackup = b
				ev["backup_dir"] = b
			}
			return "", fmt.Errorf("addon place: %w", err)
		}
		ev["backup_dir"] = b
		// m343 verify-on-place: read back the EMBEDDED build id and refuse+revert
		// when it is not the release's expected build (the 10-21 18:31 stale
		// placement was never checked). With no prior DLL (b == "") there is
		// nothing to revert to — refuse and leave it to the owner.
		if b != "" {
			if verr := verifyAddonPlace(cfg.DocsDir, w.wantAddonBuild(j)); verr != nil {
				if rerr := w.host.AddonRestore(cfg.DocsDir, b, w.preJobBuild(j)); rerr != nil {
					// m357 C: the unverified NEW DLL must not stay live — move it
					// aside (never delete) and end recovery_needed, loudly.
					if qerr := quarantineUnverifiedAddon(cfg.DocsDir, b); qerr != nil {
						return "", fmt.Errorf("%v; the old AddOn could not be restored (%v) and the unverified DLL could not be moved aside: %w", verr, rerr, qerr)
					}
					ev["unverified_dll"] = "quarantined"
					recoveryNeeded = true
					return "", fmt.Errorf("%v; the old AddOn could not be restored (%v) — the unverified DLL was moved aside", verr, rerr)
				}
				return "", verr
			}
		}
		// final review P3-1: the NinjaTrader program version the file was placed
		// under. The placed-by-a-job rule and a past job's proof count only under the
		// SAME version (read again at that check); an unreadable version is recorded
		// as such and never counts. Never fails the step.
		if v, verr := w.readNT8Version(); verr == nil {
			ev["nt8_version"] = v
		} else {
			ev["nt8_version_error"] = clipText(verr.Error())
		}
		if catchupClosedPlace {
			// placed with NinjaTrader closed: record that closure for the new
			// bytes (a fresh running check), so the ack of the NT8 started next
			// can prove them. Never fails the step.
			w.observeNT8ClosedNow(ctx, "job "+j.JobID+" addon_place")
		}
		return b, nil
	}()
	res := stepResult{receipts: []Receipt{w.receipt("addon_place", start, ev, err)}, err: err}
	if err != nil {
		if recoveryNeeded {
			res.failTo, res.reason = updaterjob.StateRecoveryNeeded, "the AddOn place failed and the unverified DLL was moved aside: "+clipText(err.Error())
		} else {
			res.failTo, res.reason = updaterjob.StateRevertedClean, "the AddOn place failed: "+clipText(err.Error())
		}
		if failedBackup != "" {
			res.failSet = func(k *updaterjob.Job) {
				if k.Addon == nil {
					k.Addon = &updaterjob.AddonState{}
				}
				k.Addon.BackupDir = failedBackup
			}
		}
		return res
	}
	res.set = func(k *updaterjob.Job) {
		if k.Addon == nil {
			k.Addon = &updaterjob.AddonState{}
		}
		k.Addon.BackupDir = backupDir
		k.Addon.MigrationPending = deferred
		// The reconnect proof starts from the connection BEFORE the restart.
		if k.NT8 != nil {
			k.Addon.OldAcceptSeq = k.NT8.AckAcceptSeq
		} else if j.Catchup {
			k.Addon.OldAcceptSeq = preSeq
		}
	}
	return res
}

// flatSIMGate is guard #1: never restart NT8 unless every bound account is
// flat (positions=0, working=0) and SIM-tradeable. It reads the SAME gate one
// more time, immediately before the restart. FLAT = addon_census (positions=0
// AND working=0 on EVERY account, live included) + ledger_exposure clear.
// SIM = sim_accounts (every bound account passes IsAccountTradeable). A leg
// that is missing, or fails, is a refusal — never a silent restart.
func (w *Worker) flatSIMGate(ctx context.Context, j updaterjob.Job) error {
	g, err := w.app.InstallationGate(ctx)
	if err != nil {
		return fmt.Errorf("installation-gate: %w", err)
	}
	want := map[string]bool{
		"addon_census":    false,
		"ledger_exposure": false,
		"sim_accounts":    false,
	}
	for _, leg := range g.Legs {
		if _, ok := want[leg.Name]; !ok {
			continue
		}
		want[leg.Name] = true
		if !leg.Pass {
			return fmt.Errorf("flat+SIM gate: %s: %s", leg.Name, leg.Detail)
		}
	}
	for name, seen := range want {
		if !seen {
			return fmt.Errorf("flat+SIM gate: the %s leg did not run — never restart NT8 without it", name)
		}
	}
	return nil
}

// migrateRebuildPlaceWhileClosed (release #35 FOLD 2) runs the deferred
// migration while NT8 is CLOSED: migrate the AddOn sources out, rebuild
// NinjaTrader.Custom.dll, place it, then place VL.AddOn.dll. It is ONLY called
// from stepNT8Restart after the stop and before the start. On any failure it
// restores every move (sources, Custom.dll, VL.AddOn.dll) so NT8 can be started
// on the OLD files — moves only, never deletes.
func (w *Worker) migrateRebuildPlaceWhileClosed(ctx context.Context, j updaterjob.Job, ev map[string]string) error {
	cfg, err := w.addonConfig(j)
	if err != nil {
		return err
	}
	docs := cfg.DocsDir
	customDir := filepath.Join(docs, "bin", "Custom")
	backupRoot := filepath.Join(docs, "vl-addon-backups", j.JobID)

	// restoreAll moves every artifact back (reverse order), best-effort.
	restoreAll := func() {
		customBackup := filepath.Join(backupRoot, "custom-rebuild", "NinjaTrader.Custom.dll")
		if isRegularFile(customBackup) {
			_ = os.Rename(customBackup, filepath.Join(customDir, "NinjaTrader.Custom.dll"))
		}
		restoreAddonBackup(backupRoot, filepath.Join(customDir, addonDllName))
		if matches, _ := filepath.Glob(filepath.Join(backupRoot, "migrated-sources", "*")); len(matches) > 0 {
			for _, m := range matches {
				_ = os.Rename(m, filepath.Join(customDir, "AddOns", filepath.Base(m)))
			}
		}
	}

	// 1. Migrate the sources out.
	if err := migrateAddonSources(docs, j.JobID); err != nil {
		return err
	}

	// 2. Rebuild Custom.dll (no moves; the old DLL is only read for the diff).
	creb, cerr := addonbuild.RebuildCustom(ctx, cfg)
	if cerr != nil {
		restoreAll()
		ev["custom_rebuild"] = "failed"
		ev["custom_rebuild_error"] = clipText(cerr.Error())
		return fmt.Errorf("Custom.dll rebuild failed: %w", cerr)
	}

	// 3. Place Custom.dll (moves the old to a backup, copies the new in).
	cbak, perr := addonbuild.PlaceCustom(cfg, creb.DllPath, creb.Sha256, j.JobID)
	if perr != nil {
		restoreAll()
		return fmt.Errorf("Custom.dll place failed: %w", perr)
	}
	ev["custom_rebuild"] = "accepted"
	ev["custom_rebuild_built_by"] = creb.BuiltBy
	ev["custom_backup"] = cbak

	// 4. Place VL.AddOn.dll (moves the old to a backup, copies the new in).
	destAddon := filepath.Join(customDir, addonDllName)
	hadOldAddon := isRegularFile(destAddon)
	if j.Addon == nil || j.Addon.DllPath == "" || j.Addon.Sha256 == "" {
		restoreAll()
		return errors.New("migration place without a built AddOn DLL")
	}
	// m355 rule 3 — NEVER DOWNGRADE, also on the deferred-migration place path.
	if j.Catchup {
		if derr := w.catchupNeverDowngrade(ctx, docs, w.wantAddonBuild(j)); derr != nil {
			restoreAll()
			return derr
		}
	}
	abak, perr2 := addonbuild.Place(cfg, j.Addon.DllPath, j.Addon.Sha256, j.JobID)
	if perr2 != nil {
		// addonbuild.Place may have moved the old AddOn to the deterministic
		// backup before failing: restore it — never renamed over a file in
		// place (final review P3-3: a refusal that moved nothing, or a file that
		// appeared during the place, is MOVED aside first). If there was no old
		// AddOn, the failed new copy must be MOVED aside (never deleted) so a
		// rollback does not double-load it.
		addonBackup := filepath.Join(backupRoot, addonDllName)
		switch {
		case isRegularFile(addonBackup):
			restoreAddonBackup(backupRoot, destAddon)
		case !hadOldAddon:
			rejected := filepath.Join(backupRoot, "rejected-addon")
			if err := os.MkdirAll(rejected, 0o755); err == nil {
				_ = os.Rename(destAddon, filepath.Join(rejected, addonDllName))
			}
		}
		restoreAll()
		return fmt.Errorf("AddOn place failed: %w", perr2)
	}
	ev["backup_dir"] = abak
	return nil
}

// restoreAddonBackup moves the job's AddOn backup (<backupRoot>/VL.AddOn.dll) back to
// dest, best-effort, NEVER renaming over a file (final review P3-3, as AddonRestore):
// a file at dest — one a refused place left where it was, or one that appeared — is
// first MOVED aside into backupRoot under a name no earlier move holds; when it cannot
// be moved aside, the backup stays where it is and dest is left untouched.
func restoreAddonBackup(backupRoot, dest string) {
	backup := filepath.Join(backupRoot, addonDllName)
	if !isRegularFile(backup) {
		return
	}
	if _, err := os.Lstat(dest); err == nil {
		aside := ""
		for n := 1; n < 1000; n++ {
			name := addonDllName + ".displaced"
			if n > 1 {
				name += "." + strconv.Itoa(n)
			}
			if _, lerr := os.Lstat(filepath.Join(backupRoot, name)); errors.Is(lerr, os.ErrNotExist) {
				aside = filepath.Join(backupRoot, name)
				break
			}
		}
		if aside == "" || os.Rename(dest, aside) != nil {
			return
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return
	}
	_ = os.Rename(backup, dest)
}

// isRegularFile reports whether p is an existing regular file.
func isRegularFile(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.Mode().IsRegular()
}

// stepNT8Restart stops and starts NT8 through powershell.exe, ONLY after the
// flat+SIM gate passes. NT8 was running when the drain did not take the
// nt8_absent path. CloseMainWindow is given up to nt8CloseWait to close NT8
// gracefully; while it is still running the flat+SIM gate is re-read RIGHT
// before Stop-Process (TOCTOU — a fill or a new position can land during the
// wait). If the re-check fails, NT8 is NOT force-stopped: it is left running
// and the job ends reverted_clean. If NT8 exits on its own, there is no
// re-check and no force — it closed itself, and nothing can trade while closed.

// nt8PollRunning polls r.isRunning for `want` until deadline. A transient probe
// error (tasklist exit 1, WSL interop hiccup, vsock accept failure) is RETRIED
// until the deadline — one hiccup must not abort a bounded wait (m246). It
// returns confirmed=true when the state matched `want` before the deadline;
// otherwise lastErr is the most recent probe error (nil when the deadline simply
// passed with the state never matching).
func (w *Worker) nt8PollRunning(ctx context.Context, r nt8Restart, want bool, deadline time.Time) (bool, error) {
	var lastErr error
	for {
		running, err := r.isRunning(ctx)
		if err != nil {
			lastErr = err
		} else if running == want {
			return true, nil
		}
		if !w.host.Now().Before(deadline) {
			return false, lastErr
		}
		if err := w.host.Sleep(ctx, nt8RestartPoll); err != nil {
			return false, err
		}
	}
}

// startAndVerifyNT8 starts NinjaTrader and proves it is actually running with a
// bounded process check. Start-Process succeeding proves only "process
// started", never "AddOn ready" — the AddOn-ready proof (build id + a new
// accept_seq) stays in stepAddonReconnect. The wait is recorded in ev.
func (w *Worker) startAndVerifyNT8(ctx context.Context, r nt8Restart, ev map[string]string) error {
	if err := r.start(ctx); err != nil {
		return err
	}
	startStart := w.host.Now()
	startDeadline := startStart.Add(nt8StartWait)
	confirmed, lastErr := w.nt8PollRunning(ctx, r, true, startDeadline)
	if lastErr != nil {
		ev["nt8_start_probe_error"] = clipText(lastErr.Error())
		return fmt.Errorf("the NinjaTrader liveness probe kept failing after the start: %w", lastErr)
	}
	if !confirmed {
		ev["nt8_start_wait"] = "timeout_not_running"
		return fmt.Errorf("NinjaTrader did not come up within %s of the start", nt8StartWait)
	}
	ev["nt8_start_wait_ms"] = strconv.FormatInt(w.host.Now().Sub(startStart).Milliseconds(), 10)
	return nil
}

func (w *Worker) stepNT8Restart(ctx context.Context, j updaterjob.Job) stepResult {
	start := w.host.Now()
	ev := map[string]string{}
	// nt8Down is set once NinjaTrader has been stopped and a start attempt
	// (or its liveness verification) leaves it down (or liveness unproven):
	// the new DLL is already placed, so a plain reverted_clean — which releases
	// the hold and declares the old build "still running normally" — would be
	// FALSE. Those failures end recovery_needed (the hold stays, the honest
	// reason is named) instead.
	nt8Down := false
	err := func() error {
		if err := w.flatSIMGate(ctx, j); err != nil {
			return err
		}
		ev["flat_sim"] = "pass"
		r := newNT8Restart(w.winSeam(), addonExe(), w.host.Sleep)
		if err := r.signalClose(ctx); err != nil {
			return err
		}
		// m246: the point of no return — the updater is now stopping NT8. Record
		// it on the job so the revert path brings NinjaTrader back up (restoring
		// the old AddOn alone leaves NT8 closed, the owner's #43 Update failure).
		if _, uerr := w.update(j.JobID, j.State, j.Phase, func(k *updaterjob.Job) error {
			if k.Addon == nil {
				k.Addon = &updaterjob.AddonState{}
			}
			k.Addon.StoppedNT8 = true
			return nil
		}); uerr != nil {
			return fmt.Errorf("the NT8 stop could not be recorded on the job: %w", uerr)
		}
		// Poll IsRunning every 2 s up to nt8CloseWait. If NT8 exited on its own,
		// no re-check and no force. A transient tasklist error is retried; when
		// the deadline passes without a confirmed exit, NT8 is force-stopped.
		exited, closeProbeErr := w.nt8PollRunning(ctx, r, false, w.host.Now().Add(nt8CloseWait))
		if closeProbeErr != nil {
			ev["nt8_close_probe_error"] = clipText(closeProbeErr.Error())
		}
		if !exited {
			// NT8 is STILL running (a dialog, a hang). The AddOn is still
			// connected, so the census is valid — re-check the gate right before
			// the force stop. A failed re-check leaves NT8 RUNNING, never killed.
			if err := w.flatSIMGate(ctx, j); err != nil {
				ev["flat_sim_recheck"] = "fail"
				return fmt.Errorf("NinjaTrader did not close and the flat+SIM re-check failed — nothing was stopped: %w", err)
			}
			ev["flat_sim_recheck"] = "pass"
			if err := r.forceStop(ctx); err != nil {
				return err
			}
		}
		// W-UPDATER-WINPATH (d): wait until the old NinjaTrader.exe has FULLY
		// exited before starting the new one. The owner saw "Unable to start ATI
		// server component … socket forbidden" when NT8 restarted before the old
		// process released the port. Poll IsRunning, bounded; record the wait.
		exitStart := w.host.Now()
		exitDeadline := exitStart.Add(nt8ExitWait)
		exited, lastErr := w.nt8PollRunning(ctx, r, false, exitDeadline)
		if !exited {
			// The OLD process is still running (or liveness never confirmed)
			// while the NEW DLL is already on disk — a mixed state, not a clean
			// one. recovery_needed (hold kept) until the human resolves it.
			ev["nt8_exit_wait"] = "timeout_still_running"
			nt8Down = true
			if lastErr != nil {
				ev["nt8_exit_probe_error"] = clipText(lastErr.Error())
				return fmt.Errorf("NinjaTrader did not confirm a full exit within %s of the stop (the liveness probe kept failing: %w)", nt8ExitWait, lastErr)
			}
			return fmt.Errorf("NinjaTrader did not fully exit within %s of the stop — not starting a second instance", nt8ExitWait)
		}
		ev["nt8_exit_wait_ms"] = strconv.FormatInt(w.host.Now().Sub(exitStart).Milliseconds(), 10)
		// FOLD 2: a deferred migration (NT8 was open and Custom.dll still held
		// the AddOn type) runs while NT8 is closed — right after the stop and
		// before the start. A failure here must NEVER leave NT8 closed: restore
		// the old files and start NT8 on them, then fail to reverted_clean.
		if j.Addon != nil && j.Addon.MigrationPending {
			if merr := w.migrateRebuildPlaceWhileClosed(ctx, j, ev); merr != nil {
				if serr := w.startAndVerifyNT8(ctx, r, ev); serr != nil {
					nt8Down = true
					return fmt.Errorf("the Custom.dll migration failed (%v) and NT8 could not be restarted: %w", merr, serr)
				}
				ev["nt8_restarted_after_migration_failure"] = "true"
				return fmt.Errorf("the Custom.dll migration failed and NT8 was restarted on the old files: %w", merr)
			}
			ev["migration"] = "rebuilt"
		}
		// review P2-B: NinjaTrader is fully exited and the placed file is final:
		// record that closure for its bytes, so the reconnect's ack (from the NT8
		// started next) can prove them. Never fails the step.
		w.observeNT8ClosedNow(ctx, "job "+j.JobID+" nt8_restart")
		if err := w.startAndVerifyNT8(ctx, r, ev); err != nil {
			nt8Down = true
			return err
		}
		return nil
	}()
	res := stepResult{receipts: []Receipt{w.receipt("nt8_restart", start, ev, err)}, err: err}
	if err != nil {
		if nt8Down {
			// The AddOn DLL is already placed and NinjaTrader is down (or its
			// liveness is unproven): never declare reverted_clean (which
			// releases the hold and claims the old build is still running).
			// recovery_needed keeps the hold and names the honest reason —
			// a human opens NinjaTrader before anything else. (Auto-rollback
			// from nt8_restarted would need a state-machine edge and a
			// "NT8 down" rollback signal; kept out of this minimal fix.)
			res.failTo, res.reason = updaterjob.StateRecoveryNeeded, "the NT8 restart left NinjaTrader down: "+clipText(err.Error())
		} else {
			res.failTo, res.reason = updaterjob.StateRevertedClean, "the NT8 restart failed: "+clipText(err.Error())
		}
		return res
	}
	res.set = func(k *updaterjob.Job) {
		if k.Addon == nil {
			k.Addon = &updaterjob.AddonState{}
		}
		k.Addon.Restarted = true
	}
	return res
}

// stepAddonReconnect waits for the AddOn to reconnect with a NEW accept_seq and
// the manifest's build_id (guard #3, bounded at nt8ReconnectWait). A timeout is
// never a silent pass: it fails to rolling_back, which restores the old DLL.
// When NT8 was closed at press time (no restart), there is nothing to wait for.
func (w *Worker) stepAddonReconnect(ctx context.Context, j updaterjob.Job) stepResult {
	start := w.host.Now()
	ev := map[string]string{}
	if j.Addon == nil || !j.Addon.Restarted {
		// NT8 was closed at press time: the DLL is placed and will load at the
		// next NT8 start. Nothing to wait for, and nothing is owed.
		return stepResult{receipts: []Receipt{w.receipt("addon_reconnect", start,
			map[string]string{"skipped": "nt8 not restarted", "note": "NT8 closed — the new AddOn loads the next time NinjaTrader starts"}, nil)}}
	}
	wantBuild := ""
	if j.Catchup {
		// Catch-up rebuilds the VERIFIED installed release's AddOn (m355): the
		// reconnect must prove the persisted expected build — never
		// oldInstallBuildID() (the nt8 decision never ran).
		if j.Addon != nil {
			wantBuild = j.Addon.ExpectedBuild
		}
	} else if j.NT8 != nil {
		wantBuild = j.NT8.ManifestBuildID
	}
	oldSeq := j.Addon.OldAcceptSeq
	var acked *AckView   // the ack that proved the reconnect
	var readAt time.Time // when it was read (the updater's clock, before the read)
	// fix/nt8-autostart-1205: NinjaTrader closed (crashed) while we wait for its
	// ack is started ONCE, and the wait goes on instead of failing on "no ack".
	aw := w.newAckWait(j.JobID, "addon_reconnect", ev)
	err := func() error {
		deadline := w.host.Now().Add(nt8ReconnectWait)
		for {
			readAt = w.host.Now() // BEFORE the read (noteAddonAck's receipt time errs early)
			m, merr := w.app.Maintenance(ctx)
			if merr != nil {
				return fmt.Errorf("maintenance read: %w", merr)
			}
			if a := m.AddonAck; a != nil {
				ev["acked_build_id"], ev["acked_accept_seq"] = a.BuildID, strconv.FormatUint(a.AcceptSeq, 10)
				if a.AcceptSeq > oldSeq && wantBuild != "" && a.BuildID == wantBuild {
					acked = a
					return nil
				}
			}
			if aw.check(ctx) {
				if d := w.host.Now().Add(nt8ReconnectWait); d.After(deadline) {
					deadline = d
				}
			}
			if !w.host.Now().Before(deadline) {
				return fmt.Errorf("the AddOn did not reconnect with build %q (new accept_seq) within %s", wantBuild, nt8ReconnectWait)
			}
			if err := w.host.Sleep(ctx, w.cfg.Budgets.Poll); err != nil {
				return err
			}
		}
	}()
	res := stepResult{receipts: []Receipt{w.receipt("addon_reconnect", start, ev, err)}, err: err}
	if err != nil {
		res.failTo, res.reason = updaterjob.StateRollingBack, "the AddOn reconnect timed out: "+clipText(err.Error())
		return res
	}
	// The reconnect acked the expected build on a NEW connection: offer that ack as
	// proof for the placed file (recorded only when the file embeds that build and
	// the ack was received after NinjaTrader was seen closed with these bytes — the
	// restart step records that moment right before it starts NinjaTrader).
	w.noteAddonAck(acked, readAt, "job "+j.JobID+" addon_reconnect")
	return res
}

// rollbackAddonDown is the plain reason a rollback ends recovery_needed when
// NT8 did not come back on the OLD AddOn after the rollback's second restart.
const rollbackAddonDown = "NinjaTrader did not come back after the rollback — open NinjaTrader and check it is logged in"

// verifyRollbackAddon (F2, release #34) proves, after the rollback's second
// restart, that the AddOn came back on the OLD install's AddOn build. It is
// bounded at nt8ReconnectWait (the same 5 minutes as the forward reconnect). A
// timeout is never a silent pass: the caller ends recovery_needed — never
// rolled_back + "trading normal" while the AddOn is down.
//
// fix/nt8-autostart-1205 round 2 (P1-1): the proof NO LONGER compares accept_seq
// numbers. j.Addon.OldAcceptSeq was read from the PRE-update bot process, and the
// rollback killed and relaunched the bot — whose accept_seq counter starts at 0
// again (provider/ninjatrader/maintenance_wire.go). On 2026-12-05 the old AddOn
// came back to the relaunched bot as accept_seq 1, the pre-update connection
// had been 1, and `1 > 1` ended recovery_needed for ever. The proof is now
// rollbackAckProof: THIS job's held ack, on the old build, received AFTER the
// rollback's NinjaTrader restart began (restartedAt), with /api/health serving
// the pre-update build.
func (w *Worker) verifyRollbackAddon(ctx context.Context, j updaterjob.Job, restartedAt time.Time) error {
	return w.verifyRollbackAddonEv(ctx, j, map[string]string{}, restartedAt)
}

// rollbackOldBuild is the OLD install's AddOn build: what the AddOn actually
// acked at the park, else the build the old install's own ninjascript declares.
func rollbackOldBuild(j updaterjob.Job) string {
	if j.NT8 == nil {
		return ""
	}
	if j.NT8.AckedBuildID != "" {
		return j.NT8.AckedBuildID
	}
	return j.NT8.OldInstallBuildID
}

// rollbackAckProof is "" when ack proves the OLD AddOn is back for this job:
// it acks THIS job's hold (ackFor: held, this job id, fresh), it runs the old
// build (an empty oldBuild — a job without the NT8 facts — accepts any build, as
// before), and it was received after restartedAt (its monotonic age is no older
// than the time since the restart began — the same one-clock rule boot_verify
// uses against WatchSince). Never an accept_seq comparison: the counter is per
// bot process and the rollback restarts the bot.
func rollbackAckProof(a *AckView, jobID, oldBuild string, restartedAt, now time.Time) string {
	if b := ackFor(a, jobID); b != "" {
		return b
	}
	if oldBuild != "" && a.BuildID != oldBuild {
		return fmt.Sprintf("addon_ack: the AddOn runs build %q, want the previous build %q", a.BuildID, oldBuild)
	}
	if restartedAt.IsZero() {
		return "addon_ack: no NinjaTrader restart time on file to prove the ack against"
	}
	if since := now.Sub(restartedAt); time.Duration(a.AgeMs)*time.Millisecond > since {
		return fmt.Sprintf("addon_ack: received %d ms ago — before the rollback's NinjaTrader restart began (%s ago)", a.AgeMs, since.Truncate(time.Millisecond))
	}
	return ""
}

// verifyRollbackAddonEv is verifyRollbackAddon recording into ev (the rollback's
// receipt): fix/nt8-autostart-1205 starts a NinjaTrader that is NOT running
// once inside this wait and extends it, instead of ending recovery_needed.
func (w *Worker) verifyRollbackAddonEv(ctx context.Context, j updaterjob.Job, ev map[string]string, restartedAt time.Time) error {
	oldBuild := rollbackOldBuild(j)
	preSHA := ""
	if j.Install != nil {
		preSHA = j.Install.SHA
	}
	deadline := w.host.Now().Add(nt8ReconnectWait)
	aw := w.newAckWait(j.JobID, "addon_rollback_reconnect", ev)
	for {
		m, merr := w.app.Maintenance(ctx)
		if merr != nil {
			return fmt.Errorf("maintenance read: %w", merr)
		}
		why := rollbackAckProof(m.AddonAck, j.JobID, oldBuild, restartedAt, w.host.Now())
		if why == "" && preSHA != "" {
			if h, herr := w.app.Health(ctx); herr != nil || !revisionsAgree(h, preSHA) {
				why = fmt.Sprintf("health serves %q, not the pre-update %s", h, preSHA)
			}
		}
		if why == "" {
			a := m.AddonAck
			ev["acked_build_id"], ev["acked_age_ms"] = a.BuildID, strconv.FormatInt(a.AgeMs, 10)
			ev["acked_accept_seq"] = strconv.FormatUint(a.AcceptSeq, 10) + " (informational: per bot process, never compared)"
			return nil
		}
		ev["last_wait"] = clipText(why)
		if aw.check(ctx) {
			if d := w.host.Now().Add(nt8ReconnectWait); d.After(deadline) {
				deadline = d
			}
		}
		if !w.host.Now().Before(deadline) {
			return errors.New(rollbackAddonDown)
		}
		if err := w.host.Sleep(ctx, w.cfg.Budgets.Poll); err != nil {
			return err
		}
	}
}

