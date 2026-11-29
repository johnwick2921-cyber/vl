package updaterworker

import (
	"bytes"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	"vl/internal/addonbuild"
	"vl/internal/updaterjob"
)

// ── fix/addon-builder-nt8-819-1125 final review (P3-1 … P3-4) ──
//
// P3-1: NinjaTrader auto-updated twice in two weeks (8.1.9.0 on 11-15, 8.1.9.1 on
// 11-28). A proof is for ONE NinjaTrader program version: every proof record carries
// it, a job's addon_place receipt carries the version read at place time, and a proof,
// a past job or the placed-by-a-job rule counts only under the version read NOW. A
// record without one never counts; an unreadable version proves nothing (owed).
//
// P3-2: placed_build_id / placed_sha256 / placed_proof lived only in memory (json:"-")
// and were lost when the job was resumed after a crash before the nt8 step; they are now
// written with the decision as the nt8_decision receipt's evidence.
//
// P3-3: the deferred migration's AddOn place, refused with nothing moved, renamed the
// job's backup over the DLL in place; the DLL in place is now moved aside first.
//
// P3-4: tests for the mutants that survived the final review (M1 M2 M3 M4 M6).

// ── P3-1 ──

// A proof made under one NinjaTrader version is void under another: the catch-up is
// owed again (rebuild). Once the AddOn acks under the new version after a closure with
// these bytes, a new proof is recorded for the new version.
func TestProofIsVoidUnderAnotherNinjaTraderVersion(t *testing.T) {
	r := newRig(t, withVerifiedRunningRelease(boxOldBuild))
	logs := captureLog(r)
	writePEDLL(t, placedDLL(r), boxOldBuild, "")
	r.set(func() { r.nt8Ver = "8.1.9.0" })
	proveByAck(t, r, boxOldBuild)
	recs := proofRecords(t, r)
	if len(recs) != 1 || recs[0]["nt8_version"] != "8.1.9.0" {
		t.Fatalf("proof records %+v, want one carrying nt8_version 8.1.9.0", recs)
	}
	r.clock.Advance(time.Minute)
	r.set(func() { r.addonConnected = false; r.nt8Running = false })
	if d := checkNow(t, r); d.needed {
		t.Fatalf("proven under the same NinjaTrader version: not owed\n%s", logs())
	}
	r.set(func() { r.nt8Ver = "8.1.9.1" }) // NinjaTrader updated itself
	if d := checkNow(t, r); !d.needed {
		t.Fatalf("the proof was made under NinjaTrader 8.1.9.0, NinjaTrader is now 8.1.9.1: want owed\n%s", logs())
	}
	if !strings.Contains(logs(), "under NinjaTrader 8.1.9.1, the version now") {
		t.Fatalf("the owed line does not name the NinjaTrader version now:\n%s", logs())
	}
	// NinjaTrader 8.1.9.1 started (after the closure the checks saw) and its AddOn acks
	r.clock.Advance(time.Minute)
	r.set(func() { r.addonConnected = true; r.addonBuild = boxOldBuild; r.nt8Running = true })
	checkNow(t, r)
	r.clock.Advance(time.Minute)
	r.set(func() { r.addonConnected = false; r.nt8Running = false })
	if d := checkNow(t, r); d.needed {
		t.Fatalf("re-proven under NinjaTrader 8.1.9.1: not owed\n%s", logs())
	}
	if recs := proofRecords(t, r); len(recs) != 2 || recs[1]["nt8_version"] != "8.1.9.1" {
		t.Fatalf("proof records %+v, want a second one under 8.1.9.1", recs)
	}
	guideMustSay(t, "A proof holds only for the NinjaTrader version it was made under")
}

// A proof record written before the version rule (no nt8_version) is not a proof.
func TestProofRecordWithoutANinjaTraderVersionIsNotAProof(t *testing.T) {
	r := newRig(t, withVerifiedRunningRelease(boxOldBuild))
	logs := captureLog(r)
	writePEDLL(t, placedDLL(r), boxOldBuild, "")
	writeProofRecordVersion(t, r, boxOldBuild, "")
	r.set(func() { r.addonConnected = false; r.nt8Running = false })
	if d := checkNow(t, r); !d.needed {
		t.Fatalf("a proof record with no NinjaTrader version was taken as proof\n%s", logs())
	}
	writeProofRecordVersion(t, r, boxOldBuild, boxNT8Version)
	if d := checkNow(t, r); d.needed {
		t.Fatalf("the same record with the version read now is a proof\n%s", logs())
	}
	guideMustSay(t, "a record written before this rule, with no version, is not a proof")
}

// The NinjaTrader version cannot be read: not proven, not skipped as placed by a job,
// and an ack records no proof.
func TestUnreadableNinjaTraderVersionProvesNothing(t *testing.T) {
	r := newRig(t, withVerifiedRunningRelease(boxOldBuild))
	logs := captureLog(r)
	writePEDLL(t, placedDLL(r), boxOldBuild, "")
	writeProofRecord(t, r, boxOldBuild)
	r.set(func() {
		r.addonConnected, r.nt8Running = false, false
		r.nt8VerErr = errors.New("open NinjaTrader.Core.dll: no such file")
	})
	if d := checkNow(t, r); !d.needed {
		t.Fatalf("the NinjaTrader version cannot be read: want owed\n%s", logs())
	}
	owedLine(t, logs(), "the NinjaTrader version cannot be read")
	r.clock.Advance(time.Minute)
	r.set(func() { r.addonConnected = true; r.addonBuild = boxOldBuild; r.nt8Running = true })
	checkNow(t, r)
	if recs := proofRecords(t, r); len(recs) != 1 {
		t.Fatalf("an ack recorded a proof with no NinjaTrader version readable: %+v", recs)
	}
	if !strings.Contains(logs(), "addon proof not recorded — the NinjaTrader version cannot be read") {
		t.Fatalf("the log does not say why no proof was recorded:\n%s", logs())
	}
	guideMustSay(t, "if the NinjaTrader version cannot be read, nothing is proven")
}

// The placed-by-a-job rule (review P3-1) holds only under the NinjaTrader version the job
// placed under: the addon_place receipt names it; another version now → owed (rebuild).
func TestPlacedByAJobIsVoidUnderAnotherNinjaTraderVersion(t *testing.T) {
	r := newRig(t, withVerifiedRunningRelease(boxOldBuild))
	logs := captureLog(r)
	writePEDLL(t, placedDLL(r), "2026-09-01-a", "")
	r.set(func() { r.addonConnected = false; r.nt8Running = false })
	started, j := r.runCatchup(t)
	if !started || j.State != updaterjob.StateComplete {
		t.Fatalf("first catch-up: started %v, %s (error %q)", started, j.State, j.Error)
	}
	if rc := mustReceipt(t, j, "addon_place"); rc.Evidence["nt8_version"] != boxNT8Version {
		t.Fatalf("addon_place receipt %+v, want nt8_version %s (read at place time)", rc.Evidence, boxNT8Version)
	}
	r.clock.Advance(time.Minute)
	if started, k := r.runCatchup(t); started {
		t.Fatalf("same NinjaTrader version: placed by job %s, not rebuilt; got %s\n%s", j.JobID, k.JobID, logs())
	}
	r.set(func() { r.nt8Ver = "8.1.9.2" })
	r.clock.Advance(time.Minute)
	if started, _ := r.runCatchup(t); !started {
		t.Fatalf("job %s placed under NinjaTrader %s, it is now 8.1.9.2: want owed\n%s", j.JobID, boxNT8Version, logs())
	}
	guideMustSay(t, "the same holds for “placed by job …”: it counts only under the NinjaTrader version that job placed under")
}

// A job whose addon_place recorded no NinjaTrader version (it could not be read at place
// time, or an older updater placed) is not "placed by job …": owed.
func TestPlacedByAJobWithoutANinjaTraderVersionIsOwed(t *testing.T) {
	r := newRig(t, withVerifiedRunningRelease(boxOldBuild))
	logs := captureLog(r)
	writePEDLL(t, placedDLL(r), "2026-09-01-a", "")
	r.set(func() { r.addonConnected = false; r.nt8Running = false })
	r.hookAt("addon_placed/started", func() { r.set(func() { r.nt8VerErr = errors.New("NinjaTrader.Core.dll unreadable") }) })
	started, j := r.runCatchup(t)
	if !started || j.State != updaterjob.StateComplete {
		t.Fatalf("catch-up: started %v, %s (error %q)", started, j.State, j.Error)
	}
	rc := mustReceipt(t, j, "addon_place")
	if rc.Evidence["nt8_version"] != "" || rc.Evidence["nt8_version_error"] == "" {
		t.Fatalf("addon_place receipt %+v, want nt8_version_error and no nt8_version", rc.Evidence)
	}
	r.set(func() { r.nt8VerErr = nil })
	r.clock.Advance(time.Minute)
	if started, k := r.runCatchup(t); !started {
		t.Fatalf("job %s recorded no NinjaTrader version at place time: want owed\n%s", j.JobID, logs())
	} else if k.JobID == j.JobID {
		t.Fatal("the same job ran again")
	}
}

// The production read (no seam): the FileVersion of NinjaTrader.Core.dll in the bin
// folder the build uses (VL_NT8_EXE's folder when written with forward slashes).
func TestNinjaTraderVersionIsReadFromTheBuildsBinFolder(t *testing.T) {
	r := newRig(t)
	r.w.nt8Version = nil
	bin := filepath.Join(t.TempDir(), "NT8", "bin")
	t.Setenv("VL_NT8_EXE", filepath.ToSlash(filepath.Join(bin, "NinjaTrader.exe")))
	if v, err := r.w.readNT8Version(); err == nil {
		t.Fatalf("no NinjaTrader.Core.dll: read %q, want an error", v)
	}
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "NinjaTrader.Core.dll"), fakePEImage(fixedVersionInfo(8, 1, 9, 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	if v, err := r.w.readNT8Version(); err != nil || v != "8.1.9.1" {
		t.Fatalf("readNT8Version = %q, %v; want 8.1.9.1", v, err)
	}
	if addonbuild.NT8BinWSL(addonExe()) != bin {
		t.Fatalf("the version is read from %q, the build uses %q", addonbuild.NT8BinWSL(addonExe()), bin)
	}
}

// fixedVersionInfo is a VS_VERSIONINFO block with only its fixed file info (file version
// a.b.c.d; the product version a.(b+1).c.(d+1) differs on purpose).
func fixedVersionInfo(a, b, c, d uint16) []byte {
	var buf bytes.Buffer
	key := utf16.Encode([]rune("VS_VERSION_INFO\x00"))
	_ = binary.Write(&buf, binary.LittleEndian, []uint16{uint16(6 + 2*len(key) + 2 + 52), 52, 0})
	_ = binary.Write(&buf, binary.LittleEndian, key)
	buf.Write([]byte{0, 0})
	_ = binary.Write(&buf, binary.LittleEndian, []uint32{0xFEEF04BD, 0x00010000,
		uint32(a)<<16 | uint32(b), uint32(c)<<16 | uint32(d), uint32(a)<<16 | uint32(b+1), uint32(c)<<16 | uint32(d+1), 0x3f, 0, 0x40004, 2, 0, 0, 0})
	return buf.Bytes()
}

// ── P3-2 ──

// The install's NT8-closed proven skip, crashed right after the decision was written
// (before the nt8 step): the resumed job's nt8 receipt still names placed_build_id,
// placed_sha256 and placed_proof, from the nt8_decision receipt written with the decision.
func TestPlacedEvidenceSurvivesACrashBeforeTheNT8Step(t *testing.T) {
	r := newRig(t, withNT8Down(absentDown), withCSChanged())
	writePEDLL(t, placedDLL(r), boxNewBuild, "")
	writeProofRecord(t, r, boxNewBuild)
	sum := fileSHA(t, placedDLL(r))
	r.w.crash = func(q string) {
		if q == "nt8_skipped/started" {
			panic(crashPanic{q})
		}
	}
	if !r.runCrashing(t) {
		t.Fatal("no crash")
	}
	if dec := mustReceipt(t, r.job(), nt8DecisionStep); dec.Evidence["placed_sha256"] != sum || dec.Evidence["placed_proof"] == "" {
		t.Fatalf("nt8_decision receipt on disk %+v, want placed_sha256 %s and the proof", dec.Evidence, sum)
	}
	j := r.restart(t)
	r.noViolations(t)
	if j.State != updaterjob.StateComplete || j.NT8 == nil || j.NT8.Decision != updaterjob.NT8Skipped {
		t.Fatalf("resumed job %s (error %q), nt8 %+v: want complete on the proven skip", j.State, j.Error, j.NT8)
	}
	rc := mustReceipt(t, j, "nt8")
	if rc.Evidence["placed_build_id"] != boxNewBuild || rc.Evidence["placed_sha256"] != sum || rc.Evidence["placed_proof"] == "" || rc.Evidence["not_rebuilt"] == "" {
		t.Fatalf("the resumed nt8 receipt %+v does not name the placed build, its sha256 and the proof", rc.Evidence)
	}
	guideMustSay(t, "also when the job was resumed after a crash or restart before that step")
}

// ── P3-3 ──

// The deferred migration (NT8 open, the one-time move owed) places the AddOn while NT8
// is closed. Its place is refused with NOTHING moved (this job's backup already exists
// and the DLL in place is not the job's build): the backup must never be renamed over
// the DLL in place — that DLL is moved aside first, and no file's bytes are lost.
func TestMigrationPlaceRefusalNeverRenamesTheBackupOverTheDLL(t *testing.T) {
	r := newRig(t, withCSChanged())
	custom := filepath.Join(r.nt8docs, "bin", "Custom")
	writeFile(t, filepath.Join(custom, "NinjaTrader.Custom.dll"), "type "+addonTypeName+"\n")
	writeFile(t, filepath.Join(custom, addonDllName), "the DLL in place: type "+addonTypeName+"\n")
	writeFile(t, filepath.Join(custom, "AddOns", "VLTraderTCPClient.cs"), "// the AddOn source\n")
	backupRoot := filepath.Join(r.nt8docs, "vl-addon-backups", boxJobID)
	r.hookAt("nt8_restarted/started", func() {
		writeFile(t, filepath.Join(backupRoot, addonDllName), "an earlier run's backup\n")
	})
	j := r.runToEnd(t)
	r.noViolations(t)
	if j.State != updaterjob.StateRevertedClean {
		t.Fatalf("job %s (error %q), want reverted_clean (the AddOn place was refused)", j.State, j.Error)
	}
	if !strings.Contains(j.Error, "AddOn place failed") {
		t.Fatalf("error %q, want the refused AddOn place named", j.Error)
	}
	bodies := allBodies(t, r.nt8docs)
	for _, want := range []string{"the DLL in place: type " + addonTypeName + "\n", "an earlier run's backup\n"} {
		if bodies[want] == 0 {
			t.Fatalf("no file holds %q any more (renamed over): %v", want, bodies)
		}
	}
	if b, err := os.ReadFile(filepath.Join(backupRoot, addonDllName+".displaced")); err != nil || !strings.HasPrefix(string(b), "the DLL in place") {
		t.Fatalf("the DLL in place was not moved aside to %s.displaced (%q, %v)", addonDllName, b, err)
	}
}

// restoreAddonBackup never renames over a file: a second displaced file gets a name of its own.
func TestRestoreAddonBackupMovesTheDLLAsideUnderAFreeName(t *testing.T) {
	root := t.TempDir()
	backupRoot, dest := filepath.Join(root, "bak"), filepath.Join(root, "Custom", addonDllName)
	writeFile(t, filepath.Join(backupRoot, addonDllName+".displaced"), "displaced earlier\n")
	writeFile(t, filepath.Join(backupRoot, addonDllName), "backup\n")
	writeFile(t, dest, "in place\n")
	restoreAddonBackup(backupRoot, dest)
	for p, want := range map[string]string{
		dest: "backup\n",
		filepath.Join(backupRoot, addonDllName+".displaced"):   "displaced earlier\n",
		filepath.Join(backupRoot, addonDllName+".displaced.2"): "in place\n",
	} {
		if b, err := os.ReadFile(p); err != nil || string(b) != want {
			t.Fatalf("%s holds %q (%v), want %q", p, b, err, want)
		}
	}
	// no backup: dest untouched
	restoreAddonBackup(backupRoot, dest)
	if b, _ := os.ReadFile(dest); string(b) != "backup\n" {
		t.Fatalf("with no backup the DLL changed: %q", b)
	}
}

// allBodies counts every regular file's contents under dir.
func allBodies(t *testing.T, dir string) map[string]int {
	t.Helper()
	out := map[string]int{}
	_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if b, rerr := os.ReadFile(p); rerr == nil {
			out[string(b)]++
		}
		return nil
	})
	return out
}

// ── P3-4: the surviving mutants ──

// (M1) A closure was observed for bytes S1; then S2 (same build id) was placed while
// NinjaTrader ran, with no closure seen for S2. An ack received after S1's closure proves
// nothing about S2: the latest closure at or before the ack must name the placed bytes.
func TestProofClosureOfOtherBytesProvesNothing(t *testing.T) {
	r := newRig(t, withVerifiedRunningRelease(boxOldBuild))
	logs := captureLog(r)
	writePEDLL(t, placedDLL(r), boxOldBuild, "S1")
	s1 := fileSHA(t, placedDLL(r))
	r.set(func() { r.addonConnected = false; r.nt8Running = false })
	checkNow(t, r)
	if cl := closedRecords(t, r); len(cl) != 1 || cl[0]["sha256"] != s1 {
		t.Fatalf("closure records %+v, want one for S1 %s", cl, s1)
	}
	r.clock.Advance(time.Minute)
	r.set(func() { r.nt8Running = true })
	writePEDLL(t, placedDLL(r), boxOldBuild, "S2") // placed under the running NinjaTrader
	s2 := fileSHA(t, placedDLL(r))
	r.clock.Advance(time.Minute)
	r.set(func() { r.addonConnected = true; r.addonBuild = boxOldBuild })
	checkNow(t, r)
	if recs := proofRecords(t, r); len(recs) != 0 {
		t.Fatalf("an ack after a closure of S1 recorded a proof for S2 %s: %+v", s2, recs)
	}
	if !strings.Contains(logs(), "last seen closed at") || !strings.Contains(logs(), "with sha256 "+s1) {
		t.Fatalf("the log does not name the closure of the other bytes:\n%s", logs())
	}
}

// (M2) The catch-up's re-check before its NT8-closed place cannot read whether
// NinjaTrader runs (tasklist fails): nothing is placed, the job ends reverted_clean.
func TestCatchupPlaceRunningCheckErrorPlacesNothing(t *testing.T) {
	r := newRig(t, withVerifiedRunningRelease(boxOldBuild))
	logs := captureLog(r)
	writePEDLL(t, placedDLL(r), "2026-09-01-a", "")
	before := fileSHA(t, placedDLL(r))
	r.set(func() { r.addonConnected = false; r.nt8Running = false })
	r.hookAt("addon_placed/started", func() { r.set(func() { r.startProbePersist = true }) })
	started, j := r.runCatchup(t)
	r.set(func() { r.startProbePersist = false })
	if !started || j.State != updaterjob.StateRevertedClean {
		t.Fatalf("catch-up started %v ended %s (error %q), want reverted_clean\n%s", started, j.State, j.Error, logs())
	}
	if got := fileSHA(t, placedDLL(r)); got != before {
		t.Fatalf("the placed file changed (sha %s, was %s) although whether NinjaTrader runs could not be read", got, before)
	}
	rc := mustReceipt(t, j, "addon_place")
	if rc.Evidence["place_deferred"] != "the NinjaTrader running check failed" || !strings.Contains(j.Error, "could not be read before the place") {
		t.Fatalf("addon_place receipt %+v, job error %q: want the failed running check named", rc.Evidence, j.Error)
	}
}

// (M3) A re-run of the catch-up's place after the old DLL was moved out (the job's backup
// present, VL.AddOn.dll absent) whose copy then fails: the job's backup is recorded, and
// the revert puts the old DLL back.
func TestPlaceReRunWithTheJobBackupAndNoDLLRevertsToIt(t *testing.T) {
	r := newRig(t, withVerifiedRunningRelease(boxOldBuild))
	logs := captureLog(r)
	writePEDLL(t, placedDLL(r), "2026-09-01-a", "")
	before := fileSHA(t, placedDLL(r))
	r.set(func() { r.addonConnected = false; r.nt8Running = false })
	var jobBackup string
	r.hookAt("addon_placed/started", func() {
		jobs, _, err := updaterjob.ListTolerant(r.data)
		if err != nil {
			t.Error(err)
			return
		}
		for _, j := range jobs {
			if j.State != updaterjob.StateAddonPlaced || j.Addon == nil || j.Addon.DllPath == "" {
				continue
			}
			// an earlier run of this place moved the old DLL out (with its meta) and stopped
			jobBackup = filepath.Join(r.nt8docs, "vl-addon-backups", j.JobID)
			if err := os.MkdirAll(jobBackup, 0o755); err != nil {
				t.Error(err)
				return
			}
			bak := filepath.Join(jobBackup, addonDllName)
			if err := os.Rename(placedDLL(r), bak); err != nil {
				t.Error(err)
				return
			}
			if err := addonbuild.WriteAddonBackupMeta(jobBackup, bak); err != nil {
				t.Error(err)
				return
			}
			// and this run's copy will fail its sha256 check
			f, err := os.OpenFile(j.Addon.DllPath, os.O_APPEND|os.O_WRONLY, 0o644)
			if err != nil {
				t.Error(err)
				return
			}
			_, _ = f.WriteString("changed after the build")
			_ = f.Close()
		}
	})
	started, j := r.runCatchup(t)
	if !started || j.State != updaterjob.StateRevertedClean || jobBackup == "" {
		t.Fatalf("catch-up started %v ended %s (error %q), backup %q: want reverted_clean on the sha mismatch\n%s", started, j.State, j.Error, jobBackup, logs())
	}
	if j.Addon == nil || j.Addon.BackupDir != jobBackup {
		t.Fatalf("the failed re-run recorded backup %+v, want the job's backup %s (the revert must put the old DLL back)", j.Addon, jobBackup)
	}
	if rc := mustReceipt(t, j, "addon_restore"); !rc.OK || rc.Evidence["backup_dir"] != jobBackup {
		t.Fatalf("addon_restore receipt %+v, want restored from %s", rc, jobBackup)
	}
	if err := (OSHost{}).AddonRestore(r.nt8docs, j.Addon.BackupDir, ""); err != nil {
		t.Fatalf("the real restore refused the recorded backup: %v", err)
	}
	if got := fileSHA(t, placedDLL(r)); got != before {
		t.Fatalf("after the restore VL.AddOn.dll has sha %s, want the old file %s back", got, before)
	}
}

// (M4) The catch-up's place with NinjaTrader closed records a closure naming the NEW
// bytes (source "job <id> addon_place"), so the ack of the NinjaTrader started next can
// prove them.
func TestCatchupClosedPlaceRecordsAClosureForTheNewBytes(t *testing.T) {
	r := newRig(t, withVerifiedRunningRelease(boxOldBuild))
	writePEDLL(t, placedDLL(r), "2026-09-01-a", "")
	r.set(func() { r.addonConnected = false; r.nt8Running = false })
	started, j := r.runCatchup(t)
	if !started || j.State != updaterjob.StateComplete || j.Addon == nil {
		t.Fatalf("catch-up started %v ended %s (error %q)", started, j.State, j.Error)
	}
	cl := closedRecords(t, r)
	if len(cl) == 0 {
		t.Fatal("no closure recorded")
	}
	last := cl[len(cl)-1]
	if last["sha256"] != j.Addon.Sha256 || last["source"] != "job "+j.JobID+" addon_place" {
		t.Fatalf("the latest closure %+v, want sha256 %s from job %s addon_place", last, j.Addon.Sha256, j.JobID)
	}
}

// (CH4, re-killed after P3-1) The placed-by-a-job rule acts only when the proof is ALL that
// is missing: with the bytes exactly what a complete job placed under this NinjaTrader
// version but the proof records unreadable (the version WAS read), the catch-up is owed.
// (Before P3-1 the NT8-running case killed this mutant; now an NT8-running check reads no
// version, so the version guard alone would keep the rule off there.)
func TestPlacedByAJobDoesNotHideAnUnreadableProofFile(t *testing.T) {
	r := newRig(t, withVerifiedRunningRelease(boxOldBuild))
	logs := captureLog(r)
	writePEDLL(t, placedDLL(r), "2026-09-01-a", "")
	r.set(func() { r.addonConnected = false; r.nt8Running = false })
	started, j := r.runCatchup(t)
	if !started || j.State != updaterjob.StateComplete {
		t.Fatalf("first catch-up: started %v, %s (error %q)", started, j.State, j.Error)
	}
	if err := os.MkdirAll(proofFile(r), 0o700); err != nil { // a proof file that cannot be read
		t.Fatal(err)
	}
	r.clock.Advance(time.Minute)
	if started, _ := r.runCatchup(t); !started {
		t.Fatalf("the proof records cannot be read: want owed, never placed by job %s\n%s", j.JobID, logs())
	}
	if !strings.Contains(logs(), "the proof records cannot be read") {
		t.Fatalf("the owed line does not name the unreadable proof file:\n%s", logs())
	}
}
