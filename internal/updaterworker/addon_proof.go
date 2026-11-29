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

// ── the placed AddOn, PROVEN loaded (fix/addon-builder-nt8-819-1125 review P1-1) ──
//
// With no AddOn ack the updater may skip rebuilding the AddOn only when the file the
// next NinjaTrader start loads (bin\Custom\VL.AddOn.dll) is PROVEN to be a build
// NinjaTrader already loaded: an id STRING inside the file is not proof (the read is a
// byte scan, so a truncated or corrupt copy that still carries the id would be "the
// release's build" forever — NinjaTrader cannot load it, so no ack ever comes to
// correct it). The proof is a sha256:
//
//   - an AddOn ack (the current connection's maintenance ack) with build X arrived
//     while the placed file embedded X, was a PE file with a CLR header, and hashed to
//     S → the updater records {build_id X, sha256 S, path, at, source} in its own state
//     dir (<data>/updater/addon-proof.jsonl, append-only, one line per new file);
//   - or a COMPLETED past job placed exactly those bytes (addon_place, job's
//     addon.sha256 == S) and proved the reconnect with build X (addon_reconnect ok,
//     not skipped, acked_build_id X).
//
// The placed file is skipped only when, READ now: it embeds exactly the release's
// build id, it is a PE file with a CLR header whose sections all lie inside the file,
// its sha256 matches a proof for that build and path (or a past job), no one-time
// move is owed, and NinjaTrader is NOT running (running without an ack, whatever it
// loaded is unknown). Every failed read is "not proven" — the old behaviour (owed).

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
}

func addonProofPath(dataDir string) string {
	return filepath.Join(dataDir, updaterwire.UpdaterDirName, addonProofName)
}

// placedAddon is what was READ from bin\Custom\VL.AddOn.dll, from ONE read of its bytes
// (the id and the sha256 describe the same bytes). Read is false until the file's bytes
// were read; BuildID is "" when no single id was found.
type placedAddon struct {
	Path    string
	Read    bool
	BuildID string
	Sha256  string
	bytes   []byte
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
// already the build want AND proven loaded (see the block comment above). ok is true
// only when every check passes; why names the first one that did not. got is what was
// READ (got.Read false when the file's bytes were never read); proof names the proof.
func (w *Worker) placedAddonProven(ctx context.Context, want string) (got placedAddon, proof string, ok bool, why string) {
	if !validBuildID(want) {
		return got, "", false, fmt.Sprintf("the release names no build id to compare (%q)", want)
	}
	docs, err := w.resolveDocs()
	if err != nil {
		return got, "", false, fmt.Sprintf("the NinjaTrader Documents folder is not resolved: %v", err)
	}
	got, err = readPlacedAddon(docs)
	if err != nil {
		return got, "", false, fmt.Sprintf("the placed %s cannot be read: %v", got.Path, err)
	}
	if !validBuildID(got.BuildID) {
		return got, "", false, fmt.Sprintf("the placed %s carries no build id", got.Path)
	}
	if got.BuildID != want {
		return got, "", false, fmt.Sprintf("the placed %s embeds build %q", got.Path, got.BuildID)
	}
	if err := checkManagedPE(got.bytes); err != nil {
		return got, "", false, fmt.Sprintf("the placed %s is not a .NET DLL: %v", got.Path, err)
	}
	if migrate, merr := addonMigrationNeeded(docs); merr != nil {
		return got, "", false, fmt.Sprintf("the one-time move check failed: %v", merr)
	} else if migrate {
		return got, "", false, "NinjaTrader.Custom.dll still holds the AddOn type (the one-time move is owed)"
	}
	running, rerr := newNT8Restart(w.winSeam(), addonExe(), w.host.Sleep).isRunning(ctx)
	if rerr != nil {
		return got, "", false, fmt.Sprintf("whether NinjaTrader is running could not be read: %v", rerr)
	}
	if running {
		return got, "", false, "NinjaTrader is running without an AddOn ack (open, its AddOn not linked): what it loaded is unknown"
	}
	proof, err = w.addonProofFor(got)
	if err != nil {
		return got, "", false, fmt.Sprintf("the proof records cannot be read: %v", err)
	}
	if proof == "" {
		return got, "", false, fmt.Sprintf("no AddOn ack ever proved NinjaTrader loaded the placed %s (sha256 %s, build %q)", got.Path, got.Sha256, got.BuildID)
	}
	return got, proof, true, ""
}

// addonProofFor returns the proof for the placed file p ("" when there is none): a proof
// record with the same build, sha256 and path, else a completed past job that placed
// these bytes and proved the reconnect with this build. A proof file that exists but
// does not read or parse is an error (fail closed); no proof file is no records.
func (w *Worker) addonProofFor(p placedAddon) (string, error) {
	recs, err := readAddonProofs(w.dataDir())
	if err != nil {
		return "", err
	}
	for _, r := range recs {
		if r.BuildID == p.BuildID && r.Sha256 == p.Sha256 && r.Path == p.Path {
			return fmt.Sprintf("proof record: %s at %s", r.Source, r.At), nil
		}
	}
	jobs, _, err := updaterjob.ListTolerant(w.dataDir())
	if err != nil {
		return "", fmt.Errorf("the job files: %w", err)
	}
	for _, j := range jobs {
		if jobProvedAddon(j, p) {
			return "job " + j.JobID + " placed these bytes and proved the reconnect", nil
		}
	}
	return "", nil
}

// jobProvedAddon: a COMPLETE job whose AddOn sha256 is p's, with an ok addon_place that
// was not skipped and an ok addon_reconnect that was not skipped and acked p's build.
func jobProvedAddon(j updaterjob.Job, p placedAddon) bool {
	if j.State != updaterjob.StateComplete || j.Addon == nil || j.Addon.Sha256 == "" || j.Addon.Sha256 != p.Sha256 {
		return false
	}
	placed, reconnected := false, false
	for _, rc := range j.Receipts {
		switch rc.Step {
		case "addon_place":
			placed = rc.OK && rc.Evidence["skipped"] == ""
		case "addon_reconnect":
			reconnected = rc.OK && rc.Evidence["skipped"] == "" && rc.Evidence["acked_build_id"] == p.BuildID
		}
	}
	return placed && reconnected
}

// readAddonProofs reads every proof record (strict: one JSON object per line).
func readAddonProofs(dataDir string) ([]addonProof, error) {
	b, err := os.ReadFile(addonProofPath(dataDir))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []addonProof
	for i, line := range strings.Split(string(b), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		dec := json.NewDecoder(strings.NewReader(line))
		dec.DisallowUnknownFields()
		var r addonProof
		if err := dec.Decode(&r); err != nil {
			return nil, fmt.Errorf("%s line %d: %w", addonProofPath(dataDir), i+1, err)
		}
		out = append(out, r)
	}
	return out, nil
}

// noteAddonAck records a proof when an AddOn ack a (the current connection's) names a
// valid build and the placed file, read now, embeds that build and is a PE file with a
// CLR header. It never changes a decision; a record that cannot be written is logged.
func (w *Worker) noteAddonAck(a *AckView, source string) {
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
	recs, err := readAddonProofs(w.dataDir())
	if err != nil {
		w.logf("updater: addon proof not recorded — %v", err)
		return
	}
	for _, r := range recs {
		if r.BuildID == p.BuildID && r.Sha256 == p.Sha256 && r.Path == p.Path {
			return // already on record
		}
	}
	rec := addonProof{BuildID: p.BuildID, Sha256: p.Sha256, Path: p.Path, At: w.host.Now().Format(time.RFC3339),
		Source: fmt.Sprintf("%s: ack build %s accept_seq %d received %s", source, a.BuildID, a.AcceptSeq, orNA(a.Received))}
	if err := appendAddonProof(w.dataDir(), rec); err != nil {
		w.logf("updater: addon proof not recorded — %v", err)
		return
	}
	w.logf("updater: addon proof recorded — the AddOn acks build %q and the placed %s (sha256 %s) embeds it (%s)", rec.BuildID, rec.Path, rec.Sha256, source)
}

// appendAddonProof appends one record line (the file is append-only: never rewritten).
func appendAddonProof(dataDir string, r addonProof) error {
	line, err := json.Marshal(r)
	if err != nil {
		return err
	}
	p := addonProofPath(dataDir)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(append(line, '\n')); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}
