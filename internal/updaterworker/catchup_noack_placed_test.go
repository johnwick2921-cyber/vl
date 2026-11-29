package updaterworker

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"vl/internal/addonbuild"
	"vl/internal/updaterjob"
)

// ── owner order 2026-11-28: the Update must not need NinjaTrader open ────────
//
// With NO maintenance ack (NinjaTrader closed, or open with its AddOn not linked
// yet) the updater used to treat the AddOn as owed and rebuild + re-place it at
// every start, even when the placed VL.AddOn.dll already embedded the verified
// release's signed addon.build_id. Now the placed file is read: the SAME id, PROVEN
// loaded (addon_proof_test.go: a PE file with a CLR header whose sha256 an earlier
// AddOn ack recorded, NinjaTrader not running) → not owed (no build, no place, one
// log line naming both ids). A missing, unreadable, older, newer, unrankable or
// unproven placed file, or NinjaTrader running without an ack, keeps today's
// behaviour, and so does every case WITH an ack. Every test drives the production call sites: the
// worker's catch-up decision (maybeStartCatchup → catchupStatus, the same call
// Worker.Start and the runner's finished() make), Worker.Start itself, and the
// install's real runner (decideNT8 → decideNT8Absent).

// builderRuns counts every AddOn builder run (the ps1 build, the Custom.dll rebuild
// and the dotnet fallback) through the Windows seam; safe for the runner goroutine.
func builderRuns(r *rig) func() int {
	var mu sync.Mutex
	n := 0
	prev := r.w.runWin
	r.w.runWin = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if (strings.Contains(name, "powershell") && winFlag(args, "-Out") != "") || strings.Contains(name, "dotnet") {
			mu.Lock()
			n++
			mu.Unlock()
		}
		return prev(ctx, name, args...)
	}
	return func() int {
		mu.Lock()
		defer mu.Unlock()
		return n
	}
}

// captureLog gives the rig a FRESH worker (r.newWorker: the same dirs, box and app)
// whose log lines are kept under their own mutex, so a runner goroutine may log while
// the test reads. Call it right after newRig, before any other seam is wrapped.
func captureLog(r *rig) func() string {
	var mu sync.Mutex
	var b strings.Builder
	r.cfg.Logf = func(format string, a ...any) {
		mu.Lock()
		defer mu.Unlock()
		fmt.Fprintf(&b, format+"\n", a...)
	}
	r.w = r.newWorker()
	return func() string {
		mu.Lock()
		defer mu.Unlock()
		return b.String()
	}
}

func readPlacedID(p string) (string, error) { return addonbuild.BuildIDFromDLL(p) }

func placedDLL(r *rig) string { return filepath.Join(r.nt8docs, "bin", "Custom", addonDllName) }

func fileSHA(t *testing.T, p string) string {
	t.Helper()
	s, err := sha256File(p)
	if err != nil {
		t.Fatalf("sha256 %s: %v", p, err)
	}
	return s
}

// noAckLine is the log line a skipped catch-up writes: it names the placed file's id
// and the verified release's id.
func noAckSkipLine(id string) []string {
	return []string{"catch-up not owed", `the placed AddOn embeds build "` + id + `"`, `the verified release's addon.build_id is "` + id + `"`}
}

// (a) no ack + NinjaTrader closed + the placed DLL is the verified release's build,
// proven by an earlier ack → NOT owed: no job, no builder run, the placed file
// untouched, one log line naming both ids. (NinjaTrader open with its AddOn not linked
// is owed: TestProofNoAckNT8RunningIsOwedEvenWhenProven.)
func TestCatchupNoAckPlacedEqualIsNotOwed(t *testing.T) {
	for _, linked := range []string{"NT8 closed"} {
		t.Run(linked, func(t *testing.T) {
			r := newRig(t, withVerifiedRunningRelease(boxOldBuild))
			logs := captureLog(r)
			writePEDLL(t, placedDLL(r), boxOldBuild, "")
			proveByAck(t, r, boxOldBuild)
			before := fileSHA(t, placedDLL(r))
			r.set(func() {
				r.addonConnected = false // no hello, so no ack
				r.nt8Running = false
			})
			builds := builderRuns(r)
			started, j := r.runCatchup(t)
			r.noViolations(t)
			if started {
				t.Fatalf("no ack and the placed DLL is the release's proven build %q: a catch-up was started (%s, error %q)", boxOldBuild, j.State, j.Error)
			}
			if n := builds(); n != 0 {
				t.Fatalf("%d builder runs, want 0", n)
			}
			if after := fileSHA(t, placedDLL(r)); after != before {
				t.Fatalf("the placed DLL changed (sha %s → %s), want it untouched", before, after)
			}
			for _, want := range noAckSkipLine(boxOldBuild) {
				if !strings.Contains(logs(), want) {
					t.Fatalf("the log does not say %q:\n%s", want, logs())
				}
			}
		})
	}
}

// (a, worker start) the same, through Worker.Start: no catch-up job is written.
func TestWorkerStartNoAckPlacedEqualStartsNoCatchup(t *testing.T) {
	r := newRig(t, withVerifiedRunningRelease(boxOldBuild))
	logs := captureLog(r)
	writePEDLL(t, placedDLL(r), boxOldBuild, "")
	proveByAck(t, r, boxOldBuild)
	before := fileSHA(t, placedDLL(r))
	r.set(func() { r.addonConnected = false; r.nt8Running = false })
	builds := builderRuns(r)
	if _, err := r.w.Start(t.Context()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	jobs, _, err := updaterjob.ListTolerant(r.data)
	if err != nil {
		t.Fatal(err)
	}
	for _, j := range jobs {
		if j.Catchup {
			t.Fatalf("Start wrote catch-up job %s although the placed DLL is the release's build", j.JobID)
		}
	}
	if n := builds(); n != 0 {
		t.Fatalf("%d builder runs, want 0", n)
	}
	if after := fileSHA(t, placedDLL(r)); after != before {
		t.Fatalf("the placed DLL changed")
	}
	for _, want := range noAckSkipLine(boxOldBuild) {
		if !strings.Contains(logs(), want) {
			t.Fatalf("the log does not say %q:\n%s", want, logs())
		}
	}
}

// (b, c, d) no ack + the placed DLL is missing, older, or unreadable → owed, exactly as
// before: the catch-up builds, places the release's build, and completes (no restart).
func TestCatchupNoAckPlacedNotTheReleaseIsStillOwed(t *testing.T) {
	for _, c := range []struct {
		name  string
		place func(t *testing.T, p string)
	}{
		{"missing", func(*testing.T, string) {}},
		{"older", func(t *testing.T, p string) { writeFakeDLL(t, p, "2026-09-01-a") }},
		{"no build id", func(t *testing.T, p string) { writeFile(t, p, "MZ garbage, no id inside\n") }},
		{"two distinct ids (unreadable)", func(t *testing.T, p string) {
			writeFile(t, p, "VL_BUILD_ID=\""+boxOldBuild+"\"\nVL_BUILD_ID=\"2026-09-01-a\"\n")
		}},
		{"a directory, not a file", func(t *testing.T, p string) {
			if err := os.MkdirAll(p, 0o755); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, withVerifiedRunningRelease(boxOldBuild))
			logs := captureLog(r)
			c.place(t, placedDLL(r))
			// NT8 closed: no hello and no process (review P2-B: the catch-up's place
			// re-checks the process and defers under a running NT8).
			r.set(func() { r.addonConnected = false; r.nt8Running = false })
			starts := startCount(r) // startCount replaces runWin: wrap it first
			builds := builderRuns(r)
			started, j := r.runCatchup(t)
			r.noViolations(t)
			if !started {
				t.Fatalf("no ack and the placed DLL is %s: no catch-up started, want one (unchanged)\n%s", c.name, logs())
			}
			if c.name == "a directory, not a file" || c.name == "two distinct ids (unreadable)" {
				// as before: the place step cannot move a directory aside, and it refuses to
				// back up a DLL whose id it cannot read (record backup meta) — reverted_clean
				if j.State != updaterjob.StateRevertedClean || builds() == 0 {
					t.Fatalf("catch-up ended %s (error %q) after %d builder runs, want reverted_clean after a build", j.State, j.Error, builds())
				}
				return
			}
			if j.State != updaterjob.StateComplete {
				t.Fatalf("catch-up ended %s (error %q), want complete", j.State, j.Error)
			}
			if builds() == 0 {
				t.Fatal("no builder run, want the release's AddOn built")
			}
			if *starts != 0 || j.Addon == nil || j.Addon.Restarted {
				t.Fatalf("no ack: build + place only, no restart (starts %d, addon %+v)", *starts, j.Addon)
			}
			if got, err := readPlacedID(placedDLL(r)); err != nil || got != boxOldBuild {
				t.Fatalf("placed DLL embeds %q (err %v), want the release's %q", got, err, boxOldBuild)
			}
			if strings.Contains(logs(), "catch-up not owed") {
				t.Fatalf("the log claims not owed:\n%s", logs())
			}
		})
	}
}

// (e) no ack + the placed DLL is NEWER than the release, or cannot be ranked against
// it → as today: the catch-up starts, the place step refuses it (catchupNeverDowngrade),
// the job ends reverted_clean and the placed file is untouched.
func TestCatchupNoAckPlacedNewerOrUnrankableIsRefusedAtPlaceAsBefore(t *testing.T) {
	for _, placed := range []string{"2026-12-31-z", "2026-13-01-a"} {
		t.Run(placed, func(t *testing.T) {
			r := newRig(t, withVerifiedRunningRelease(boxOldBuild))
			logs := captureLog(r)
			writeFakeDLL(t, placedDLL(r), placed)
			before := fileSHA(t, placedDLL(r))
			r.set(func() { r.addonConnected = false; r.nt8Running = false }) // NT8 closed
			started, j := r.runCatchup(t)
			r.noViolations(t)
			if !started {
				t.Fatalf("placed %q: no catch-up started, want the old path (started, refused at place)", placed)
			}
			if j.State != updaterjob.StateRevertedClean || !strings.Contains(j.Error, "not newer than the build already on the box") {
				t.Fatalf("catch-up ended %s (error %q), want reverted_clean by the never-downgrade refusal", j.State, j.Error)
			}
			if after := fileSHA(t, placedDLL(r)); after != before {
				t.Fatal("the placed DLL changed")
			}
			if strings.Contains(logs(), "catch-up not owed") {
				t.Fatalf("the log claims not owed:\n%s", logs())
			}
		})
	}
}

// (g) no ack + the placed DLL equals the release BUT NinjaTrader.Custom.dll still holds
// the AddOn type (the one-time move is owed) → owed, as before: the closed-NT8 catch-up
// moves the sources, rebuilds Custom.dll and places the AddOn.
func TestCatchupNoAckPlacedEqualButMigrationOwedIsStillOwed(t *testing.T) {
	r := newRig(t, withVerifiedRunningRelease(boxOldBuild))
	logs := captureLog(r)
	writeFakeDLL(t, placedDLL(r), boxOldBuild)
	writeFile(t, filepath.Join(r.nt8docs, "bin", "Custom", "NinjaTrader.Custom.dll"), "type "+addonTypeName+"\n")
	writeFile(t, filepath.Join(r.nt8docs, "bin", "Custom", "AddOns", "VLTraderTCPClient.cs"), "// the AddOn source\n")
	r.set(func() { r.addonConnected = false; r.nt8Running = false })
	started, j := r.runCatchup(t)
	r.noViolations(t)
	if !started {
		t.Fatalf("a migration is owed: the catch-up must run as before\n%s", logs())
	}
	if j.State != updaterjob.StateComplete {
		t.Fatalf("catch-up ended %s (error %q), want complete", j.State, j.Error)
	}
	cur, _ := os.ReadFile(filepath.Join(r.nt8docs, "bin", "Custom", "NinjaTrader.Custom.dll"))
	if strings.Contains(string(cur), addonTypeName) {
		t.Fatal("Custom.dll still holds the AddOn type: the migration did not run")
	}
}

// (f) WITH an ack nothing changes: the placed file is never read for the decision.
//   - running == release → no catch-up (whatever is placed, a missing file included);
//   - running OLDER than the release → catch-up with restart, even when the placed
//     file already embeds the release's build (NT8 runs the old one in memory);
//   - running NEWER → held, nothing placed.
func TestCatchupWithAckIgnoresThePlacedDLL(t *testing.T) {
	t.Run("running equal, placed older", func(t *testing.T) {
		r := newRig(t, withVerifiedRunningRelease(boxOldBuild))
		logs := captureLog(r)
		writeFakeDLL(t, placedDLL(r), "2026-09-01-a")
		builds := builderRuns(r)
		if started, _ := r.runCatchup(t); started {
			t.Fatal("NT8 runs the release's build: no catch-up is owed")
		}
		if builds() != 0 {
			t.Fatal("a builder ran")
		}
		if strings.Contains(logs(), "catch-up not owed") {
			t.Fatalf("with an ack the placed DLL is not read for the decision:\n%s", logs())
		}
	})
	t.Run("running older, placed equal to the release", func(t *testing.T) {
		r := newRig(t, withStaleAddon()) // release boxNewBuild, NT8 runs boxOldBuild
		logs := captureLog(r)
		writeFakeDLL(t, placedDLL(r), boxNewBuild)
		starts := startCount(r)
		started, j := r.runCatchup(t)
		r.noViolations(t)
		if !started {
			t.Fatalf("with an ack, an older running build owes a catch-up whatever is placed\n%s", logs())
		}
		if j.State != updaterjob.StateComplete || j.Addon == nil || !j.Addon.Restarted || *starts != 1 {
			t.Fatalf("catch-up ended %s (error %q), addon %+v, starts %d — want complete with one NT8 restart", j.State, j.Error, j.Addon, *starts)
		}
		if strings.Contains(logs(), "catch-up not owed") {
			t.Fatalf("the log claims not owed:\n%s", logs())
		}
	})
	t.Run("running newer", func(t *testing.T) {
		r := newRig(t, withVerifiedRunningRelease(boxOldBuild))
		logs := captureLog(r)
		r.set(func() { r.addonBuild = "2026-12-31-z" })
		writeFakeDLL(t, placedDLL(r), boxOldBuild)
		before := fileSHA(t, placedDLL(r))
		if started, _ := r.runCatchup(t); started {
			t.Fatal("with an ack naming a newer build the catch-up is held")
		}
		if fileSHA(t, placedDLL(r)) != before {
			t.Fatal("the placed DLL changed")
		}
		if strings.Contains(logs(), "catch-up not owed") {
			t.Fatalf("with an ack the placed DLL is not read for the decision:\n%s", logs())
		}
	})
}

// The install's NT8-closed path (decideNT8Absent): the release's ninjascript differs
// from the install's and its build id was bumped, and the placed DLL is the release's
// build, proven (a proof record: writeProofRecord) → the decision is
// nt8_skipped, no builder runs, the placed file is untouched, the job completes, the
// nt8 receipt names the placed id and sha256 as read, and the log says why.
func TestInstallNT8ClosedPlacedEqualSkipsTheBuild(t *testing.T) {
	r := newRig(t, withNT8Down(absentDown), withCSChanged())
	logs := captureLog(r)
	writePEDLL(t, placedDLL(r), boxNewBuild, "")
	writeProofRecord(t, r, boxNewBuild)
	before := fileSHA(t, placedDLL(r))
	builds := builderRuns(r)
	j := r.runToEnd(t)
	r.noViolations(t)
	if j.State != updaterjob.StateComplete {
		t.Fatalf("job %s (error %q)\n%v", j.State, j.Error, states(j))
	}
	if j.NT8 == nil || j.NT8.Decision != updaterjob.NT8Skipped || !j.NT8.Absent || j.NT8.CSUnchanged == nil || *j.NT8.CSUnchanged {
		t.Fatalf("nt8 decision %+v, want skipped (absent, cs changed) because the placed DLL is the release's build", j.NT8)
	}
	if n := builds(); n != 0 {
		t.Fatalf("%d builder runs, want 0", n)
	}
	if fileSHA(t, placedDLL(r)) != before {
		t.Fatal("the placed DLL changed")
	}
	rc := mustReceipt(t, j, "nt8")
	if rc.Evidence["placed_build_id"] != boxNewBuild || rc.Evidence["placed_sha256"] != before || rc.Evidence["placed_proof"] == "" {
		t.Fatalf("the nt8 receipt does not name the placed build, its sha256 and the proof: %+v", rc.Evidence)
	}
	for _, want := range []string{"not rebuilt", `the placed AddOn embeds build "` + boxNewBuild + `"`, `the release's addon.build_id is "` + boxNewBuild + `"`} {
		if !strings.Contains(logs(), want) {
			t.Fatalf("the log does not say %q:\n%s", want, logs())
		}
	}
}

// The install's NT8-closed path with a placed DLL that is NOT the release's build
// (missing, older, unreadable, newer) → nt8_updated, built and placed, as before.
func TestInstallNT8ClosedPlacedNotTheReleaseStillBuilds(t *testing.T) {
	for _, c := range []struct {
		name  string
		place func(t *testing.T, p string)
	}{
		{"missing", func(*testing.T, string) {}},
		{"older", func(t *testing.T, p string) { writeFakeDLL(t, p, boxOldBuild) }},
		{"no build id", func(t *testing.T, p string) { writeFile(t, p, "MZ garbage\n") }},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, withNT8Down(absentDown), withCSChanged())
			logs := captureLog(r)
			c.place(t, placedDLL(r))
			builds := builderRuns(r)
			j := r.runToEnd(t)
			r.noViolations(t)
			if j.State != updaterjob.StateComplete {
				t.Fatalf("job %s (error %q)\n%v", j.State, j.Error, states(j))
			}
			if j.NT8 == nil || j.NT8.Decision != updaterjob.NT8Updated {
				t.Fatalf("nt8 decision %+v, want updated", j.NT8)
			}
			if builds() == 0 {
				t.Fatal("no builder ran")
			}
			if got, err := readPlacedID(placedDLL(r)); err != nil || got != boxNewBuild {
				t.Fatalf("placed DLL embeds %q (err %v), want %q", got, err, boxNewBuild)
			}
			if strings.Contains(logs(), "not rebuilt") {
				t.Fatalf("the log claims the build was skipped:\n%s", logs())
			}
		})
	}
}

// The install with NT8 OPEN (an ack) is not touched by the rule: a placed DLL equal to
// the release does not skip the build when the running AddOn is older.
func TestInstallNT8OpenPlacedEqualStillBuildsAndRestarts(t *testing.T) {
	r := newRig(t, withCSChanged())
	logs := captureLog(r)
	writeFakeDLL(t, placedDLL(r), boxNewBuild)
	starts := startCount(r) // startCount replaces runWin: wrap it first
	builds := builderRuns(r)
	j := r.runToEnd(t)
	r.noViolations(t)
	if j.State != updaterjob.StateComplete || j.NT8 == nil || j.NT8.Decision != updaterjob.NT8Updated {
		t.Fatalf("job %s (error %q), nt8 %+v", j.State, j.Error, j.NT8)
	}
	if builds() == 0 || *starts != 1 {
		t.Fatalf("builder runs %d, NT8 starts %d — want a build and one restart", builds(), *starts)
	}
	if strings.Contains(logs(), "not rebuilt") {
		t.Fatalf("the log claims the build was skipped:\n%s", logs())
	}
}

// The install's NT8-closed skip needs the C# difference to be the ONLY reason: a release
// whose signed manifest lists no ninjascript/*.cs is refused (reverted_clean) as before,
// even when the placed DLL embeds the manifest's build id (here not even read).
func TestInstallNT8ClosedPlacedEqualDoesNotHideAnUnprovenRelease(t *testing.T) {
	r := newRig(t, withNT8Down(absentDown))
	logs := captureLog(r)
	r.noCS = true
	writeFakeDLL(t, placedDLL(r), boxOldBuild) // == the manifest's build
	j := r.runToEnd(t)
	r.noViolations(t)
	if j.State != updaterjob.StateRevertedClean || j.NT8 == nil || j.NT8.Decision != updaterjob.NT8Updated {
		t.Fatalf("job %s, nt8 %+v — want reverted_clean on an nt8_updated decision (the release lists no C#)", j.State, j.NT8)
	}
	if r.callCount("activate") != 0 {
		t.Fatal("activated a release whose AddOn source is not proven")
	}
	if strings.Contains(logs(), "not rebuilt") {
		t.Fatalf("the log claims the build was skipped:\n%s", logs())
	}
}
