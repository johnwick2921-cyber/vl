package updaterworker

import (
	"bytes"
	"debug/pe"
	"encoding/binary"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"vl/internal/updaterjob"
)

// ── fix/addon-builder-nt8-819-1125 review (P1-1, P1-2): the no-ack skip needs PROOF ──
//
// The skip "no ack, the placed VL.AddOn.dll is already the release's build" used to rest
// on an id STRING found in the placed file (addonbuild.BuildIDFromDLL is a byte scan). A
// truncated or corrupt file that still carries the id was read as the release's build, and
// since NinjaTrader cannot load it there is never an ack again: the skip held forever. Now
// the skip needs the placed file PROVEN: its sha256 equals a sha256 recorded when an
// AddOn ack with that build was received after NinjaTrader was seen closed with that exact
// file placed (round 3, P2-B: addon_proof_closed_test.go), or a completed past job placed
// those bytes and proved the reconnect; it is a PE file with a CLR header, and
// NinjaTrader is not running. Anything else: owed, as before. And the install's NT8-closed
// skip never trusts an id the release did not bump (same id, changed C#).
//
// Every test drives the production call sites (maybeStartCatchup → catchupStatus, the
// install's runner → decideNT8 → decideNT8Absent). The proof record is written by the
// production ack path wherever a test can reach it; a test writes the record file itself
// only where it must stand for "an ack recorded these bytes earlier" (named in the test).

// proofFile is where the updater keeps its proof records (its own state dir).
func proofFile(r *rig) string { return filepath.Join(r.data, "updater", "addon-proof.jsonl") }

// fakePEDLL is a minimal, VALID managed PE32 image: DOS header, PE signature, COFF header,
// optional header whose COM descriptor (CLR header, data directory 14) points into the one
// .text section, and that section's raw data, which holds the build id in the .NET
// user-string form (UTF-16LE). debug/pe parses it; addonbuild.BuildIDFromDLL reads the id.
// salt changes the bytes (and so the sha256) without changing the id.
func fakePEDLL(id, salt string) []byte {
	return fakePEImage(append(fakeDLLBytes(id), []byte(salt)...))
}

// fakePEImage wraps body as the .text section's data after the CLR header.
func fakePEImage(body []byte) []byte {
	const (
		lfanew    = 0x40
		rawOffset = 0x200
		textRVA   = 0x2000
	)
	payload := make([]byte, 0x48) // the CLR header's 72 bytes (cb first)
	binary.LittleEndian.PutUint32(payload, 0x48)
	payload = append(payload, body...)
	raw := (len(payload) + 0x1ff) &^ 0x1ff

	var b bytes.Buffer
	dos := make([]byte, lfanew)
	dos[0], dos[1] = 'M', 'Z'
	binary.LittleEndian.PutUint32(dos[0x3c:], lfanew)
	b.Write(dos)
	b.WriteString("PE\x00\x00")
	_ = binary.Write(&b, binary.LittleEndian, pe.FileHeader{
		Machine: pe.IMAGE_FILE_MACHINE_I386, NumberOfSections: 1,
		SizeOfOptionalHeader: uint16(binary.Size(pe.OptionalHeader32{})), Characteristics: 0x2102,
	})
	oh := pe.OptionalHeader32{
		Magic: 0x10b, SectionAlignment: 0x2000, FileAlignment: 0x200, ImageBase: 0x10000000,
		SizeOfImage: 0x4000, SizeOfHeaders: rawOffset, Subsystem: 3, NumberOfRvaAndSizes: 16,
	}
	oh.DataDirectory[14] = pe.DataDirectory{VirtualAddress: textRVA, Size: 0x48}
	_ = binary.Write(&b, binary.LittleEndian, oh)
	_ = binary.Write(&b, binary.LittleEndian, pe.SectionHeader32{
		Name: [8]uint8{'.', 't', 'e', 'x', 't'}, VirtualSize: uint32(len(payload)), VirtualAddress: textRVA,
		SizeOfRawData: uint32(raw), PointerToRawData: rawOffset, Characteristics: 0x60000020,
	})
	b.Write(make([]byte, rawOffset-b.Len()))
	b.Write(payload)
	b.Write(make([]byte, raw-len(payload)))
	return b.Bytes()
}

func writePEDLL(t *testing.T, p, id, salt string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, fakePEDLL(id, salt), 0o644); err != nil {
		t.Fatal(err)
	}
}

// proofRecords reads the proof file ("" body when there is none).
func proofRecords(t *testing.T, r *rig) []map[string]string {
	t.Helper()
	b, err := os.ReadFile(proofFile(r))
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
			t.Fatalf("proof line %q: %v", line, err)
		}
		out = append(out, m)
	}
	return out
}

// writeProofRecord stands for "an AddOn ack recorded these bytes earlier": it appends one
// record for the placed file as it is NOW, under the box's NinjaTrader version. Used only
// where the production ack path cannot produce the record the test needs (a non-PE or
// truncated file, which that path refuses to record; an install rig, which has no running
// release to check at start).
func writeProofRecord(t *testing.T, r *rig, id string) {
	t.Helper()
	writeProofRecordVersion(t, r, id, boxNT8Version)
}

// writeProofRecordVersion is writeProofRecord under NinjaTrader version ver ("": a record
// written before the version rule, with no nt8_version key at all).
func writeProofRecordVersion(t *testing.T, r *rig, id, ver string) {
	t.Helper()
	p := placedDLL(r)
	rec := map[string]string{"build_id": id, "sha256": fileSHA(t, p), "path": p, "at": "2026-11-28T00:00:00-06:00", "source": "test fixture"}
	if ver != "" {
		rec["nt8_version"] = ver
	}
	line, _ := json.Marshal(rec)
	if err := os.MkdirAll(filepath.Dir(proofFile(r)), 0o700); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(proofFile(r), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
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

// proveByAck plays the life the proof needs, through the production catch-up check
// (catchupStatus, the call maybeStartCatchup makes): first NinjaTrader CLOSED with no
// ack while the placed file holds these bytes (the check records that closure for the
// file's sha256 — review P2-B), then, a minute later, NinjaTrader started and its AddOn
// acking build id: the check is not owed (NT8 runs the release's build) and the ack —
// received after the observed closure, so from an NT8 that started on these bytes — is
// recorded as proof for the placed file's sha256.
func proveByAck(t *testing.T, r *rig, id string) {
	t.Helper()
	r.set(func() { r.addonConnected = false; r.nt8Running = false })
	if _, err := r.w.catchupStatus(t.Context()); err != nil {
		t.Fatalf("catch-up check with NT8 closed: %v", err)
	}
	r.clock.Advance(time.Minute)
	r.set(func() { r.addonConnected = true; r.addonBuild = id; r.nt8Running = true })
	if started, j := r.runCatchup(t); started {
		t.Fatalf("NT8 runs the release's build %q: no catch-up is owed (started %s, %s)", id, j.JobID, j.State)
	}
}

func owedLine(t *testing.T, logs, reason string) {
	t.Helper()
	for _, want := range []string{"catch-up owed — no AddOn ack", reason} {
		if !strings.Contains(logs, want) {
			t.Fatalf("the log does not say %q:\n%s", want, logs)
		}
	}
	if strings.Contains(logs, "catch-up not owed") {
		t.Fatalf("the log claims not owed:\n%s", logs)
	}
}

// (1) No ack, the placed file is a valid DLL with the release's id, but nothing ever
// proved NinjaTrader loaded it → owed (the old rule), and the owed log line names why.
func TestProofNoAckPlacedEqualWithoutProofIsOwed(t *testing.T) {
	r := newRig(t, withVerifiedRunningRelease(boxOldBuild))
	logs := captureLog(r)
	writePEDLL(t, placedDLL(r), boxOldBuild, "")
	r.set(func() { r.addonConnected = false; r.nt8Running = false })
	started, j := r.runCatchup(t)
	r.noViolations(t)
	if !started {
		t.Fatalf("no ack, the placed DLL holds the release's id but no ack ever proved it loaded: want a catch-up (owed)\n%s", logs())
	}
	if j.State != updaterjob.StateComplete {
		t.Fatalf("catch-up ended %s (error %q), want complete", j.State, j.Error)
	}
	owedLine(t, logs(), "no AddOn ack ever proved NinjaTrader loaded")
}

// (2) An ack with the release's build arrives while that exact file is placed → one proof
// record {build_id, sha256, path} in the updater's own state dir; later, with no ack and
// NinjaTrader closed, the catch-up is NOT owed and the log names the proven sha256.
func TestProofAckRecordsThePlacedFileAndTheNoAckSkipUsesIt(t *testing.T) {
	r := newRig(t, withVerifiedRunningRelease(boxOldBuild))
	logs := captureLog(r)
	writePEDLL(t, placedDLL(r), boxOldBuild, "")
	sum := fileSHA(t, placedDLL(r))
	proveByAck(t, r, boxOldBuild)
	recs := proofRecords(t, r)
	if len(recs) != 1 || recs[0]["build_id"] != boxOldBuild || recs[0]["sha256"] != sum || recs[0]["path"] != placedDLL(r) {
		t.Fatalf("proof records %+v, want one {build_id %q, sha256 %s, path %s}", recs, boxOldBuild, sum, placedDLL(r))
	}
	proveByAck(t, r, boxOldBuild) // a second ack for the same bytes adds nothing
	if n := len(proofRecords(t, r)); n != 1 {
		t.Fatalf("%d proof records after a second ack for the same file, want 1", n)
	}
	r.set(func() { r.addonConnected = false; r.nt8Running = false })
	builds := builderRuns(r)
	if started, j := r.runCatchup(t); started {
		t.Fatalf("the placed file was proven (sha %s): no catch-up is owed, got %s (%s)\n%s", sum, j.JobID, j.State, logs())
	}
	if builds() != 0 {
		t.Fatal("a builder ran")
	}
	for _, want := range append(noAckSkipLine(boxOldBuild), sum) {
		if !strings.Contains(logs(), want) {
			t.Fatalf("the log does not say %q:\n%s", want, logs())
		}
	}
}

// (3) The proven file is later replaced by OTHER bytes that carry the same id (a rebuild,
// a bad copy) → the sha256 no longer matches any proof → owed.
func TestProofNoAckPlacedReplacedAfterTheProofIsOwed(t *testing.T) {
	r := newRig(t, withVerifiedRunningRelease(boxOldBuild))
	logs := captureLog(r)
	writePEDLL(t, placedDLL(r), boxOldBuild, "")
	proveByAck(t, r, boxOldBuild)
	writePEDLL(t, placedDLL(r), boxOldBuild, "other bytes, same id")
	r.set(func() { r.addonConnected = false; r.nt8Running = false })
	if started, _ := r.runCatchup(t); !started {
		t.Fatalf("the placed bytes are not the proven ones: want a catch-up (owed)\n%s", logs())
	}
	owedLine(t, logs(), "no AddOn ack ever proved NinjaTrader loaded")
}

// (4) review PROBE A: a 26-byte file that is only the anchored id → owed.
func TestProofReviewProbeA_TruncatedPlacedFileWithIDIsStillOwed(t *testing.T) {
	r := newRig(t, withVerifiedRunningRelease(boxOldBuild))
	logs := captureLog(r)
	writeFile(t, placedDLL(r), "VL_BUILD_ID="+boxOldBuild)
	r.set(func() { r.addonConnected = false; r.nt8Running = false })
	if started, _ := r.runCatchup(t); !started {
		t.Fatalf("PROBE A: a non-PE placed file carrying only the id string was read as the release's build\n%s", logs())
	}
}

// (5) A file that is NOT a loadable DLL is owed even when a proof record names its exact
// sha256 (a record from an older updater, or a hand edit): a non-PE file, and a PE whose
// section runs past the end of the file (truncated).
func TestProofNoAckNonPEOrTruncatedPlacedIsOwedEvenWithARecord(t *testing.T) {
	for _, c := range []struct {
		name  string
		bytes func() []byte
		why   string
	}{
		{"not a PE file", func() []byte { return fakeDLLBytes(boxOldBuild) }, "is not a .NET DLL"},
		{"truncated PE", func() []byte { b := fakePEDLL(boxOldBuild, ""); return b[:len(b)-0x100] }, "is not a .NET DLL"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, withVerifiedRunningRelease(boxOldBuild))
			logs := captureLog(r)
			if err := os.MkdirAll(filepath.Dir(placedDLL(r)), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(placedDLL(r), c.bytes(), 0o644); err != nil {
				t.Fatal(err)
			}
			writeProofRecord(t, r, boxOldBuild)
			r.set(func() { r.addonConnected = false; r.nt8Running = false })
			if started, _ := r.runCatchup(t); !started {
				t.Fatalf("%s with a matching proof record was read as the release's build\n%s", c.name, logs())
			}
			owedLine(t, logs(), c.why)
		})
	}
}

// (6) NinjaTrader RUNNING without an ack (open, AddOn not linked): whatever it loaded is
// unknown, so even a proven placed file is owed.
func TestProofNoAckNT8RunningIsOwedEvenWhenProven(t *testing.T) {
	r := newRig(t, withVerifiedRunningRelease(boxOldBuild))
	logs := captureLog(r)
	writePEDLL(t, placedDLL(r), boxOldBuild, "")
	proveByAck(t, r, boxOldBuild)
	r.set(func() { r.addonConnected = false; r.nt8Running = true })
	if started, _ := r.runCatchup(t); !started {
		t.Fatalf("NinjaTrader is running with no AddOn ack: want a catch-up (owed)\n%s", logs())
	}
	owedLine(t, logs(), "NinjaTrader is running without an AddOn ack")
}

// (7) The one-time move check FAILING (NinjaTrader.Custom.dll unreadable: a directory) is
// owed, never read as "no move owed". (review mutant X2)
func TestProofNoAckMoveCheckErrorIsOwed(t *testing.T) {
	r := newRig(t, withVerifiedRunningRelease(boxOldBuild))
	logs := captureLog(r)
	writePEDLL(t, placedDLL(r), boxOldBuild, "")
	proveByAck(t, r, boxOldBuild)
	if err := os.MkdirAll(filepath.Join(r.nt8docs, "bin", "Custom", "NinjaTrader.Custom.dll"), 0o755); err != nil {
		t.Fatal(err)
	}
	r.set(func() { r.addonConnected = false; r.nt8Running = false })
	if started, _ := r.runCatchup(t); !started {
		t.Fatalf("the one-time move check failed: want owed\n%s", logs())
	}
	owedLine(t, logs(), "the one-time move check failed")
}

// (8) A COMPLETED past job that placed exactly these bytes (addon_place) and proved the
// reconnect with the build (addon_reconnect) is proof too: here a catch-up with NT8 open
// rebuilds, places, restarts and reconnects; the reconnect's ack records the placed sha
// (checked), then the proof file is moved aside (the job file alone must prove it); with
// no ack and NT8 closed nothing is owed.
func TestProofPastJobPlaceAndReconnectProveThePlacedFile(t *testing.T) {
	r := newRig(t, withStaleAddon()) // release boxNewBuild, NT8 runs boxOldBuild
	logs := captureLog(r)
	writePEDLL(t, placedDLL(r), boxOldBuild, "")
	started, j := r.runCatchup(t)
	if !started || j.State != updaterjob.StateComplete || j.Addon == nil || !j.Addon.Restarted {
		t.Fatalf("catch-up with NT8 open: started %v, %s (error %q), addon %+v — want complete with a restart", started, j.State, j.Error, j.Addon)
	}
	if got := fileSHA(t, placedDLL(r)); got != j.Addon.Sha256 {
		t.Fatalf("placed sha %s, the job placed %s", got, j.Addon.Sha256)
	}
	reconnectProof := false
	for _, rec := range proofRecords(t, r) {
		if rec["sha256"] == j.Addon.Sha256 && rec["build_id"] == boxNewBuild && strings.Contains(rec["source"], "job "+j.JobID+" addon_reconnect") {
			reconnectProof = true
		}
	}
	if !reconnectProof {
		t.Fatalf("the reconnect's ack (build %q) recorded no proof for the placed sha %s: %+v", boxNewBuild, j.Addon.Sha256, proofRecords(t, r))
	}
	if err := os.Rename(proofFile(r), proofFile(r)+".aside"); err != nil {
		t.Fatalf("the reconnect wrote no proof record to move aside: %v", err)
	}
	r.set(func() { r.addonConnected = false; r.nt8Running = false })
	if started, k := r.runCatchup(t); started {
		t.Fatalf("job %s placed these bytes and proved the reconnect: nothing is owed, got %s (%s)\n%s", j.JobID, k.JobID, k.State, logs())
	}
	// The PROOF names the job (round 3: the catch-up's placed-by-a-job rule would also
	// skip these bytes, but says "not yet seen loaded" — it must not be what skipped).
	if !strings.Contains(logs(), "proven: job "+j.JobID+" placed these bytes under NinjaTrader "+boxNT8Version+" and proved the reconnect") || strings.Contains(logs(), "not yet seen loaded") {
		t.Fatalf("the not-owed line does not name job %s as the PROOF:\n%s", j.JobID, logs())
	}
}

// (9) review PROBE B: install with NT8 closed, the release's C# differs but its build id
// was NOT bumped (install id == manifest id == placed id, and the placed file proven) →
// the id cannot tell the two sources apart: build, as before (runner.go #206 fold).
func TestProofReviewProbeB_UnbumpedIDInstallNT8ClosedStillBuilds(t *testing.T) {
	r := newRig(t, withNT8Down(absentDown), withCSChanged())
	logs := captureLog(r)
	writeFile(t, filepath.Join(r.inst, "ninjascript", "VLTraderTCPClient.cs"), "// C# v1\nprivate const string VL_BUILD_ID = \""+boxNewBuild+"\";\n")
	writePEDLL(t, placedDLL(r), boxNewBuild, "")
	writeProofRecord(t, r, boxNewBuild)
	builds := builderRuns(r)
	j := r.runToEnd(t)
	r.noViolations(t)
	if j.NT8 == nil || j.NT8.Decision != updaterjob.NT8Updated || builds() == 0 {
		t.Fatalf("PROBE B: C# changed with the SAME build id: decision %+v, builder runs %d — want built", j.NT8, builds())
	}
	if strings.Contains(logs(), "not rebuilt") {
		t.Fatalf("the log claims the build was skipped:\n%s", logs())
	}
}

// (10) Install with NT8 closed, the release bumped the id, the placed file is the
// release's build AND proven → nt8_skipped; the nt8 receipt names placed_build_id and
// placed_sha256 as READ from the file.
func TestProofInstallNT8ClosedPlacedProvenSkipsTheBuild(t *testing.T) {
	r := newRig(t, withNT8Down(absentDown), withCSChanged())
	logs := captureLog(r)
	writePEDLL(t, placedDLL(r), boxNewBuild, "")
	sum := fileSHA(t, placedDLL(r))
	writeProofRecord(t, r, boxNewBuild)
	builds := builderRuns(r)
	j := r.runToEnd(t)
	r.noViolations(t)
	if j.State != updaterjob.StateComplete || j.NT8 == nil || j.NT8.Decision != updaterjob.NT8Skipped {
		t.Fatalf("job %s (error %q), nt8 %+v — want complete on nt8_skipped", j.State, j.Error, j.NT8)
	}
	if builds() != 0 {
		t.Fatal("a builder ran")
	}
	rc := mustReceipt(t, j, "nt8")
	if rc.Evidence["placed_build_id"] != boxNewBuild || rc.Evidence["placed_sha256"] != sum {
		t.Fatalf("nt8 receipt %+v, want placed_build_id %q and placed_sha256 %s (READ from the file)", rc.Evidence, boxNewBuild, sum)
	}
	if !strings.Contains(logs(), "not rebuilt") || !strings.Contains(logs(), sum) {
		t.Fatalf("the log does not name the skip and the proven sha:\n%s", logs())
	}
}

// (11) Install with NT8 closed, bumped id, placed file with the release's id but NO proof →
// built and placed, as before.
func TestProofInstallNT8ClosedPlacedEqualWithoutProofBuilds(t *testing.T) {
	r := newRig(t, withNT8Down(absentDown), withCSChanged())
	logs := captureLog(r)
	writePEDLL(t, placedDLL(r), boxNewBuild, "")
	builds := builderRuns(r)
	j := r.runToEnd(t)
	r.noViolations(t)
	if j.State != updaterjob.StateComplete || j.NT8 == nil || j.NT8.Decision != updaterjob.NT8Updated || builds() == 0 {
		t.Fatalf("job %s (error %q), nt8 %+v, builds %d — want built (no proof)", j.State, j.Error, j.NT8, builds())
	}
	if strings.Contains(logs(), "not rebuilt") {
		t.Fatalf("the log claims the build was skipped:\n%s", logs())
	}
}

// (12) review mutant X1: the placed_* receipt keys appear only when the placed file was
// READ. An install with NT8 closed and the C# unchanged never reads it: no keys.
func TestProofInstallNT8ClosedCSUnchangedHasNoPlacedKeys(t *testing.T) {
	r := newRig(t, withNT8Down(absentDown))
	writePEDLL(t, placedDLL(r), boxOldBuild, "")
	j := r.runToEnd(t)
	r.noViolations(t)
	if j.NT8 == nil || j.NT8.Decision != updaterjob.NT8Skipped || j.NT8.CSUnchanged == nil || !*j.NT8.CSUnchanged {
		t.Fatalf("nt8 %+v, want skipped with the C# unchanged", j.NT8)
	}
	rc := mustReceipt(t, j, "nt8")
	for _, k := range []string{"placed_build_id", "placed_sha256", "not_rebuilt"} {
		if v, ok := rc.Evidence[k]; ok {
			t.Fatalf("nt8 receipt has %s=%q although the placed file was never read: %+v", k, v, rc.Evidence)
		}
	}
}

// (13) review P3-4: a place whose copy does not verify (the built file changed between
// the build and the place) leaves NO new bytes in VL.AddOn.dll, records the backup it
// made, and the revert puts the old AddOn back.
func TestProofPlaceFailureRestoresTheOldAddon(t *testing.T) {
	r := newRig(t, withVerifiedRunningRelease(boxOldBuild))
	logs := captureLog(r)
	writeFakeDLL(t, placedDLL(r), "2026-09-01-a") // an older placed build: owed
	before := fileSHA(t, placedDLL(r))
	r.set(func() { r.addonConnected = false; r.nt8Running = false })
	r.w.crash = func(q string) {
		if q != "addon_placed/started" {
			return
		}
		jobs, _, err := updaterjob.ListTolerant(r.data)
		if err != nil {
			t.Error(err)
			return
		}
		for _, j := range jobs {
			if j.State == updaterjob.StateAddonPlaced && j.Addon != nil && j.Addon.DllPath != "" {
				f, err := os.OpenFile(j.Addon.DllPath, os.O_APPEND|os.O_WRONLY, 0o644)
				if err != nil {
					t.Error(err)
					return
				}
				_, _ = f.WriteString("changed after the build")
				_ = f.Close()
			}
		}
	}
	started, j := r.runCatchup(t)
	r.noViolations(t)
	if !started || j.State != updaterjob.StateRevertedClean {
		t.Fatalf("catch-up started %v ended %s (error %q), want reverted_clean on the sha mismatch\n%s", started, j.State, j.Error, logs())
	}
	if j.Addon == nil || j.Addon.BackupDir == "" {
		t.Fatalf("the failed place recorded no backup dir (addon %+v): the revert cannot put the old AddOn back", j.Addon)
	}
	if _, err := os.Stat(placedDLL(r)); !os.IsNotExist(err) {
		t.Fatalf("VL.AddOn.dll after the failed place: stat err %v, want absent (no new bytes under the name NT8 loads)", err)
	}
	rc := mustReceipt(t, j, "addon_restore")
	if !rc.OK || rc.Evidence["outcome"] != "restored" || rc.Evidence["backup_dir"] != j.Addon.BackupDir {
		t.Fatalf("addon_restore receipt %+v, want restored from %s", rc, j.Addon.BackupDir)
	}
	// The rig's host only records the restore; the REAL one (OSHost, verify-on-restore
	// against the meta Place wrote) must accept the recorded backup and put the old
	// bytes back.
	if err := (OSHost{}).AddonRestore(r.nt8docs, j.Addon.BackupDir, ""); err != nil {
		t.Fatalf("the real restore refused the recorded backup %s: %v", j.Addon.BackupDir, err)
	}
	if got, err := sha256File(placedDLL(r)); err != nil || got != before {
		t.Fatalf("VL.AddOn.dll after the restore: sha %s (err %v), want the old file %s back", got, err, before)
	}
}

// (14) review mutant X3: the NinjaTrader Documents folder not resolved (for the proof
// check) → owed, never read as "equal".
func TestProofNoAckDocumentsFolderUnresolvedIsOwed(t *testing.T) {
	r := newRig(t, withVerifiedRunningRelease(boxOldBuild))
	logs := captureLog(r)
	writePEDLL(t, placedDLL(r), boxOldBuild, "")
	proveByAck(t, r, boxOldBuild)
	r.w.docsDir = func() (string, error) { return "", errors.New("globs matched no dir with bin/Custom") }
	r.set(func() { r.addonConnected = false; r.nt8Running = false })
	if started, _ := r.runCatchup(t); !started {
		t.Fatalf("the Documents folder is not resolved: want owed\n%s", logs())
	}
	owedLine(t, logs(), "the NinjaTrader Documents folder is not resolved")
}

// (15) A proof file that cannot be READ (here a directory where the file should be) is
// owed (fail closed). A line that does not parse is not a read error: it is skipped with
// a WARN (TestProofTornOrUnknownProofLinesAreSkippedWithAWarning).
func TestProofNoAckUnreadableProofFileIsOwed(t *testing.T) {
	r := newRig(t, withVerifiedRunningRelease(boxOldBuild))
	logs := captureLog(r)
	writePEDLL(t, placedDLL(r), boxOldBuild, "")
	proveByAck(t, r, boxOldBuild)
	if err := os.Rename(proofFile(r), proofFile(r)+".aside"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(proofFile(r), 0o700); err != nil {
		t.Fatal(err)
	}
	r.set(func() { r.addonConnected = false; r.nt8Running = false })
	if started, _ := r.runCatchup(t); !started {
		t.Fatalf("the proof file cannot be read: want owed\n%s", logs())
	}
	owedLine(t, logs(), "the proof records cannot be read")
}
