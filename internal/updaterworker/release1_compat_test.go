package updaterworker

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"vl/internal/updaterjob"
	"vl/internal/updaterjob/release1schema"
)

// ── fix/addon-builder-nt8-819-1125 review P1-A: Release 1 reads every job file ──
//
// Release 1 (c6f9c0663, LIVE) decodes job files strictly (unknown keys refused at
// every depth, canonical bytes). A key this branch adds to a persisted job breaks it:
// after a rollback its start sweep fails on a non-terminal job (vl-updater serve
// exits: Updates dead) and its bot 404s the job. So EVERY job file a rig leaves
// behind — every test in this package, every state and every NT8 decision path they
// reach — is read with Release 1's reader at the rig's cleanup
// (checkRelease1ReadsJobFiles, mounted in newRig), and the named paths below are
// checked explicitly.
//
// VL_R1_DUMP=<dir> also copies every such job file there, so the gate can run
// c6f9c0663's REAL updaterjob.Read/ListTolerant over them.

// checkRelease1ReadsJobFiles fails t for any job file under data that THIS branch's
// reader accepts (so: one this branch's writer wrote or accepted — a test's planted
// corrupt file is not one) and Release 1's reader refuses.
func checkRelease1ReadsJobFiles(t *testing.T, data string) {
	t.Helper()
	ents, err := os.ReadDir(filepath.Join(data, "updater", "jobs"))
	if err != nil {
		return // no jobs dir: nothing written
	}
	for _, e := range ents {
		id, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		if _, err := updaterjob.Read(data, id); err != nil {
			continue // not a file this branch's reader accepts
		}
		b, err := os.ReadFile(filepath.Join(data, "updater", "jobs", e.Name()))
		if err != nil {
			t.Errorf("job %s: %v", id, err)
			continue
		}
		if err := release1schema.Check(b); err != nil {
			t.Errorf("job %s written by this branch is refused by Release 1's reader (c6f9c0663): %v\n%s", id, err, b)
		}
		if dir := os.Getenv("VL_R1_DUMP"); dir != "" {
			name := regexp.MustCompile(`[^A-Za-z0-9_.-]+`).ReplaceAllString(t.Name(), "_") + "--" + e.Name()
			if f, err := os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600); err == nil {
				_, _ = f.Write(b)
				_ = f.Close()
			}
		}
	}
}

func r1Check(t *testing.T, r *rig, what string) {
	t.Helper()
	n := 0
	ents, _ := os.ReadDir(filepath.Join(r.data, "updater", "jobs"))
	for _, e := range ents {
		id, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(r.data, "updater", "jobs", e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if err := release1schema.Check(b); err != nil {
			t.Fatalf("%s: job %s is refused by Release 1's reader: %v\n%s", what, id, err, b)
		}
		n++
	}
	if n == 0 {
		t.Fatalf("%s: no job file was written", what)
	}
}

// Every NT8 decision path of an install, and the catch-up's, writes job files Release 1
// reads — including the nt8_absent path that READ the placed AddOn and skipped the
// build on a proof (the path whose placed_* keys broke Release 1).
func TestRelease1ReadsEveryNT8DecisionPathJobFile(t *testing.T) {
	t.Run("install NT8 closed, C# changed, placed AddOn proven: skipped", func(t *testing.T) {
		r := newRig(t, withNT8Down(absentDown), withCSChanged())
		writePEDLL(t, placedDLL(r), boxNewBuild, "")
		writeProofRecord(t, r, boxNewBuild)
		writeClosedRecord(t, r)
		j := r.runToEnd(t)
		if j.NT8 == nil || j.NT8.Decision != updaterjob.NT8Skipped || mustReceipt(t, j, "nt8").Evidence["placed_sha256"] == "" {
			t.Fatalf("nt8 %+v: want the proven skip with placed_sha256 in the receipt", j.NT8)
		}
		r1Check(t, r, "absent + placed proven")
	})
	t.Run("install NT8 closed, C# changed, placed AddOn not proven: built", func(t *testing.T) {
		r := newRig(t, withNT8Down(absentDown), withCSChanged())
		writePEDLL(t, placedDLL(r), boxNewBuild, "")
		j := r.runToEnd(t)
		if j.NT8 == nil || j.NT8.Decision != updaterjob.NT8Updated {
			t.Fatalf("nt8 %+v: want built", j.NT8)
		}
		r1Check(t, r, "absent + placed not proven")
	})
	t.Run("install NT8 closed, C# unchanged", func(t *testing.T) {
		r := newRig(t, withNT8Down(absentDown))
		r.runToEnd(t)
		r1Check(t, r, "absent, C# unchanged")
	})
	t.Run("install NT8 open, C# changed", func(t *testing.T) {
		r := newRig(t, withCSChanged())
		r.runToEnd(t)
		r1Check(t, r, "open, C# changed")
	})
	t.Run("catch-up NT8 open", func(t *testing.T) {
		r := newRig(t, withStaleAddon())
		if started, _ := r.runCatchup(t); !started {
			t.Fatal("no catch-up")
		}
		r1Check(t, r, "catch-up NT8 open")
	})
	t.Run("catch-up NT8 closed", func(t *testing.T) {
		r := newRig(t, withVerifiedRunningRelease(boxOldBuild))
		r.set(func() { r.addonConnected = false; r.nt8Running = false })
		if started, _ := r.runCatchup(t); !started {
			t.Fatal("no catch-up")
		}
		r1Check(t, r, "catch-up NT8 closed")
	})
	t.Run("catch-up deferred: NT8 running without an ack", func(t *testing.T) {
		r := newRig(t, withVerifiedRunningRelease(boxOldBuild))
		r.set(func() { r.addonConnected = false; r.nt8Running = true })
		if started, _ := r.runCatchup(t); !started {
			t.Fatal("no catch-up")
		}
		r1Check(t, r, "catch-up deferred")
	})
}
