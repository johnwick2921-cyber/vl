package updaterworker

import (
	"bytes"
	"context"
	"crypto/sha256"
	"debug/pe"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"vl/internal/addonbuild"
	"vl/internal/updaterjob"
	"vl/internal/updaterwire"
)

// ── the placed AddOn, PROVEN (fix/addon-builder-nt8-819-1125 review P1-1, P2-B) ──
//
// With no AddOn ack the updater may skip rebuilding the AddOn only when the file the
// next NinjaTrader start loads (bin\Custom\VL.AddOn.dll) is PROVEN to be a build
// NinjaTrader loaded: an id STRING inside the file is not proof (the read is a byte
// scan, so a truncated or corrupt copy that still carries the id would be "the
// release's build" forever — NinjaTrader cannot load it, so no ack ever comes to
// correct it). The proof is a sha256, recorded in the updater's own state dir
// (<data>/updater/addon-proof.jsonl, append-only):
//
//   - the updater SAW NinjaTrader closed while the placed file held bytes S (a
//     tasklist read "not running" between two reads of the file that both hashed to
//     S): that moment is recorded in <data>/updater/addon-nt8-closed.jsonl (one line
//     each time the observed bytes change). Any NinjaTrader running LATER started
//     after that moment, on the file as it then was;
//   - an AddOn ack with build X is then RECEIVED after that moment (its receipt time
//     is the updater's clock at the read minus the ack's monotonic age), while the
//     placed file, read again, embeds X, is a PE file with a CLR header and hashes to
//     S, and the latest observed closure for that path at or before the ack names S
//     → the updater records {build_id X, sha256 S, path, at, source}. An ack received
//     BEFORE such a moment — from an NT8 that may have loaded other bytes before
//     these were placed (review P2-B) — records nothing;
//   - or a COMPLETED past job placed exactly those bytes (addon_place, job's
//     addon.sha256 == S) and proved the reconnect with build X (addon_reconnect ok,
//     not skipped, acked_build_id X).
//
// Every proof is for ONE NinjaTrader program version (final review P3-1: NinjaTrader
// auto-updated twice in two weeks, 8.1.9.0 on 11-15 and 8.1.9.1 on 11-28): the
// FileVersion of NinjaTrader.Core.dll in the bin folder the build uses, read from the
// file (addonbuild.NT8Version, no Windows program). A proof record carries it
// (nt8_version), a job's addon_place receipt carries the version read at place time,
// and a proof, a past job or the placed-by-a-job rule counts only when that version
// equals the version read NOW. A record or receipt without a version (written before
// this rule) never counts; a version that cannot be read now proves nothing (owed).
//
// The placed file is skipped only when, READ now: it embeds exactly the release's
// build id, it is a PE file with a CLR header whose sections all lie inside the file,
// its sha256 matches a proof for that build and path (or a past job) made under the
// NinjaTrader version read now, no one-time move is owed, and NinjaTrader is NOT
// running (running without an ack, whatever it loaded is unknown). Every failed read
// is "not proven" — the old behaviour (owed).
//
// What this does NOT prove: that NinjaTrader LOADED the file without error (only that
// an AddOn of that build acked from an NT8 that started after those bytes were seen in
// place with NT8 closed); and a file replaced by other bytes and then put back to S
// while NinjaTrader ran, with no closure observed in between, is not detected.

// addonProofName is the proof file in the updater's own dir (<data>/updater/).
const addonProofName = "addon-proof.jsonl"

// addonProof is one proof record: the placed file with this sha256 at this path
// embedded build_id when an ack with build_id arrived.
type addonProof struct {
	BuildID string `json:"build_id"`
	Sha256  string `json:"sha256"`
	Path    string `json:"path"`
	At      string `json:"at"`
	Source  string `json:"source"`
	// NT8Version is the NinjaTrader program version read when the ack proved the
	// bytes ("" in a record written before the version rule: never a proof).
	NT8Version string `json:"nt8_version"`
}

func addonProofPath(dataDir string) string {
	return filepath.Join(dataDir, updaterwire.UpdaterDirName, addonProofName)
}

// placedAddon is what was READ from bin\Custom\VL.AddOn.dll, from ONE read of its bytes
// (the id and the sha256 describe the same bytes). Read is false until the file's bytes
// were read; BuildID is "" when no single id was found. NT8Version is the NinjaTrader
// program version read by the same check ("" until it was read).
type placedAddon struct {
	Path       string
	Read       bool
	BuildID    string
	Sha256     string
	NT8Version string
	bytes      []byte
}

// readNT8Version is the NinjaTrader program version now (w.nt8Version is a test seam;
// nil in production = the FileVersion of NinjaTrader.Core.dll in the bin folder the
// build uses). An empty or failed read is an error.
func (w *Worker) readNT8Version() (string, error) {
	read := w.nt8Version
	if read == nil {
		read = func() (string, error) { return addonbuild.NT8Version(addonExe()) }
	}
	v, err := read()
	if err == nil && strings.TrimSpace(v) == "" {
		err = errors.New("the NinjaTrader version read is empty")
	}
	return strings.TrimSpace(v), err
}

// readPlacedAddon reads the placed AddOn of the NT8 Documents folder docs once.
func readPlacedAddon(docs string) (placedAddon, error) {
	p := placedAddon{Path: filepath.Join(docs, "bin", "Custom", addonDllName)}
	b, err := os.ReadFile(p.Path)
	if err != nil {
		return p, err
	}
	sum := sha256.Sum256(b)
	p.Read, p.Sha256, p.bytes = true, hex.EncodeToString(sum[:]), b
	id, err := addonbuild.BuildIDFromBytes(b)
	if err != nil {
		return p, err
	}
	p.BuildID = id
	return p, nil
}

// comDescriptorDir is IMAGE_DIRECTORY_ENTRY_COM_DESCRIPTOR: the CLR header.
const comDescriptorDir = 14

// checkManagedPE reports why b is not a loadable-looking .NET DLL: not a PE file, no
// CLR header (data directory 14), the CLR header outside every section, or a section
// whose raw data runs past the end of the file (a truncated copy). It is a shape check,
// not a load: only NinjaTrader loading the file (an ack) proves it loads.
func checkManagedPE(b []byte) error {
	f, err := pe.NewFile(bytes.NewReader(b))
	if err != nil {
		return fmt.Errorf("not a PE file: %w", err)
	}
	defer f.Close()
	var dd [16]pe.DataDirectory
	var n uint32
	switch oh := f.OptionalHeader.(type) {
	case *pe.OptionalHeader32:
		dd, n = oh.DataDirectory, oh.NumberOfRvaAndSizes
	case *pe.OptionalHeader64:
		dd, n = oh.DataDirectory, oh.NumberOfRvaAndSizes
	default:
		return errors.New("no optional header")
	}
	clr := dd[comDescriptorDir]
	if n <= comDescriptorDir || clr.VirtualAddress == 0 || clr.Size == 0 {
		return errors.New("no CLR header")
	}
	inSection := false
	for _, s := range f.Sections {
		if end := uint64(s.Offset) + uint64(s.Size); end > uint64(len(b)) {
			return fmt.Errorf("section %s ends at byte %d, past the file's %d bytes (truncated)", s.Name, end, len(b))
		}
		span := s.VirtualSize
		if s.Size > span {
			span = s.Size
		}
		if clr.VirtualAddress >= s.VirtualAddress && uint64(clr.VirtualAddress)+uint64(clr.Size) <= uint64(s.VirtualAddress)+uint64(span) {
			inSection = true
		}
	}
	if !inSection {
		return errors.New("the CLR header lies in no section")
	}
	return nil
}

// resolveDocs is the NT8 Documents folder for the proof check (w.docsDir is a test seam;
// nil in production = addonDocsDir, the folder every AddOn step uses).
func (w *Worker) resolveDocs() (string, error) {
	if w.docsDir != nil {
		return w.docsDir()
	}
	return addonDocsDir()
}

// placedAddonProven answers, when there is NO AddOn ack, whether the placed AddOn is
// already the build want AND proven (see the block comment above). ok is true
// only when every check passes; why names the first one that did not. got is what was
// READ (got.Read false when the file's bytes were never read); proof names the proof.
// onlyProofMissing is true when EVERY check passed except the proof (the file is the
// release's build, a .NET DLL, no move owed, NinjaTrader closed, its version read, the
// records read) —
// the one state the catch-up's placed-by-a-job rule (review P3-1) may act on.
// With NinjaTrader seen closed, the closure is recorded for the placed bytes
// (observeNT8Closed), so a later ack can prove them.
func (w *Worker) placedAddonProven(ctx context.Context, want, source string) (got placedAddon, proof string, ok bool, why string, onlyProofMissing bool) {
	if !validBuildID(want) {
		return got, "", false, fmt.Sprintf("the release names no build id to compare (%q)", want), false
	}
	docs, err := w.resolveDocs()
	if err != nil {
		return got, "", false, fmt.Sprintf("the NinjaTrader Documents folder is not resolved: %v", err), false
	}
	got, err = readPlacedAddon(docs)
	if err != nil {
		return got, "", false, fmt.Sprintf("the placed %s cannot be read: %v", got.Path, err), false
	}
	if !validBuildID(got.BuildID) {
		return got, "", false, fmt.Sprintf("the placed %s carries no build id", got.Path), false
	}
	if got.BuildID != want {
		return got, "", false, fmt.Sprintf("the placed %s embeds build %q", got.Path, got.BuildID), false
	}
	if err := checkManagedPE(got.bytes); err != nil {
		return got, "", false, fmt.Sprintf("the placed %s is not a .NET DLL: %v", got.Path, err), false
	}
	if migrate, merr := addonMigrationNeeded(docs); merr != nil {
		return got, "", false, fmt.Sprintf("the one-time move check failed: %v", merr), false
	} else if migrate {
		return got, "", false, "NinjaTrader.Custom.dll still holds the AddOn type (the one-time move is owed)", false
	}
	running, rerr := newNT8Restart(w.winSeam(), addonExe(), w.host.Sleep).isRunning(ctx)
	if rerr != nil {
		return got, "", false, fmt.Sprintf("whether NinjaTrader is running could not be read: %v", rerr), false
	}
	if running {
		return got, "", false, "NinjaTrader is running without an AddOn ack (open, its AddOn not linked): what it loaded is unknown", false
	}
	w.observeNT8Closed(docs, got, w.host.Now(), source)
	ver, verr := w.readNT8Version()
	if verr != nil {
		return got, "", false, fmt.Sprintf("the NinjaTrader version cannot be read (a proof holds only for the version it was made under): %v", verr), false
	}
	got.NT8Version = ver
	proof, err = w.addonProofFor(got)
	if err != nil {
		return got, "", false, fmt.Sprintf("the proof records cannot be read: %v", err), false
	}
	if proof == "" {
		return got, "", false, fmt.Sprintf("no AddOn ack ever proved NinjaTrader loaded the placed %s (sha256 %s, build %q) under NinjaTrader %s, the version now", got.Path, got.Sha256, got.BuildID, ver), true
	}
	return got, proof, true, "", false
}

// addonProofFor returns the proof for the placed file p ("" when there is none): a proof
// record with the same build, sha256, path and NinjaTrader version (p.NT8Version, read
// now; a record without one never matches), else a completed past job that placed
// these bytes under that version and proved the reconnect with this build. A proof
// file that exists but
// cannot be read is an error (fail closed); a line that does not parse is skipped with
// a WARN; no proof file is no records.
func (w *Worker) addonProofFor(p placedAddon) (string, error) {
	recs, err := w.readAddonProofs()
	if err != nil {
		return "", err
	}
	if p.NT8Version == "" {
		return "", nil // no version read: nothing can match
	}
	for _, r := range recs {
		if r.BuildID == p.BuildID && r.Sha256 == p.Sha256 && r.Path == p.Path && r.NT8Version == p.NT8Version {
			return fmt.Sprintf("proof record under NinjaTrader %s: %s at %s", r.NT8Version, r.Source, r.At), nil
		}
	}
	jobs, _, err := updaterjob.ListTolerant(w.dataDir())
	if err != nil {
		return "", fmt.Errorf("the job files: %w", err)
	}
	for _, j := range jobs {
		if jobProvedAddon(j, p) {
			return "job " + j.JobID + " placed these bytes under NinjaTrader " + p.NT8Version + " and proved the reconnect", nil
		}
	}
	return "", nil
}

// jobProvedAddon: a COMPLETE job whose AddOn sha256 is p's, with an ok addon_place that
// was not skipped and recorded p's NinjaTrader version (nt8_version), and an ok
// addon_reconnect that was not skipped and acked p's build.
func jobProvedAddon(j updaterjob.Job, p placedAddon) bool {
	if j.State != updaterjob.StateComplete || j.Addon == nil || j.Addon.Sha256 == "" || j.Addon.Sha256 != p.Sha256 {
		return false
	}
	placed, reconnected := false, false
	for _, rc := range j.Receipts {
		switch rc.Step {
		case "addon_place":
			placed = rc.OK && rc.Evidence["skipped"] == "" && p.NT8Version != "" && rc.Evidence["nt8_version"] == p.NT8Version
		case "addon_reconnect":
			reconnected = rc.OK && rc.Evidence["skipped"] == "" && rc.Evidence["acked_build_id"] == p.BuildID
		}
	}
	return placed && reconnected
}

// readAddonProofs reads every proof record. A line that does not parse (a torn last
// line from a crash mid-append, a field this reader does not know) is SKIPPED with a
// WARN — review P3-2: one bad line must not disable every proof forever. A file that
// cannot be READ is an error (fail closed: owed).
func (w *Worker) readAddonProofs() ([]addonProof, error) {
	var out []addonProof
	err := w.readJSONLines(addonProofPath(w.dataDir()), func(line []byte) bool {
		var r addonProof
		if json.Unmarshal(line, &r) != nil || !validBuildID(r.BuildID) || r.Sha256 == "" || r.Path == "" {
			return false
		}
		out = append(out, r)
		return true
	})
	return out, err
}

// readJSONLines feeds every non-empty line of p to take (false = the line is not a
// record: skipped with a WARN naming the file and the line). No file is no lines.
func (w *Worker) readJSONLines(p string, take func([]byte) bool) error {
	b, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for i, line := range strings.Split(string(b), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		if !take([]byte(line)) {
			w.logf("updater: WARN %s line %d is not a record — skipped (a torn write or another format): %s", p, i+1, clipText(line))
		}
	}
	return nil
}

// appendJSONLine appends v as ONE line with ONE O_APPEND write (the file is
// append-only: never rewritten). When the file does not end in a newline (a torn
// last line from a crash mid-write) the write starts with one, so the new record is
// a line of its own and the torn one stays as it was.
func appendJSONLine(p string, v any) error {
	line, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_APPEND|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	buf := append(line, '\n')
	if st, serr := f.Stat(); serr == nil && st.Size() > 0 {
		last := make([]byte, 1)
		if _, rerr := f.ReadAt(last, st.Size()-1); rerr != nil {
			_ = f.Close()
			return rerr
		}
		if last[0] != '\n' {
			buf = append([]byte{'\n'}, buf...)
		}
	}
	if _, err := f.Write(buf); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// ── observed closures (review P2-B) ──

// addonClosedName is the observed-closure file in the updater's own dir.
const addonClosedName = "addon-nt8-closed.jsonl"

// addonClosed is one observed closure: NinjaTrader was seen NOT running at
// closed_at while the placed file at path hashed to sha256.
type addonClosed struct {
	Sha256   string `json:"sha256"`
	Path     string `json:"path"`
	ClosedAt string `json:"closed_at"`
	Source   string `json:"source"`
}

func addonClosedPath(dataDir string) string {
	return filepath.Join(dataDir, updaterwire.UpdaterDirName, addonClosedName)
}

// readAddonClosures reads every observed closure (tolerant, as readAddonProofs).
func (w *Worker) readAddonClosures() ([]addonClosed, error) {
	var out []addonClosed
	err := w.readJSONLines(addonClosedPath(w.dataDir()), func(line []byte) bool {
		var c addonClosed
		if json.Unmarshal(line, &c) != nil || c.Sha256 == "" || c.Path == "" {
			return false
		}
		if _, err := time.Parse(time.RFC3339Nano, c.ClosedAt); err != nil {
			return false
		}
		out = append(out, c)
		return true
	})
	return out, err
}

// observeNT8Closed records that NinjaTrader was seen NOT running at closedAt (taken
// right AFTER the tasklist read that said so) while the placed file held before's
// bytes: the file is read AGAIN now, and only when it still hashes the same is the
// closure recorded (the file held those bytes across the moment NT8 was not running).
// A line is appended only when the latest closure for that path names other bytes.
// Every failure is logged and records nothing (no closure = no proof: fail closed).
func (w *Worker) observeNT8Closed(docs string, before placedAddon, closedAt time.Time, source string) {
	if !before.Read {
		return
	}
	again, err := readPlacedAddon(docs)
	if !again.Read {
		w.logf("updater: NinjaTrader closure not recorded — the placed AddOn could not be read again: %v", err)
		return
	}
	if again.Sha256 != before.Sha256 {
		w.logf("updater: NinjaTrader closure not recorded — the placed %s changed while it was checked (sha256 %s → %s)", again.Path, before.Sha256, again.Sha256)
		return
	}
	cls, err := w.readAddonClosures()
	if err != nil {
		w.logf("updater: NinjaTrader closure not recorded — %v", err)
		return
	}
	for i := len(cls) - 1; i >= 0; i-- {
		if cls[i].Path == again.Path {
			if cls[i].Sha256 == again.Sha256 {
				return // already the latest closure for these bytes
			}
			break
		}
	}
	c := addonClosed{Sha256: again.Sha256, Path: again.Path, ClosedAt: closedAt.UTC().Format(time.RFC3339Nano), Source: source}
	if err := appendJSONLine(addonClosedPath(w.dataDir()), c); err != nil {
		w.logf("updater: NinjaTrader closure not recorded — %v", err)
		return
	}
	w.logf("updater: NinjaTrader seen closed at %s with the placed %s holding sha256 %s (%s): an AddOn ack received after this can prove those bytes", c.ClosedAt, c.Path, c.Sha256, source)
}

// observeNT8ClosedNow reads the placed file, asks whether NinjaTrader is running and,
// when it is not, records the closure (observeNT8Closed). Used where the updater
// itself has just stopped NinjaTrader (the restart step, before the start) or has
// just placed the file with NinjaTrader closed (the catch-up's place).
func (w *Worker) observeNT8ClosedNow(ctx context.Context, source string) {
	docs, err := w.resolveDocs()
	if err != nil {
		return
	}
	before, _ := readPlacedAddon(docs)
	if !before.Read {
		return
	}
	running, rerr := newNT8Restart(w.winSeam(), addonExe(), w.host.Sleep).isRunning(ctx)
	if rerr != nil || running {
		w.logf("updater: NinjaTrader closure not recorded (%s) — running %v, probe error %v", source, running, rerr)
		return
	}
	w.observeNT8Closed(docs, before, w.host.Now(), source)
}

// jobPlacedUnproven (review P3-1) returns the id of a COMPLETE job that verified and
// placed exactly the placed bytes p (its addon.sha256, an ok addon_place that was not
// skipped) for the expected build want, under the NinjaTrader version read now
// (p.NT8Version: the addon_place receipt's nt8_version; final review P3-1) ("" when
// there is none). It is NOT a proof that
// NinjaTrader loaded them: it only stops the catch-up from rebuilding and re-placing
// the same release at every updater start while no ack has come.
func (w *Worker) jobPlacedUnproven(p placedAddon, want string) (string, error) {
	jobs, _, err := updaterjob.ListTolerant(w.dataDir())
	if err != nil {
		return "", err
	}
	for i := len(jobs) - 1; i >= 0; i-- {
		if w.jobPlacedThese(jobs[i], p, want) {
			return jobs[i].JobID, nil
		}
	}
	return "", nil
}

// jobPlacedThese: j is COMPLETE, its expected build is want, its addon.sha256 is p's,
// and it has an ok addon_place that was not skipped and recorded p's NinjaTrader
// version (a receipt without nt8_version, or another version, does not count).
func (w *Worker) jobPlacedThese(j updaterjob.Job, p placedAddon, want string) bool {
	if j.State != updaterjob.StateComplete || j.Addon == nil || j.Addon.Sha256 == "" || j.Addon.Sha256 != p.Sha256 || !validBuildID(want) || w.wantAddonBuild(j) != want {
		return false
	}
	if p.NT8Version == "" {
		return false
	}
	for _, rc := range j.Receipts {
		if rc.Step == "addon_place" && rc.OK && rc.Evidence["skipped"] == "" && rc.Evidence["nt8_version"] == p.NT8Version {
			return true
		}
	}
	return false
}

// noteAddonAck records a proof when an AddOn ack a (the current connection's, read
// from the bot at readAt on the updater's clock) names a valid build, the placed file,
// read now, embeds that build and is a PE file with a CLR header, AND the ack was
// received at or after the latest moment NinjaTrader was seen closed with exactly these
// bytes placed (review P2-B: an ack from an NT8 that started before — which may have
// loaded other bytes of the same build — proves nothing about these). The receipt time
// is readAt minus the ack's MONOTONIC age (never the rendered wall time); readAt is
// taken BEFORE the read, so it errs early (fewer proofs, never more). The record
// carries the NinjaTrader version read now; a version that cannot be read records
// nothing. It never changes a decision; a record that is not written is logged.
func (w *Worker) noteAddonAck(a *AckView, readAt time.Time, source string) {
	if a == nil || !validBuildID(a.BuildID) {
		return
	}
	docs, err := w.resolveDocs()
	if err != nil {
		return
	}
	p, err := readPlacedAddon(docs)
	if err != nil || p.BuildID != a.BuildID {
		return // not the acked build on disk: nothing proven about this file
	}
	if err := checkManagedPE(p.bytes); err != nil {
		w.logf("updater: addon proof not recorded — the placed %s embeds the acked build %q but is not a .NET DLL: %v", p.Path, a.BuildID, err)
		return
	}
	if a.AgeMs < 0 {
		w.logf("updater: addon proof not recorded — the ack's age %d ms is not a receipt time", a.AgeMs)
		return
	}
	received := readAt.Add(-time.Duration(a.AgeMs) * time.Millisecond)
	ver, verr := w.readNT8Version()
	if verr != nil {
		w.logf("updater: addon proof not recorded — the NinjaTrader version cannot be read (a proof holds only for the version it was made under): %v", verr)
		return
	}
	recs, err := w.readAddonProofs()
	if err != nil {
		w.logf("updater: addon proof not recorded — %v", err)
		return
	}
	for _, r := range recs {
		if r.BuildID == p.BuildID && r.Sha256 == p.Sha256 && r.Path == p.Path && r.NT8Version == ver {
			return // already on record
		}
	}
	cls, err := w.readAddonClosures()
	if err != nil {
		w.logf("updater: addon proof not recorded — %v", err)
		return
	}
	var seen *addonClosed
	for i := range cls {
		at, _ := time.Parse(time.RFC3339Nano, cls[i].ClosedAt)
		if cls[i].Path == p.Path && !at.After(received) {
			seen = &cls[i] // the latest closure at or before the ack (file order = time order)
		}
	}
	if seen == nil || seen.Sha256 != p.Sha256 {
		last := "never"
		if seen != nil {
			last = fmt.Sprintf("last seen closed at %s with sha256 %s", seen.ClosedAt, seen.Sha256)
		}
		w.logf("updater: addon proof not recorded — the ack of build %q (received %s) was not received after NinjaTrader was seen closed with the placed %s holding these bytes (sha256 %s; %s): it may come from an NT8 that loaded other bytes", a.BuildID, received.UTC().Format(time.RFC3339Nano), p.Path, p.Sha256, last)
		return
	}
	rec := addonProof{BuildID: p.BuildID, Sha256: p.Sha256, Path: p.Path, At: w.host.Now().Format(time.RFC3339), NT8Version: ver,
		Source: fmt.Sprintf("%s: ack build %s accept_seq %d received %s, after NinjaTrader was seen closed at %s with these bytes (%s)", source, a.BuildID, a.AcceptSeq, received.UTC().Format(time.RFC3339Nano), seen.ClosedAt, seen.Source)}
	if err := appendJSONLine(addonProofPath(w.dataDir()), rec); err != nil {
		w.logf("updater: addon proof not recorded — %v", err)
		return
	}
	w.logf("updater: addon proof recorded — the AddOn acks build %q and the placed %s (sha256 %s) embeds it, received after NinjaTrader was seen closed with these bytes, under NinjaTrader %s (%s)", rec.BuildID, rec.Path, rec.Sha256, rec.NT8Version, source)
}
