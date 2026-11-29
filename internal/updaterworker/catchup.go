package updaterworker

import (
	"context"
	"fmt"
	"strconv"

	"vl/internal/updaterjob"
)

// ── feat/addon-catchup ──────────────────────────────────────────────────────
//
// The owner's "why do I have to copy to NinjaTrader again": when the worker
// starts idle, and after a job that is not a catch-up, did not end
// recovery_needed and did not swap the worker, it reads the AddOn build NT8 is
// ACTUALLY running (the current connection's maintenance ack) and the VERIFIED
// installed release's AddOn build (m355: the signed manifest's addon.build_id of
// <VL_RELEASE_DIR>/<running revision> — never oldInstallBuildID()).
//
//   - Ack there ("NT8 open"): the same build → nothing is owed; a release build older than
//     a VALID running build id, or one that cannot be ranked against it → held
//     (an empty or "n/a" ack is not ranked: it goes on as if no build ran); else, when the box is flat + SIM, the AddOn is rebuilt from
//     that verified release's own ninjascript and placed, NT8 is restarted and
//     the reconnect is proven.
//   - No ack (NT8 closed, OR its AddOn not linked yet): there is no running build
//     to compare, so the PLACED bin\Custom\VL.AddOn.dll (what the next NT8 start
//     loads) is read instead (owner order 2026-11-28: the Update must not need NT8
//     open). Nothing is owed — no job, no build, no place, one log line naming both
//     ids and the proof — only when that file is PROVEN to be the verified
//     release's build (placedAddonProven, addon_proof.go): it embeds exactly that
//     build id, it is a PE file with a CLR header, its sha256 matches a proof (an
//     AddOn ack with that build RECEIVED AFTER the updater saw NinjaTrader closed
//     with those exact bytes placed, or a completed past job placed them and
//     proved the reconnect), no one-time move is owed, and NinjaTrader is not
//     running. Also not owed (review P3-1), when every check but the proof passed
//     and the placed bytes are exactly what a COMPLETE job verified and placed for
//     the same build: logged "placed by job X, not yet seen loaded" — NOT a proof.
//     Otherwise (no folder, no file, an unreadable or id-less file, another id,
//     not a .NET DLL, no proof, a move owed, NinjaTrader running without an ack,
//     any read error) a catch-up is owed as before: build + place only, and the
//     new DLL loads at the next NT8 start. Its place re-checks NinjaTrader and
//     defers (nothing placed, reverted_clean, owed again) when it is running
//     without an ack (review P2-B). A build older than the placed DLL, or not
//     rankable against it, is refused at the place step (catchupNeverDowngrade).
//
// Every ack this check reads is also offered as proof (noteAddonAck): when the
// placed file embeds the acked build, is a PE file with a CLR header, and the
// latest observed closure (addon-nt8-closed.jsonl) at or before the ack's receipt
// names its sha256, that sha256 is recorded in <data>/updater/addon-proof.jsonl.
// With no ack and NinjaTrader closed, the check records such a closure for the
// placed bytes (placedAddonProven → observeNT8Closed).
//
// The catch-up runs as its own durable job (StateCatchup → addon_built →
// addon_placed → [nt8_restarted →] addon_reconnected → complete) so it gets
// the same self-recovery as a one-click install: a build/place/restart failure
// reverts clean (the old DLL is restored), a reconnect timeout rolls back.

// catchupDecision is the one read of "is a catch-up owed" (m355): the running
// AddOn build vs the verified installed release's manifest build.
type catchupDecision struct {
	needed  bool
	nt8Open bool
	facts   ReleaseFacts // the verified artifact's facts (its signed manifest build)
	running string       // the running AddOn's ack build ("" when NT8 is closed)
}

// catchupStatus reports whether a catch-up is owed. With an ack (nt8Open) it is
// owed when the verified installed-release artifact names a build the running
// AddOn does not run; it is not when that build is already running, and is held
// (with a log) when the ack names a valid build id and that build is older than it
// or cannot be ranked against it (m355 never-downgrade; an empty or "n/a" ack is
// not ranked here, only at the place step), or the box is not flat+SIM.
// Without an ack it is NOT owed only when the placed DLL is proven to be that
// build (placedAddonProven, logged with both ids and the proof); any other placed
// state owes it, as before (logged with the reason). An unavailable artifact or
// one without a build id is held (with a log) either way.
func (w *Worker) catchupStatus(ctx context.Context) (catchupDecision, error) {
	var d catchupDecision
	readAt := w.host.Now() // BEFORE the read: an ack's receipt time = readAt − its age errs early
	m, merr := w.app.Maintenance(ctx)
	if merr != nil {
		return d, fmt.Errorf("maintenance read: %w", merr)
	}
	if m.AddonAck != nil {
		d.nt8Open = true
		d.running = m.AddonAck.BuildID
		w.noteAddonAck(m.AddonAck, readAt, "catch-up check")
	}
	facts, ferr := w.catchupAddonFacts()
	if ferr != nil {
		// m355 rule 1: no verified installed-release artifact → SKIP the AddOn
		// step. InstallDir/ninjascript is never a fallback.
		w.logf("updater: catch-up held — no verified installed-release artifact: %v", ferr)
		return d, nil
	}
	d.facts = facts
	want := facts.AddonBuildID
	if !validBuildID(want) {
		w.logf("updater: catch-up held — the verified release names no addon build_id")
		return d, nil
	}
	if d.nt8Open {
		if d.running == want {
			return d, nil // already current — nothing to place
		}
		if validBuildID(d.running) {
			// m355 rule 3 — NEVER DOWNGRADE, checked here so the job is not
			// even started for an older (or unrankable) build.
			if cmp, ok := compareBuildID(want, d.running); !ok || cmp < 0 {
				w.logf("updater: catch-up held — never downgrade: the verified release build %q is not newer than the running %q", want, d.running)
				return d, nil
			}
		}
		// NT8 is OPEN and the build differs (a strict upgrade): the catch-up
		// restarts NT8, which is only owed when the box is flat + SIM — never
		// force NT8 down while a position is live.
		if err := w.flatSIMGate(ctx, updaterjob.Job{}); err != nil {
			w.logf("updater: catch-up held — the box is not flat+SIM: %v", err)
			return d, nil
		}
	} else {
		// No ack: the placed file is the only build on the box to compare. The SAME
		// build, PROVEN (an ack after NT8 was seen closed with these bytes, or a
		// job that placed them and saw the reconnect) → nothing to rebuild (owner order 2026-11-28; review
		// P1-1: an id string alone is not proof). With an ack this is never read:
		// NT8 may run an older build in memory than the one placed.
		placed, proof, ok, why, onlyProofMissing := w.placedAddonProven(ctx, want, "catch-up check")
		if ok {
			w.logf("updater: catch-up not owed — no AddOn ack (NinjaTrader closed) and the placed AddOn embeds build %q, the verified release's addon.build_id is %q (%s, sha256 %s, proven: %s): nothing to rebuild or re-place", placed.BuildID, want, placed.Path, placed.Sha256, proof)
			return d, nil
		}
		// review P3-1: every check passed but the proof, and the placed bytes are
		// exactly what a COMPLETE job verified and placed for this same build →
		// rebuilding would place the same release again at every start. Not owed —
		// and NOT a proof (the install's NT8-closed skip still needs one).
		if onlyProofMissing {
			by, jerr := w.jobPlacedUnproven(placed, want)
			if jerr != nil {
				w.logf("updater: catch-up owed — the job files could not be read for the placed-by-a-job check: %v", jerr)
			} else if by != "" {
				w.logf("updater: catch-up not owed — no AddOn ack (NinjaTrader closed) and the placed AddOn (%s, build %q, sha256 %s) is exactly what complete job %s verified and placed for the verified release's build %q: placed by job %s, not yet seen loaded (not a proof)", placed.Path, placed.BuildID, placed.Sha256, by, want, by)
				return d, nil
			}
		}
		w.logf("updater: catch-up owed — no AddOn ack, and the placed AddOn is not the verified release's proven build %q: %s", want, why)
	}
	d.needed = true
	return d, nil
}

// maybeStartCatchup starts a catch-up job when one is owed and the worker is
// idle. It returns true when it created a job (the runner will drive it).
func (w *Worker) maybeStartCatchup(ctx context.Context) (bool, error) {
	w.mu.Lock()
	idle := w.active == "" && w.stopped == ""
	w.mu.Unlock()
	if !idle {
		return false, nil
	}
	d, err := w.catchupStatus(ctx)
	if err != nil {
		return false, err
	}
	if !d.needed {
		return false, nil
	}
	// Re-check idle under the mutex: an install may have landed meanwhile.
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.active != "" || w.stopped != "" {
		return false, nil
	}
	jobID := "catchup-" + strconv.FormatInt(w.host.Now().UnixNano(), 36)
	j, err := updaterjob.NewCatchup(jobID, w.host.Now())
	if err != nil {
		return false, err
	}
	j.CatchupNT8Open = d.nt8Open
	// m355 rule 2: the expected build is the VERIFIED artifact's signed-manifest
	// build, persisted so verify-on-place and the reconnect compare the SAME
	// value the catch-up was decided against — never oldInstallBuildID().
	// m357 D: also record the pre-job running build, so a legacy backup (no
	// meta sidecar) can only be accepted when it embeds that build.
	j.Addon = &updaterjob.AddonState{ExpectedBuild: d.facts.AddonBuildID, PreJobBuild: d.running}
	if !d.nt8Open {
		// Release #35: a catch-up that saw NT8 closed must carry the same
		// NT8-closed state an install does, so stepAddonPlace runs the no-F5
		// migration (migrate + RebuildCustom + PlaceCustom) INLINE while NT8
		// is closed instead of deferring it to a restart that will never run.
		j.NT8 = &updaterjob.NT8Decision{Decision: updaterjob.NT8Updated, Absent: true}
	}
	if err := updaterjob.Write(w.dataDir(), j); err != nil {
		return false, fmt.Errorf("write catch-up job: %w", err)
	}
	w.active = jobID
	w.signal()
	w.logf("updater: catch-up %s: the running AddOn differs from the verified release — rebuilding (%s)", jobID, map[bool]string{true: "NT8 open", false: "NT8 closed"}[d.nt8Open])
	return true, nil
}
