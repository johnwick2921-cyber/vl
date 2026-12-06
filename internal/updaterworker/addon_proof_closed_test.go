package updaterworker

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"vl/internal/updaterjob"
)

// ── fix/addon-builder-nt8-819-1125 review round 3 (P2-B, P3-1, P3-2, P3-5) ──
//
// P2-B: a proof could be recorded for bytes NinjaTrader never loaded. With NinjaTrader
// running but its AddOn not linked, the catch-up placed new bytes with no NT8 stop; a
// later ack from the DLL NinjaTrader had ALREADY loaded (same build id) then recorded
// the NEW file's sha256 as "loaded". Two rules close it:
//
//   - an ack proves the placed bytes only when the updater SAW NinjaTrader closed while
//     the placed file held exactly those bytes, and the ack was received AFTER that
//     moment (so it comes from an NT8 process that started after it — the one that
//     loads the file as it was). The observed closures are recorded per sha256 in
//     <data>/updater/addon-nt8-closed.jsonl; the latest one for the path at or before
//     the ack must name the placed sha256;
//   - the catch-up's place, with no one-time move owed, re-checks whether NinjaTrader
//     is running and DEFERS (nothing placed, the job ends reverted_clean, the catch-up
//     is owed again) when it is.
//
// P3-1: an NT8-closed place of B, never acked, made the catch-up rebuild and re-place
// the same release at every updater start. Now a placed file that is exactly what a
// COMPLETE job verified and placed for the same expected build is not re-placed — it is
// logged "placed by job X, not yet seen loaded", and that is NOT a proof.
//
// P3-2: a torn (crash mid-append) or unknown-field line in the proof file disabled the
// skip forever (strict reader, fail closed). Now such a line is skipped with a WARN; a
// file that cannot be READ still fails closed; appends start on a fresh line.
//
// P3-5: tests for mutants that survived round 2 (R1 R2 R3 R4 R6).

func closedFile(r *rig) string { return filepath.Join(r.data, "updater", "addon-nt8-closed.jsonl") }

// closedRecords reads the observed-closure records (nil when there is no file).
func closedRecords(t *testing.T, r *rig) []map[string]string {
	t.Helper()
	b, err := os.ReadFile(closedFile(r))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var out []map[string]string
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if line == "" {
			continue
		}
		m := map[string]string{}
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("closure line %q: %v", line, err)
		}
		out = append(out, m)
	}
	return out
}

// writeClosedRecord stands for "the updater saw NinjaTrader closed, an hour ago, while
// the placed file held these bytes": used only where the production paths refuse to
// observe a closure for the file a test needs (a non-PE file; an install rig).
func writeClosedRecord(t *testing.T, r *rig) {
	t.Helper()
	p := placedDLL(r)
	line, _ := json.Marshal(map[string]string{"sha256": fileSHA(t, p), "path": p,
		"closed_at": r.clock.Now().Add(-time.Hour).UTC().Format(time.RFC3339Nano), "source": "test fixture"})
	if err := os.MkdirAll(filepath.Dir(closedFile(r)), 0o700); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(closedFile(r), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(append(line, '\n')); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

// checkNow runs ONLY the production catch-up decision (catchupStatus, what
// maybeStartCatchup calls first), so a test can observe the box without a job
// rebuilding the placed file.
func checkNow(t *testing.T, r *rig) catchupDecision {
	t.Helper()
	d, err := r.w.catchupStatus(t.Context())
	if err != nil {
		t.Fatalf("catch-up check: %v", err)
	}
	return d
}

// (P2-B 1) An ack received BEFORE the moment NinjaTrader was seen closed with these bytes
// placed proves nothing about them; one received after it does.
func TestProofAckReceivedBeforeTheObservedClosureRecordsNothing(t *testing.T) {
	r := newRig(t, withVerifiedRunningRelease(boxOldBuild))
	logs := captureLog(r)
	writePEDLL(t, placedDLL(r), boxOldBuild, "")
	sum := fileSHA(t, placedDLL(r))
	r.set(func() { r.addonConnected = false; r.nt8Running = false })
	if d := checkNow(t, r); !d.needed {
		t.Fatal("no proof yet: the catch-up must be owed")
	}
	cl := closedRecords(t, r)
	if len(cl) != 1 || cl[0]["sha256"] != sum || cl[0]["path"] != placedDLL(r) {
		t.Fatalf("closure records %+v, want one for the placed sha %s (NT8 seen closed with it placed)", cl, sum)
	}
	// An ack whose receipt time is two hours old: it predates the observed closure.
	r.set(func() {
		r.ackLag = 2 * time.Hour
		r.addonConnected = true
		r.addonBuild = boxOldBuild
		r.nt8Running = true
	})
	checkNow(t, r)
	if recs := proofRecords(t, r); len(recs) != 0 {
		t.Fatalf("an ack received before NinjaTrader was seen closed with these bytes recorded a proof: %+v", recs)
	}
	if !strings.Contains(logs(), "addon proof not recorded") || !strings.Contains(logs(), "not received after NinjaTrader was seen closed") {
		t.Fatalf("the log does not say why no proof was recorded:\n%s", logs())
	}
	// NT8 started later: its ack is received after the closure → proof.
	r.clock.Advance(time.Minute)
	r.set(func() { r.ackLag = 0 })
	checkNow(t, r)
	if recs := proofRecords(t, r); len(recs) != 1 || recs[0]["sha256"] != sum {
		t.Fatalf("an ack received after the observed closure recorded %+v, want one proof for %s", recs, sum)
	}
	guideMustSay(t, "An answer that came before the updater saw NinjaTrader closed with those bytes proves nothing about them")
}

// (P2-B 2) the reviewer's case: NinjaTrader RUNNING, its AddOn not linked, no proof for the
// placed file → the catch-up is owed, but its place is DEFERRED (nothing placed: the file
// NinjaTrader loaded stays), the job ends reverted_clean; when the AddOn links, its ack
// proves nothing (NinjaTrader was never seen closed with these bytes); with NinjaTrader
// closed the catch-up is owed again.
func TestProofReviewP2B_PlaceUnderARunningNT8WithoutAnAckIsDeferred(t *testing.T) {
	r := newRig(t, withVerifiedRunningRelease(boxOldBuild))
	logs := captureLog(r)
	writePEDLL(t, placedDLL(r), boxOldBuild, "the bytes NT8 loaded")
	loaded := fileSHA(t, placedDLL(r))
	r.set(func() { r.addonConnected = false; r.nt8Running = true })
	started, j := r.runCatchup(t)
	r.noViolations(t)
	if !started {
		t.Fatalf("no proof: the catch-up must be owed\n%s", logs())
	}
	if j.State != updaterjob.StateRevertedClean {
		t.Fatalf("catch-up ended %s (error %q), want reverted_clean (the place deferred)\n%s", j.State, j.Error, logs())
	}
	if got := fileSHA(t, placedDLL(r)); got != loaded {
		t.Fatalf("the placed file changed under a running NinjaTrader (sha %s, was %s)", got, loaded)
	}
	rc := mustReceipt(t, j, "addon_place")
	if rc.Evidence["place_deferred"] == "" || !strings.Contains(j.Error, "NinjaTrader is running") {
		t.Fatalf("addon_place receipt %+v, job error %q: want the deferral named", rc.Evidence, j.Error)
	}
	r.clock.Advance(time.Minute)
	r.set(func() { r.addonConnected = true; r.addonBuild = boxOldBuild })
	checkNow(t, r)
	if recs := proofRecords(t, r); len(recs) != 0 {
		t.Fatalf("an ack from an NT8 never seen closed with these bytes recorded a proof: %+v", recs)
	}
	r.clock.Advance(time.Minute)
	r.set(func() { r.addonConnected = false; r.nt8Running = false })
	if d := checkNow(t, r); !d.needed {
		t.Fatalf("NT8 closed, no proof: the catch-up must be owed again\n%s", logs())
	}
	guideMustSay(t, "it places nothing: the job ends “reverted clean”, the file NinjaTrader loaded stays, and the catch-up is owed again at the next check")
}

// (P2-B 3) the job's own restart: after NinjaTrader is seen fully exited (and any
// migration placed), the restart step records the closure for the placed bytes; the
// reconnect's ack, from the NT8 it then started, proves them.
func TestProofRestartRecordsTheClosureTheReconnectProves(t *testing.T) {
	r := newRig(t, withStaleAddon())
	writePEDLL(t, placedDLL(r), boxOldBuild, "")
	started, j := r.runCatchup(t)
	if !started || j.State != updaterjob.StateComplete || j.Addon == nil || !j.Addon.Restarted {
		t.Fatalf("catch-up started %v, %s (error %q): want complete with a restart", started, j.State, j.Error)
	}
	byRestart := false
	for _, c := range closedRecords(t, r) {
		if c["sha256"] == j.Addon.Sha256 && strings.Contains(c["source"], "job "+j.JobID+" nt8_restart") {
			byRestart = true
		}
	}
	if !byRestart {
		t.Fatalf("the restart recorded no closure for the placed sha %s: %+v", j.Addon.Sha256, closedRecords(t, r))
	}
	proven := false
	for _, p := range proofRecords(t, r) {
		if p["sha256"] == j.Addon.Sha256 && strings.Contains(p["source"], "job "+j.JobID+" addon_reconnect") {
			proven = true
		}
	}
	if !proven {
		t.Fatalf("the reconnect's ack recorded no proof: %+v", proofRecords(t, r))
	}
}

// (P3-1) NT8 closed: a catch-up places the release's build B and completes (no ack, so
// no proof). The next check must NOT rebuild and re-place the same release: the placed
// file is exactly what that COMPLETE job verified and placed for the same build. Logged,
// and NOT a proof. Other bytes under the same id are owed again (fail closed).
func TestProofChurnPlacedByACompleteJobIsNotRebuilt(t *testing.T) {
	r := newRig(t, withVerifiedRunningRelease(boxOldBuild))
	logs := captureLog(r)
	writePEDLL(t, placedDLL(r), "2026-09-01-a", "")
	builds := builderRuns(r)
	r.set(func() { r.addonConnected = false; r.nt8Running = false })
	started, j := r.runCatchup(t)
	if !started || j.State != updaterjob.StateComplete || fileSHA(t, placedDLL(r)) != j.Addon.Sha256 {
		t.Fatalf("first catch-up: started %v, %s (error %q)", started, j.State, j.Error)
	}
	n := builds()
	r.clock.Advance(time.Minute) // a later updater start (a catch-up id is the clock's)
	if started, k := r.runCatchup(t); started {
		t.Fatalf("the placed file is what complete job %s placed for this build: no rebuild, got %s (%s)\n%s", j.JobID, k.JobID, k.State, logs())
	}
	if builds() != n {
		t.Fatal("a builder ran")
	}
	if !strings.Contains(logs(), "placed by job "+j.JobID+", not yet seen loaded") {
		t.Fatalf("the log does not name the placing job:\n%s", logs())
	}
	if recs := proofRecords(t, r); len(recs) != 0 {
		t.Fatalf("placed-by-a-job was counted as a proof: %+v", recs)
	}
	guideMustSay(t, "the log says “placed by job …, not yet seen loaded”; that is not a proof")
	// NinjaTrader running without an ack: whatever it loaded is unknown — owed, the
	// placed-by-a-job rule does not apply (it acts only when the proof is all that is missing).
	r.set(func() { r.nt8Running = true })
	if d := checkNow(t, r); !d.needed {
		t.Fatalf("NT8 running without an ack: want owed even for bytes a job placed\n%s", logs())
	}
	r.set(func() { r.nt8Running = false })
	writePEDLL(t, placedDLL(r), boxOldBuild, "other bytes, same id")
	r.clock.Advance(time.Minute)
	if started, _ := r.runCatchup(t); !started {
		t.Fatalf("bytes no job placed: want owed\n%s", logs())
	}
}

// (P3-2) A line that does not parse — a torn last line (a crash mid-append) or a line
// with a field this reader does not know — is skipped with a WARN; the valid record still
// proves. A later record lands on its own line, after the torn one.
func TestProofTornOrUnknownProofLinesAreSkippedWithAWarning(t *testing.T) {
	r := newRig(t, withVerifiedRunningRelease(boxOldBuild))
	logs := captureLog(r)
	writePEDLL(t, placedDLL(r), boxOldBuild, "")
	proveByAck(t, r, boxOldBuild)
	f, err := os.OpenFile(proofFile(r), os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString("{not json\n" + `{"build_id":"2026-01-01-a","sha256":"ab","path":"p","at":"t","source":"s","from_a_newer_updater":1}` + "\n" + `{"build_id":"2026-0`)
	_ = f.Close()
	r.set(func() { r.addonConnected = false; r.nt8Running = false })
	if started, k := r.runCatchup(t); started {
		t.Fatalf("a torn line must not disable the proven skip: started %s (%s)\n%s", k.JobID, k.State, logs())
	}
	if !strings.Contains(logs(), "WARN") || !strings.Contains(logs(), "skipped") {
		t.Fatalf("the log does not WARN about the skipped line:\n%s", logs())
	}
	// A new proof (other bytes, the same build) is appended on a FRESH line.
	writePEDLL(t, placedDLL(r), boxOldBuild, "v2")
	sum := fileSHA(t, placedDLL(r))
	proveByAck(t, r, boxOldBuild)
	b, err := os.ReadFile(proofFile(r))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	last := map[string]any{}
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &last); err != nil || last["sha256"] != sum {
		t.Fatalf("the new record is not a line of its own (err %v): %q", err, lines[len(lines)-1])
	}
	if lines[len(lines)-2] != `{"build_id":"2026-0` {
		t.Fatalf("the torn line was altered or merged: %q", lines[len(lines)-2])
	}
}

// (R1) An ack of ANOTHER build than the placed file embeds records nothing, even after a
// closure was observed for the placed bytes.
func TestProofAckOfAnotherBuildRecordsNothing(t *testing.T) {
	r := newRig(t, withStaleAddon()) // release boxNewBuild
	writePEDLL(t, placedDLL(r), boxNewBuild, "")
	r.set(func() { r.addonConnected = false; r.nt8Running = false })
	checkNow(t, r)
	if len(closedRecords(t, r)) != 1 {
		t.Fatalf("closure records %+v, want one", closedRecords(t, r))
	}
	r.clock.Advance(time.Minute)
	r.set(func() { r.addonConnected = true; r.addonBuild = boxOldBuild; r.nt8Running = true })
	checkNow(t, r)
	if recs := proofRecords(t, r); len(recs) != 0 {
		t.Fatalf("an ack of build %q recorded a proof for a file embedding %q: %+v", boxOldBuild, boxNewBuild, recs)
	}
}

// (R4) An ack for a placed file that is NOT a .NET DLL records nothing, even when a
// closure for its bytes is on record.
func TestProofAckForANonPEPlacedFileRecordsNothing(t *testing.T) {
	r := newRig(t, withVerifiedRunningRelease(boxOldBuild))
	logs := captureLog(r)
	writeFakeDLL(t, placedDLL(r), boxOldBuild) // embeds the id, not a PE file
	writeClosedRecord(t, r)
	r.set(func() { r.addonConnected = true; r.addonBuild = boxOldBuild; r.nt8Running = true })
	checkNow(t, r)
	if recs := proofRecords(t, r); len(recs) != 0 {
		t.Fatalf("a non-PE placed file was recorded as loaded: %+v", recs)
	}
	if !strings.Contains(logs(), "is not a .NET DLL") {
		t.Fatalf("the log does not say why:\n%s", logs())
	}
}

// (R2, R3) a past job proves the placed bytes only when it is COMPLETE and its reconnect
// acked THE placed file's build.
func TestJobProvedAddonNeedsACompleteJobAndThePlacedBuild(t *testing.T) {
	p := placedAddon{BuildID: boxNewBuild, Sha256: "s1", NT8Version: boxNT8Version}
	mkV := func(state updaterjob.State, acked string, placeEv map[string]string) updaterjob.Job {
		return updaterjob.Job{State: state, Addon: &updaterjob.AddonState{Sha256: "s1"}, Receipts: []updaterjob.Receipt{
			{Step: "addon_place", OK: true, Evidence: placeEv},
			{Step: "addon_reconnect", OK: true, Evidence: map[string]string{"acked_build_id": acked}},
		}}
	}
	mk := func(state updaterjob.State, acked string) updaterjob.Job {
		return mkV(state, acked, map[string]string{"backup_dir": "b", "nt8_version": boxNT8Version})
	}
	if !jobProvedAddon(mk(updaterjob.StateComplete, boxNewBuild), p) {
		t.Fatal("a complete job that placed these bytes under this NinjaTrader version and acked this build is proof")
	}
	for _, c := range []struct {
		name string
		j    updaterjob.Job
	}{
		{"rolled_back (not complete)", mk(updaterjob.StateRolledBack, boxNewBuild)},
		{"recovery_needed (not complete)", mk(updaterjob.StateRecoveryNeeded, boxNewBuild)},
		{"the reconnect acked another build", mk(updaterjob.StateComplete, boxOldBuild)},
		// final review P3-1: a past job proves only under the NinjaTrader version it placed under
		{"placed under another NinjaTrader version", mkV(updaterjob.StateComplete, boxNewBuild, map[string]string{"backup_dir": "b", "nt8_version": "8.1.9.0"})},
		{"placed with no NinjaTrader version recorded (an older job)", mkV(updaterjob.StateComplete, boxNewBuild, map[string]string{"backup_dir": "b"})},
	} {
		if jobProvedAddon(c.j, p) {
			t.Errorf("%s was taken as proof", c.name)
		}
	}
	if jobProvedAddon(mk(updaterjob.StateComplete, boxNewBuild), placedAddon{BuildID: boxNewBuild, Sha256: "s1"}) {
		t.Error("with no NinjaTrader version read now, a past job was taken as proof")
	}
}

// (R6) The install's own build id unreadable (its .cs names none): the release's id was
// not shown to be BUMPED, so even a proven placed file of the release's id is rebuilt.
func TestProofInstallWithNoOldInstallIDStillBuilds(t *testing.T) {
	r := newRig(t, withNT8Down(absentDown), withCSChanged())
	logs := captureLog(r)
	writeFile(t, filepath.Join(r.inst, "ninjascript", "VLTraderTCPClient.cs"), "// C# v1, no build id\n")
	writePEDLL(t, placedDLL(r), boxNewBuild, "")
	writeProofRecord(t, r, boxNewBuild)
	writeClosedRecord(t, r)
	builds := builderRuns(r)
	j := r.runToEnd(t)
	r.noViolations(t)
	if j.NT8 == nil || j.NT8.Decision != updaterjob.NT8Updated || builds() == 0 {
		t.Fatalf("no old install id: nt8 %+v, builder runs %d — want built\n%s", j.NT8, builds(), logs())
	}
}

// (P3-1) the placed-by-a-job rule: only a COMPLETE job, of the same expected build, whose
// addon.sha256 is the placed bytes and whose addon_place was ok and not skipped.
func TestJobPlacedTheseNeedsACompleteJobOfTheBuildThatPlacedTheBytes(t *testing.T) {
	r := newRig(t)
	p := placedAddon{BuildID: boxNewBuild, Sha256: "s1", NT8Version: boxNT8Version}
	mk := func(state updaterjob.State, sha, build string, place Receipt) updaterjob.Job {
		return updaterjob.Job{State: state, Catchup: true, Addon: &updaterjob.AddonState{Sha256: sha, ExpectedBuild: build},
			Receipts: []updaterjob.Receipt{place}}
	}
	okPlace := Receipt{Step: "addon_place", OK: true, Evidence: map[string]string{"backup_dir": "b", "nt8_version": boxNT8Version}}
	if !r.w.jobPlacedThese(mk(updaterjob.StateComplete, "s1", boxNewBuild, okPlace), p, boxNewBuild) {
		t.Fatal("a complete job of this build that placed these bytes must match")
	}
	for _, c := range []struct {
		name string
		j    updaterjob.Job
	}{
		{"reverted_clean (not complete)", mk(updaterjob.StateRevertedClean, "s1", boxNewBuild, okPlace)},
		{"rolled_back (not complete)", mk(updaterjob.StateRolledBack, "s1", boxNewBuild, okPlace)},
		{"other bytes", mk(updaterjob.StateComplete, "s2", boxNewBuild, okPlace)},
		{"another build", mk(updaterjob.StateComplete, "s1", boxOldBuild, okPlace)},
		{"place skipped", mk(updaterjob.StateComplete, "s1", boxNewBuild, Receipt{Step: "addon_place", OK: true, Evidence: map[string]string{"skipped": "boot_verified"}})},
		// the skipped clause on its own (a skipped place never records a version today; M5)
		{"place skipped, with this version", mk(updaterjob.StateComplete, "s1", boxNewBuild, Receipt{Step: "addon_place", OK: true, Evidence: map[string]string{"skipped": "boot_verified", "nt8_version": boxNT8Version}})},
		{"place failed", mk(updaterjob.StateComplete, "s1", boxNewBuild, Receipt{Step: "addon_place", OK: false})},
		// final review P3-1: placed under another NinjaTrader version, or by a job that recorded none
		{"placed under another NinjaTrader version", mk(updaterjob.StateComplete, "s1", boxNewBuild, Receipt{Step: "addon_place", OK: true, Evidence: map[string]string{"backup_dir": "b", "nt8_version": "8.1.9.0"}})},
		{"placed with no NinjaTrader version recorded", mk(updaterjob.StateComplete, "s1", boxNewBuild, Receipt{Step: "addon_place", OK: true, Evidence: map[string]string{"backup_dir": "b"}})},
	} {
		if r.w.jobPlacedThese(c.j, p, boxNewBuild) {
			t.Errorf("%s matched", c.name)
		}
	}
	if r.w.jobPlacedThese(mk(updaterjob.StateComplete, "s1", boxNewBuild, okPlace), placedAddon{BuildID: boxNewBuild, Sha256: "s1"}, boxNewBuild) {
		t.Error("with no NinjaTrader version read now, the job matched")
	}
}
