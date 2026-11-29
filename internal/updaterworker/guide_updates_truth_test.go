package updaterworker

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"vl/internal/updaterjob"
)

// The Updates guide page and the install checklists were written from what these two
// steps SHOULD do. Each test here shows what the code DOES and then pins the guide
// sentence, so that the two cannot drift apart without a red test.

func updatesGuide(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("../../web/src/guide/content/updates.ts")
	if err != nil {
		t.Fatalf("read the Updates guide: %v", err)
	}
	return string(b)
}

func guideMustSay(t *testing.T, want ...string) {
	t.Helper()
	g := updatesGuide(t)
	for _, w := range want {
		if !strings.Contains(g, w) {
			t.Errorf("web/src/guide/content/updates.ts does not say %q", w)
		}
	}
}

func guideMustNotSay(t *testing.T, bad ...string) {
	t.Helper()
	g := updatesGuide(t)
	for _, w := range bad {
		if strings.Contains(g, w) {
			t.Errorf("web/src/guide/content/updates.ts says %q, which is not what the code does", w)
		}
	}
}

// NT8 closed, owner order 2026-11-28 + review P1-1/P2-B: when the placed VL.AddOn.dll
// is the verified release's build AND proven (here: a check saw NT8 closed with those
// bytes placed, a later check read an ack with that build), NOTHING is rebuilt or re-placed and
// no catch-up job is written; the log names both ids. NT8 open with the same id:
// nothing is owed either. A placed file that is not the release's build still owes
// the catch-up, whose record is a catchup-*.json with built_by in addon_build.
func TestCatchupNT8ClosedSkipsAnEqualPlacedBuildAndTheGuideSaysSo(t *testing.T) {
	r := newRig(t, withVerifiedRunningRelease(boxOldBuild))
	logs := captureLog(r)
	dll := filepath.Join(r.nt8docs, "bin", "Custom", "VL.AddOn.dll")
	writePEDLL(t, dll, boxOldBuild, "") // the same build id is already placed
	before, err := sha256File(dll)
	if err != nil {
		t.Fatal(err)
	}
	// NT8 seen closed with these bytes placed, then NT8 open with the same build id:
	// no catch-up is owed, and that ack — received after the closure — proves the
	// placed sha256 (proveByAck).
	proveByAck(t, r, boxOldBuild)
	r.set(func() { r.addonConnected = false; r.nt8Running = false }) // NT8 closed
	builds := builderRuns(r)
	if started, j := r.runCatchup(t); started {
		t.Fatalf("NT8 closed and the placed DLL already embeds the release's build: catch-up %s started (%s), want none", j.JobID, j.State)
	}
	r.noViolations(t)
	if n := builds(); n != 0 {
		t.Fatalf("%d builder runs, want 0", n)
	}
	if after, err := sha256File(dll); err != nil || after != before {
		t.Fatalf("the placed file changed (sha %s → %s, err %v), want it untouched", before, after, err)
	}
	for _, want := range noAckSkipLine(boxOldBuild) {
		if !strings.Contains(logs(), want) {
			t.Fatalf("the log does not say %q:\n%s", want, logs())
		}
	}
	// A placed file with ANOTHER build still owes the catch-up, and its record is the job.
	writeFakeDLL(t, dll, "2026-09-01-a")
	started, j := r.runCatchup(t)
	r.noViolations(t)
	if !started || !strings.HasPrefix(j.JobID, "catchup-") || j.State != updaterjob.StateComplete {
		t.Fatalf("NT8 closed and an OLDER placed build: started=%v job=%q state=%s (error %q), want a completed catch-up", started, j.JobID, j.State, j.Error)
	}
	builtBy := ""
	for _, rc := range j.Receipts {
		if rc.Step == "addon_build" {
			builtBy = rc.Evidence["built_by"]
		}
	}
	if builtBy == "" {
		t.Fatalf("no built_by in the catch-up's addon_build receipt: %+v", j.Receipts)
	}
	guideMustSay(t,
		"so it reads the placed AddOn file",
		"A build id written inside the file is not enough, because a damaged copy can still carry it.",
		"when the updater has a proof for that exact file",
		"its sha256 is one the updater recorded when the AddOn answered with that build AFTER the updater had seen NinjaTrader closed with those exact bytes in place (data/updater/addon-proof.jsonl; the moments NinjaTrader was seen closed are in data/updater/addon-nt8-closed.jsonl)",
		"it does not say the AddOn loaded without an error",
		"and NinjaTrader is not running",
		"the updater log says “catch-up not owed”, names both ids and the proof, and the update does not need NinjaTrader open",
		"no proof yet, NinjaTrader.Custom.dll still holding the AddOn (the one-time move is owed), NinjaTrader running with its AddOn not linked",
		"an OLDER build is refused and the AddOn is left alone",
		"catchup-*.json in data/updater/jobs", "built_by",
		"the release must have a NEW AddOn build id",
		"A release whose AddOn source changed while its build id stayed the same is always built",
		"The catch-up after that install runs in the NEW updater",
		"Only when that swap is refused does the old updater run the catch-up itself, with its old rule",
		"a newly built AddOn has no reconnect proof until you start NinjaTrader")
	guideMustNotSay(t, "an EQUAL one is rebuilt and re-placed", "so it does not skip",
		"a build that is not newer than the running or placed one is refused",
		"nothing touches the AddOn again",
		"When that id is the installed release’s build, nothing is owed",
		"the install that brings it is still run by the old updater",
		"the build stops with one line that names it)",
		"proven loaded by NinjaTrader",
		"while those exact bytes were placed (data/updater/addon-proof.jsonl)",
		"keeps rebuilding at each updater start until")
}

// The AddOn build runs UNDER the maintenance hold: a build that fails has installed and
// placed nothing, and the hold is released.
func TestAddonBuildFailureReleasesTheHoldAlreadyTakenAndTheGuideSaysSo(t *testing.T) {
	r := newRig(t, withCSChanged())
	dll := filepath.Join(r.nt8docs, "bin", "Custom", "VL.AddOn.dll")
	before, _ := os.ReadFile(dll)
	builds, held := 0, 0
	r.w.runWin = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		ps1 := strings.Contains(name, "powershell") && winFlag(args, "-Out") != ""
		if !ps1 && !strings.Contains(name, "dotnet") {
			return r.box.fakeRunWin(ctx, name, args...)
		}
		builds++
		if s, _ := ReadHoldFor(r.data, boxJobID); s == HoldOurs {
			held++
		}
		return []byte("ERROR CS1002: ; expected"), errors.New("build failed")
	}
	j := r.runToEnd(t)
	r.noViolations(t)
	if builds != 2 || held != 2 {
		t.Fatalf("%d builder runs, %d under this job's hold, want 2 and 2", builds, held)
	}
	if j.State != updaterjob.StateRevertedClean || !strings.Contains(j.Error, "CS1002") {
		t.Fatalf("job %s error %q, want reverted_clean with the compiler error", j.State, j.Error)
	}
	if s, _ := ReadHoldFor(r.data, boxJobID); s != HoldAbsent {
		t.Fatalf("hold %s after a failed build, want it released", s)
	}
	if after, _ := os.ReadFile(dll); string(after) != string(before) || (j.Addon != nil && j.Addon.BackupDir != "") || j.IdentityBefore != nil {
		t.Fatalf("a failed build placed or activated something: addon=%+v identity_before=%+v", j.Addon, j.IdentityBefore)
	}
	guideMustSay(t, "The build runs after the maintenance hold, the flat-and-SIM gate and the database backup.",
		"If both builds fail, nothing is installed or placed, the maintenance hold already taken is released and the job ends “reverted clean”")
	guideMustNotSay(t, "REFUSED before anything is installed or held", "installed or held")
}

// The readiness item is an API answer only, and it says less than "the build will work".
func TestReadinessGuideSaysOnlyWhatTheProbeTests(t *testing.T) {
	guideMustSay(t, "only GET /api/updates/readiness, no page shows it",
		"it turns red when NinjaTrader.Core or the compiler cannot be used; it does not test the release’s own AddOn source, and it does not test the updater")
	guideMustNotSay(t, "it is red when the real build would be")
	// Where readiness looks. What Check passes to the probe, and the default bin (readiness
	// sets no Exe): TestReadinessProbeLooksOnlyInTheDefaultFolders (a fake Detect). That
	// DefaultDetect ignores VL_NT8_DOCS_DIR: TestDefaultDetectDoesNotFollowVLNT8DocsDir
	// (updatereadiness). That it does not look in OneDrive:
	// TestReadinessDefaultDetectDoesNotLookInOneDrive (addonbuild). That the handler leaves
	// Detect and DocsDir unset, so DefaultDetect is used: read below. The slashes:
	// TestExeWithBackslashesBuildsFromTheDefaultFolder (addonbuild). The updater's env and the
	// 10 seconds are read here. The updater's OneDrive half is NOT pinned: that addonDocsDir
	// falls back to addonbuild.Detect is read from the code; Detect's OneDrive scan itself is
	// TestDetect/onedrive_redirect_localized (addonbuild).
	guideMustSay(t, `It looks for the program only in C:\\Program Files\\NinjaTrader 8\\bin`,
		"it is also red when it takes more than 10 seconds; the updater follows VL_NT8_DOCS_DIR and also looks in OneDrive",
		"it builds from the folder of VL_NT8_EXE when that is written with forward slashes (written with backslashes, it builds from the default folder too)")
	t.Setenv("VL_NT8_EXE", "/mnt/d/Apps/NT8/bin/NinjaTrader.exe")
	docs := t.TempDir()
	t.Setenv("VL_NT8_DOCS_DIR", docs)
	if got, derr := addonDocsDir(); addonExe() != "/mnt/d/Apps/NT8/bin/NinjaTrader.exe" || got != docs || derr != nil {
		t.Errorf("the updater does not follow its env: exe %q, docs %q, err %v", addonExe(), got, derr)
	}
	if h, herr := os.ReadFile("../../api/handler_updates.go"); herr != nil || !strings.Contains(string(h), "updatereadiness.RunViaExec(10 * time.Second)") {
		t.Errorf("api/handler_updates.go does not give the readiness commands 10 s (read error %v)", herr)
	}
	if h, herr := os.ReadFile("../../api/handler_updates.go"); herr == nil {
		body := string(h)
		at := strings.Index(body, "func (s *Server) handleUpdatesReadiness(")
		end := -1
		if at >= 0 {
			end = strings.Index(body[at:], "\n}\n")
		}
		if at < 0 || end < 0 {
			t.Errorf("api/handler_updates.go: handleUpdatesReadiness not found")
		} else if fn := body[at : at+end]; strings.Contains(fn, "Detect") || strings.Contains(fn, "DocsDir") {
			t.Errorf("handleUpdatesReadiness sets Detect or DocsDir: the guide says readiness looks only in the default folders\n%s", fn)
		}
	}
	err := filepath.WalkDir("../../web/src", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || strings.Contains(p, "/guide/content/") {
			return err
		}
		b, rerr := os.ReadFile(p)
		if rerr == nil && strings.Contains(string(b), "updates/readiness") {
			t.Errorf("%s uses updates/readiness: the guide says no page shows it", p)
		}
		return rerr
	})
	if err != nil {
		t.Fatal(err)
	}
}

// The worker_swap receipt says ok:true for a swap that did NOT happen too: it never fails
// the job. Only its evidence tells (new_sha, refused, self_update).
func TestWorkerSwapReceiptOkAloneProvesNothingAndTheGuideSaysSo(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, workerBinaryName)
	writeExecutable(t, exe, "old-binary")
	for name, c := range map[string]struct{ knob, key string }{
		"refused": {"1", "refused"}, // the release facts are not the job's: refused
		"off":     {"0", "self_update"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("VL_UPDATER_SELF_UPDATE", c.knob)
			w := suWorker(t, suRel{facts: ReleaseFacts{Artifacts: map[string]string{}}},
				suHost{exe: exe, revs: map[string][2]string{exe: {suOldSHA, "false"}}})
			res := w.stepWorkerSwap(context.Background(), suJob())
			if res.err != nil || len(res.receipts) != 1 {
				t.Fatalf("res = %+v", res)
			}
			rc := res.receipts[0]
			if !rc.OK || rc.Evidence[c.key] == "" || rc.Evidence["new_sha"] != "" {
				t.Fatalf("receipt ok=%v evidence=%v, want ok with %s set and no new_sha", rc.OK, rc.Evidence, c.key)
			}
			if got, _ := os.ReadFile(exe); string(got) != "old-binary" {
				t.Fatalf("exe = %q, want the old updater", got)
			}
		})
	}
	guideMustSay(t, "ok: true in the worker_swap receipt alone proves nothing",
		"new_sha equal to the release’s source sha, no refused and no self_update")
}
