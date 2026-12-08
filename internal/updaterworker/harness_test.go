package updaterworker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
	"vl/internal/installpath"
	"vl/internal/safepath"

	"vl/internal/updaterjob"
	"vl/internal/updaterwire"
	"vl/logger"
	"vl/store"
)

// ── the U4 test box ─────────────────────────────────────────────────────────
//
// One simulated machine behind every seam, so the REAL runner, the REAL job
// file (updaterjob.Write/Read), the REAL hold file (store via hold.go) and the
// REAL loopback reader (HTTPApp over an httptest app) are exercised together:
//
//	fakeLib   the activation library: installs by copying real files into a
//	          temp install, "kills" by changing the identity, and writes the
//	          boot line the bot would write into the temp data log
//	fakeRel   the release re-proof (verdict + rehash + reverify)
//	fakeHost  a clock that only moves when the runner sleeps (no wall-clock
//	          test: none can fall into the CME daily break)
//	the app   /api/health, /api/maintenance, /api/installation-gate and / —
//	          computed from the hold file ON DISK and the box's state
//
// Every side-effect call re-reads the job file and records a VIOLATION unless
// its own state is on disk "started" (TestEveryTransitionPersistsBeforeItsSideEffect),
// and every call after the hold write also requires this job's hold on disk.

const (
	boxToken     = "tok-u4-never-anywhere-7f3a9c41e2" // VL_CUTOVER_TOKEN in every rig
	boxReleaseID = "v1.2.0"
	boxJobID     = "job-u4-0001abcd"
	boxOldBuild  = "2026-09-23-m21"
	boxNewBuild  = "2026-09-25-m22"
)

var (
	boxOld = strings.Repeat("a1", 20)
	boxNew = strings.Repeat("b2", 20)
)

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

type box struct {
	t     *testing.T
	mu    sync.Mutex
	clock *fakeClock

	inst, data, relDir, backupRoot string
	releaseRoot                    string // VL_RELEASE_DIR (the root b.relDir and the verified running release live under)
	runningReleaseBuild            string // the build id the VERIFIED running release declares (m355 catch-up source)
	nt8docs                        string // fake Documents/NinjaTrader 8 (bin/Custom), for the one-click AddOn seam
	nt8Ver                         string // the NinjaTrader program version the worker reads (the nt8Version seam; boxNT8Version by default)
	nt8VerErr                      error  // when set, the NinjaTrader version cannot be read

	binName    string // the install binary basename (vl-bin or vl-bin — R5 removes the vl form)
	relBinName string // the release dir's binary basename (defaults to binName)

	id      Identity // the unit's MainPID identity
	running string   // the sha the running process serves

	// the fake lock (WORKER-TAKES-THE-LOCK): lockHolder is the current
	// holder ("" free); the counters pin the acquire/release edges.
	lockHolder          string
	lockAcquireCalls    int
	lockAcquireSessions []string
	lockReleaseCalls    int
	lockAcquireErr      error
	lockReleaseErr      error // round 2 (P3-5): vl-lock.sh release fails (the hold release before it succeeded)

	// knobs
	flat                    bool
	addonConnected          bool
	pollHook                func()          // run at every fake-host sleep boundary (planner-wait tests)
	driveCtx                context.Context // non-nil overrides the drive context (cancellation pins)
	addonBuild              string          // what the running AddOn reports
	manifestBuild           string          // the signed manifest's addon.build_id
	refuseBoot              map[string]bool
	watchFail               map[string]bool
	rollbackFail            bool
	rollbackDistFail        bool   // RollbackTo restores binary+RELEASE, fails at dist, no kill of its own
	addonRestoreFail        bool   // fakeHost.AddonRestore returns an error
	noReconnect             bool   // the AddOn never reconnects after the NT8 restart (guard #3 timeout)
	reconnectSameSeq        bool   // the AddOn reconnects on the SAME accept_seq after restart (#5a)
	reconnectOldBuild       bool   // the AddOn reconnects reporting the OLD build after restart (#5b)
	noRollbackReconnect     bool   // F2: the AddOn does NOT come back after the rollback's second restart
	addonBuildBeforeRestart string // the build the AddOn ran before the FORWARD restart (captured at Start-Process)
	addonRestored           bool   // fakeHost.AddonRestore ran: the OLD DLL is back in bin/Custom
	nt8Running              bool   // the fake NT8 process is alive (tasklist sees it)
	// fix/nt8-autostart-1205: CloseMainWindow on NO NinjaTrader process fails the
	// way the real powershell does ("You cannot call a method on a null-valued
	// expression", exit 1) — the rollback re-restart's swallowed-error incident.
	closeFailsWhenNotRunning bool
	// fix/nt8-autostart-1205: optional /api/health facts (absent when nil/"").
	healthNT8                    map[string]NT8LinkView
	healthCMEOpen                *bool
	healthReopens                string
	nt8HangsOnClose              bool   // TOCTOU: CloseMainWindow does NOT exit NT8 (a dialog/hang)
	startDoesNotBringUp          bool   // Start-Process returns success but NT8 never comes up (restart-evidence gap)
	startDelayPolls              int    // Start-Process launches, but tasklist does not see NT8 for this many polls (delayed healthy start)
	startDelayRemaining          int    // runtime countdown for startDelayPolls
	startProbeError              bool   // tasklist errors once after Start-Process (process probe error)
	startProbeErrorCount         int    // tasklist errors this many times after Start-Process (m246 transient retry)
	startProbeErrorPersistent    bool   // tasklist errors on EVERY call after Start-Process (m246 deadline-fail)
	startProbeFailsLeft          int    // runtime countdown for startProbeError / startProbeErrorCount
	startProbePersist            bool   // runtime persistent for startProbeErrorPersistent
	startFails                   bool   // Start-Process itself returns an error (start command fails)
	exitWaitProbeError           bool   // tasklist errors once during the exit-wait linger (after the stop)
	exitWaitProbeErrorPersistent bool   // tasklist errors on EVERY call during the exit-wait linger
	nt8ExitLinger                int    // W-UPDATER-WINPATH (d): after a stop, tasklist keeps reporting NT8 for this many polls (the old process fully exiting)
	nt8LingerLeft                int    // the remaining linger polls
	flipSimOnClose               bool   // TOCTOU: the sim_accounts leg flips FAIL when the graceful close runs
	catchupBuild                 string // feat/addon-catchup: the install's own AddOn build (the fake reports it after the catch-up restart, instead of manifestBuild)
	omitLeg                      string // the fake gate omits this leg entirely (guard #1 missing-leg pin)
	badToken                     bool   // the app refuses the token (401)
	verdictMissing               bool
	holdWriteLies                bool          // the hold write lands on disk, then errs (U1 item 9)
	holdWriteFails               bool          // the hold write errs before anything lands
	ackStale                     bool          // the AddOn's last ack is 20 s old
	ackJob                       string        // the AddOn acks this job id instead of the hold's
	addonSeq                     uint64        // the AddOn's connection accept_seq (a reconnect = a new seq; PER BOT PROCESS — kill() resets it)
	restarts                     int           // how many times kill() relaunched the bot process
	exe                          string        // /proc/<MainPID>/exe, when not the install's binary
	healthRev                    string        // /api/health serves this revision instead of the running sha
	ackLag                       time.Duration // the AddOn's last ack is this much older than the 5 s tick (age stays consistent)
	wallStep                     time.Duration // a wall-clock step: shifts the RENDERED received time only; AgeMs stays monotonic
	maintJob                     string        // /api/maintenance names this job instead of the hold's
	echo500                      bool          // the authed endpoints answer 500 echoing the request's Authorization header
	noCS                         bool          // the signed manifest lists no ninjascript/*.cs
	reverifyTamper               func(*ReleaseFacts)

	// round 2 (P2-1): a Windows image tasklist reports alongside NinjaTrader
	// (NinjaTrader's own updater ntau.exe, or msiexec.exe running its MSI), and a
	// tasklist error for any non-NinjaTrader image filter.
	installerImage    string
	installerProbeErr bool

	// UPDATER-NT8-CLOSED knobs
	addonDownSince time.Duration // >0: the AddOn is disconnected this long (stamped on the fake server's record); the ack is nil and the fake gate attaches its nt8_absent view
	absentInflight bool          // nt8_absent leg: an entry send holds a permit
	absentQueued   int           // nt8_absent leg: queued_signals
	absentPlanner  bool          // nt8_absent leg: a planner read is in flight
	absentSim      bool          // nt8_absent leg: the bound account is SIM-tradeable
	simTradeable   bool          // main-view sim_accounts leg: every bound account is SIM-tradeable (guard #1)
	absentDbOpen   bool          // nt8_absent leg: an OPEN trader_positions row (the CTO P1 leg)
	cutoverStale   bool          // P-D ruling item 3: the trader_cutover leg fails with the
	// production "working_orders: snapshot stale" shape when the
	// AddOn is gone (tonight's job 66383c7c preflight blocker)
	plannerInFlight bool // F2: the planner_in_flight leg FAILS with the production
	// "waiting for the AI plan (started hh:mm:ss)" detail
	absentOverride  bool // attach the view with the flags below instead of the computed ones (the K_elig mutant probe)
	absentEligible  bool
	absentReady     bool
	absentFlapAt    int // with absentOverride: from gate-read N onward the view flaps to eligible=false, ready=true (the gate must refuse — K_elig would let it through)
	absentViewReads int // count of gate-view reads for the flap knob

	calls       []string
	violations  []string
	watchOpts   []WatchOpts
	watchSHAs   []string
	rollbackArg [][2]Release
	activateIDs []Identity
	rollbackIDs []Identity
	rollbackAtt []int   // the job's attempts on disk at each RollbackTo call
	ackAges     []int64 // every ack age the worker observed, in order

	// W-ADDON-ONE-CLICK self-recovery seam
	addonRestoreCalls []string
	addonRestoreErr   error

	// W-FRIEND-HOSTED Segment 5 friend seams
	friendRegistry      string            // the friends.json bytes ("" = no registry file)
	friendWebPorts      map[string]int    // name → web_port (the flat probe's baseURL reverse-map)
	friendFlat          map[string]bool   // name → the flat probe's first answer
	friendTraders       map[string]int    // name → the traders count the flat reply reports (R11)
	friendHasTraders    map[string]bool   // name → whether the flat reply carries "traders" (R11)
	friendFlatAfter     map[string]int    // name → after this many flat probes, flip to true (deferred → flat)
	friendFlatProbes    map[string]int    // name → count of flat probes
	friendBootResults   map[string][]bool // name → boot OK answers in order (one per restart)
	friendBootRev       map[string]string // name → the rev a successful boot reports
	friendRestartCalls  map[string]int    // name → restart count
	friendRestartErr    map[string]error  // name → restart error (consumed once)
	friendBootErr       map[string]error  // name → boot check error (consumed once)
	friendNotifications []string          // every Notify text, in order

	// addonConnectedAt is when Start-Process brought the AddOn's connection up
	// (zero: not tracked); the ack's 5 s tick never predates it.
	addonConnectedAt time.Time
}

// rig is one worker on one box.
type rig struct {
	*box
	cfg Config
	app *HTTPApp
	srv *httptest.Server
	w   *Worker
	log *strings.Builder
}

type rigOpt func(*box)

// withBinary renames the box's install and release binaries from vl-bin to
// binName (the R1a dual-binary predictor tests; R5 removes this option).
func withBinary(binName string) rigOpt {
	return func(b *box) {
		for _, dir := range []string{b.inst, b.relDir} {
			old, nu := filepath.Join(dir, "vl-bin"), filepath.Join(dir, binName)
			if err := os.Rename(old, nu); err == nil {
				_ = os.Chmod(nu, 0o755)
			}
		}
		b.binName = binName
		b.relBinName = binName
	}
}

// withReleaseBinary renames ONLY the release's binary (the R2-like rollback
// test: a vl release activating onto a vl install).
func withReleaseBinary(binName string) rigOpt {
	return func(b *box) {
		old, nu := filepath.Join(b.relDir, "vl-bin"), filepath.Join(b.relDir, binName)
		if err := os.Rename(old, nu); err == nil {
			_ = os.Chmod(nu, 0o755)
		}
		b.relBinName = binName
	}
}

func withCSChanged() rigOpt {
	return func(b *box) {
		writeFile(b.t, filepath.Join(b.relDir, "ninjascript", "VLTrader.cs"), "// C# v2\n")
		writeFile(b.t, filepath.Join(b.relDir, "ninjascript", "VLTraderTCPClient.cs"), "// C# v2\nprivate const string VL_BUILD_ID = \""+boxNewBuild+"\";\n")
		b.manifestBuild = boxNewBuild
	}
}

// withVerifiedRunningRelease materializes the VERIFIED installed release for
// the RUNNING binary (boxOld) under VL_RELEASE_DIR — the artifact a catch-up
// compiles from (m355). build is the build id its ninjascript declares ("" =
// boxOldBuild). It also writes the verdict that names it, so catchupAddonFacts
// can re-prove it. Without this, no verified artifact exists and a catch-up
// SKIPS (never InstallDir/ninjascript).
func withVerifiedRunningRelease(build string) rigOpt {
	return func(b *box) {
		if build == "" {
			build = boxOldBuild
		}
		b.runningReleaseBuild = build
		dir := filepath.Join(b.releaseRoot, boxOld)
		writeFile(b.t, filepath.Join(dir, b.binName), binaryBody(boxOld))
		writeFile(b.t, filepath.Join(dir, "RELEASE"), boxOld+"\n")
		writeFile(b.t, filepath.Join(dir, "web", "dist", "index.html"), "<html>running</html>\n")
		writeFile(b.t, filepath.Join(dir, calendarFile), "[]\n")
		writeFile(b.t, filepath.Join(dir, "ninjascript", "VLTrader.cs"), "// C# running\n")
		writeFile(b.t, filepath.Join(dir, "ninjascript", "VLTraderTCPClient.cs"),
			"// C# running\nprivate const string VL_BUILD_ID = \""+build+"\";\n")
		writeFile(b.t, filepath.Join(dir, "manifest.json"),
			fmt.Sprintf(`{"source_sha":%q,"binary_md5":"","signature_verdict":"sshsig:release:SHA256:fake"}`, boxOld))
		writeRunningVerdict(b.t, b, boxOld, dir)
	}
}

// writeRunningVerdict writes the verdict file naming the verified running
// release (source_sha → release_dir) under <data>/updater/verdicts/, so
// verdictForSourceSHA finds it. 0600 — ReadVerdict refuses a group/other-
// readable file.
func writeRunningVerdict(t *testing.T, b *box, sha, dir string) {
	t.Helper()
	releaseID := "vr-" + sha[:12] // one verdict per source sha (never collides)
	vdir := filepath.Join(b.data, "updater", "verdicts")
	if err := os.MkdirAll(vdir, 0o700); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf(`{"schema":1,"release_id":%q,"source_sha":%q,"release_dir":%q,"signer":"release","signer_fingerprint":%q,"hashalg":"sha512","manifest_sha256":%q,"artifacts":5,"verified_at":"2026-10-21T00:00:00Z"}`+"\n",
		releaseID, sha, dir, "SHA256:"+strings.Repeat("A", 42)+"0", strings.Repeat("ab", 32))
	if err := os.WriteFile(filepath.Join(vdir, releaseID+".json"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// withInstalledReleaseVerdict writes the verdict file naming the release being
// installed (boxNew → relDir), so AFTER an install the running build's verified
// artifact is resolvable by the catch-up (m355).
func withInstalledReleaseVerdict() rigOpt {
	return func(b *box) {
		writeRunningVerdict(b.t, b, boxNew, b.relDir)
	}
}

// withStaleAddon (feat/addon-catchup) makes the VERIFIED installed release
// (the running binary's own release dir) ship the NEW AddOn build while NT8
// still runs the OLD one — the state the catch-up exists to fix (m355). The
// fake reports the install's build after the catch-up restart.
func withStaleAddon() rigOpt {
	return func(b *box) {
		withVerifiedRunningRelease(boxNewBuild)(b)
		b.addonBuild = boxOldBuild // NT8 still runs the OLD AddOn
		b.catchupBuild = boxNewBuild
	}
}

func newRig(t *testing.T, opts ...rigOpt) *rig {
	t.Helper()
	t.Setenv(CutoverTokenEnv, boxToken)
	// a SHORT root: <root>/vl/data/updater/<socket> must fit sun_path (107)
	root, err := os.MkdirTemp("", "u4-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = safepath.RemoveAllTemp(root) })
	b := &box{
		t: t, clock: &fakeClock{t: time.Date(2026, 9, 24, 10, 0, 0, 0, logger.CTLocation())},
		inst: filepath.Join(root, "vl"), backupRoot: filepath.Join(root, "vl-backups", "updater"),
		binName: "vl-bin",
		id:      Identity{PID: 4242, StartTicks: 1000}, running: boxOld,
		flat: true, addonConnected: true, addonBuild: boxOldBuild, manifestBuild: boxOldBuild,
		addonSeq:     1, // round 2: a connected AddOn is accept_seq >= 1 (the first connect of this bot process)
		absentSim:    true,
		simTradeable: true,
		nt8Running:   true,
		refuseBoot:   map[string]bool{}, watchFail: map[string]bool{},
	}
	b.data = filepath.Join(b.inst, "data")
	// review P1-A: every job file this rig leaves behind must read under Release 1's
	// strict reader (runs before the root's removal: cleanups run last-in first-out).
	t.Cleanup(func() { checkRelease1ReadsJobFiles(t, b.data) })
	// m355: the release root is configured NOW (the one resolver), so the
	// catch-up can resolve the VERIFIED installed release the same way the
	// worker does on the box (<VL_RELEASE_DIR>/<running revision>).
	b.releaseRoot = filepath.Join(root, "releases")
	if err := os.MkdirAll(b.releaseRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("VL_RELEASE_DIR", b.releaseRoot)
	installpath.ResetReleaseDirForTest()
	t.Cleanup(installpath.ResetReleaseDirForTest)
	b.runningReleaseBuild = boxOldBuild
	b.relDir = filepath.Join(b.releaseRoot, boxNew)
	// the one-click AddOn build/place/restart seam: a fake NT8 docs dir with
	// bin/Custom, so addonbuild never touches the real /mnt/c tree.
	b.nt8docs = filepath.Join(root, "nt8docs")
	t.Setenv("VL_NT8_DOCS_DIR", b.nt8docs)
	// Hermetic Windows tools on PATH (W-UPDATER-WINPATH CI fix): addonbuild.Build
	// resolves a bare powershell.exe / dotnet.exe through exec.LookPath BEFORE
	// invoking the runWin seam. On a Linux box with no /mnt/c mount that lookup
	// misses and the fixed WSL mount does not exist, so the build fails before
	// the fake seam is reached. Provide harmless executables on PATH so the
	// production resolution finds them and the fake seam runs — never a real
	// Windows binary.
	winTools := filepath.Join(root, "wintools")
	if err := os.MkdirAll(winTools, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, tool := range []string{"powershell.exe", "dotnet.exe"} {
		if err := os.WriteFile(filepath.Join(winTools, tool), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", winTools+string(os.PathListSeparator)+os.Getenv("PATH"))
	writeFile(t, filepath.Join(b.nt8docs, "bin", "Custom", ".keep"), "")
	// the running install (a checkout at boxOld)
	writeFile(t, filepath.Join(b.inst, b.binName), binaryBody(boxOld))
	writeFile(t, filepath.Join(b.inst, "deploy", "RELEASE"), boxOld+"\n")
	writeFile(t, filepath.Join(b.inst, "web", "dist", "index.html"), "<html>old</html>\n")
	writeFile(t, filepath.Join(b.inst, "web", "dist", "assets", "app.js"), "old();\n")
	writeFile(t, filepath.Join(b.inst, calendarFile), "[]\n")
	writeFile(t, filepath.Join(b.inst, "ninjascript", "VLTrader.cs"), "// C# v1\n")
	writeFile(t, filepath.Join(b.inst, "ninjascript", "VLTraderTCPClient.cs"), "// C# v1\nprivate const string VL_BUILD_ID = \""+boxOldBuild+"\";\n")
	writeFile(t, filepath.Join(b.data, "data.db"), "SQLite format 3\x00 fake\n")
	// the materialized release (activation layout)
	writeFile(t, filepath.Join(b.relDir, b.binName), binaryBody(boxNew))
	writeFile(t, filepath.Join(b.relDir, "RELEASE"), boxNew+"\n")
	writeFile(t, filepath.Join(b.relDir, "web", "dist", "index.html"), "<html>new</html>\n")
	writeFile(t, filepath.Join(b.relDir, calendarFile), "[]\n")
	writeFile(t, filepath.Join(b.relDir, "ninjascript", "VLTrader.cs"), "// C# v1\n")
	writeFile(t, filepath.Join(b.relDir, "ninjascript", "VLTraderTCPClient.cs"), "// C# v1\nprivate const string VL_BUILD_ID = \""+boxOldBuild+"\";\n")
	writeFile(t, filepath.Join(b.relDir, "manifest.json"), fmt.Sprintf(`{"source_sha":%q,"binary_md5":"","signature_verdict":"sshsig:release:SHA256:fake"}`, boxNew))
	for _, o := range opts {
		o(b)
	}
	if b.relBinName == "" {
		b.relBinName = b.binName
	}

	r := &rig{box: b, log: &strings.Builder{}}
	var app *HTTPApp
	r.srv = httptest.NewServer(http.HandlerFunc(b.serveApp))
	t.Cleanup(r.srv.Close)
	port := r.srv.Listener.Addr().(*net.TCPAddr).Port
	r.cfg = Config{
		Target: Target{InstallDir: b.inst, DBFile: filepath.Join(b.data, "data.db"), DataDir: b.data, LogDir: b.data,
			Port: port, Source: "test"},
		BackupRoot: b.backupRoot,
		Budgets:    DefaultBudgets(),
	}
	var logMu sync.Mutex
	r.cfg.Logf = func(format string, a ...any) {
		logMu.Lock()
		defer logMu.Unlock()
		fmt.Fprintf(r.log, format+"\n", a...)
	}
	app, err = NewHTTPApp(r.cfg.Target.BaseURL())
	if err != nil {
		t.Fatal(err)
	}
	r.app = app
	r.w = r.newWorker()

	// the hold writer seams: the REAL store functions, observed at the instant
	// of the call (persist-before) and optionally made to fail AFTER the write
	origW, origC := writeMaintenanceHold, clearMaintenanceHold
	t.Cleanup(func() { writeMaintenanceHold, clearMaintenanceHold = origW, origC })
	writeMaintenanceHold = func(d string, h store.MaintenanceHold) error {
		b.expect("hold_write", false, updaterjob.StateMaintenanceHeld)
		if b.holdWriteFails {
			return errors.New("open .hold-*.tmp: no space left on device")
		}
		if err := origW(d, h); err != nil {
			return err
		}
		if b.holdWriteLies {
			return errors.New("fsync: input/output error (after the rename)")
		}
		return nil
	}
	clearMaintenanceHold = func(d, job string) error {
		// a re-run clear (crash after the first) finds it already absent:
		// ours or absent, never another's
		b.expectJob("hold_clear", job, false, updaterjob.StateComplete, updaterjob.StateRolledBack, updaterjob.StateRevertedClean)
		if s, _ := ReadHoldFor(b.data, job); s != HoldOurs && s != HoldAbsent {
			b.violate("hold_clear with a %s hold on disk", s)
		}
		return origC(d, job)
	}
	return r
}

// newWorker is a FRESH worker over the same dirs, box and app (a restart).
func (r *rig) newWorker() *Worker {
	w, err := New(r.cfg, Deps{Lib: &fakeLib{r.box}, App: r.app, Rel: &fakeRel{r.box}, Host: &fakeHost{r.box}})
	if err != nil {
		r.t.Fatal(err)
	}
	w.runWin = r.box.fakeRunWin
	w.nt8Version = r.box.readNT8Version
	return w
}

// boxNT8Version is the NinjaTrader program version a rig box runs unless a test changes it.
const boxNT8Version = "8.1.9.1"

// readNT8Version plays the NinjaTrader.Core.dll FileVersion read (the nt8Version seam).
func (b *box) readNT8Version() (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.nt8VerErr != nil {
		return "", b.nt8VerErr
	}
	if b.nt8Ver == "" {
		return boxNT8Version, nil
	}
	return b.nt8Ver, nil
}

// expectedAddonBuild is the build id the box's build step produces (m357 A:
// the fake DLL must embed a build id so verify-on-place does not refuse it) —
// the catch-up's running release when one is set, else the manifest build.
func (b *box) expectedAddonBuild() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.catchupBuild != "" {
		return b.catchupBuild
	}
	return b.manifestBuild
}

// fakeAddonDLLText renders a fake compiled DLL whose bytes embed exactly ONE
// build id (ASCII), the shape addonbuild.BuildIDFromDLL scans.
func fakeAddonDLLText(id string) string {
	// A PE image with a CLR header (fakePEImage), so a placed fake build passes the
	// placed-AddOn proof's shape check like a real compiled DLL.
	return string(fakePEImage([]byte("fake AddOn DLL: type " + addonTypeName + "\nVL_BUILD_ID=\"" + id + "\"\n")))
}

// fakeRunWin plays powershell.exe, dotnet.exe and tasklist.exe on Linux
// (W-ADDON-ONE-CLICK): the no-SDK ps1 build "compiles" by writing a
// VL.AddOn.dll carrying the AddOn type into the -Out dir; a dotnet build does
// the same into the -o dir (the fallback, only when the ps1 path is made to
// fail); tasklist reports whether the fake NT8 process is alive; the
// powershell CloseMainWindow / Stop-Process / Start-Process commands model the
// restart seam — a graceful close EXITS the fake NT8 and drops its census ack.
// No test ever execs a real Windows binary.
func (b *box) fakeRunWin(ctx context.Context, name string, args ...string) ([]byte, error) {
	// GAP 2: the PRIMARY build path is build-addon.ps1 via powershell.exe.
	if strings.Contains(name, "powershell") && winFlag(args, "-Out") != "" {
		out := winFlag(args, "-Out")
		wsl := windowsToWSL(out)
		if err := os.MkdirAll(wsl, 0o755); err != nil {
			return nil, err
		}
		if hasWinFlag(args, "-Custom") {
			// Release #35: the no-F5 Custom.dll rebuild — write a clean
			// Custom.dll (no AddOn type) and report the type-list accept.
			writeFile(b.t, filepath.Join(wsl, "NinjaTrader.Custom.dll"), "fake rebuilt Custom.dll: no AddOn type\n")
			return []byte("VL_CUSTOM_TYPES_OK\nVL_CUSTOM_DLL=" + out + "\\NinjaTrader.Custom.dll\nVL_CUSTOM_SHA256=fake\n"), nil
		}
		writeFile(b.t, filepath.Join(wsl, "VL.AddOn.dll"), fakeAddonDLLText(b.expectedAddonBuild()))
		return []byte("VL_ADDON_DLL=" + out + "\nVL_ADDON_SHA256=fake\n"), nil
	}
	if strings.Contains(name, "dotnet") {
		out := winFlag(args, "-o")
		wsl := windowsToWSL(out)
		if err := os.MkdirAll(wsl, 0o755); err != nil {
			return nil, err
		}
		writeFile(b.t, filepath.Join(wsl, "VL.AddOn.dll"), fakeAddonDLLText(b.expectedAddonBuild()))
		return []byte("Build succeeded.\n    0 Warning(s)\n    0 Error(s)\n"), nil
	}
	if strings.Contains(name, "tasklist") {
		if img := tasklistImage(args); img != "" && !strings.EqualFold(img, nt8ImageName) {
			// round 2 (P2-1): a probe for ANOTHER image (the NT8 installer check).
			b.mu.Lock()
			inst, perr := b.installerImage, b.installerProbeErr
			b.mu.Unlock()
			if perr {
				return nil, errors.New("fake tasklist probe error (installer image)")
			}
			if inst != "" && strings.EqualFold(inst, img) {
				return []byte("\"" + inst + "\",\"777\",\"Console\",\"1\",\"9,999 K\"\r\n"), nil
			}
			return []byte("INFO: No tasks are running which match the specified criteria.\r\n"), nil
		}
		b.mu.Lock()
		if b.startProbePersist || b.startProbeFailsLeft > 0 {
			if b.startProbeFailsLeft > 0 {
				b.startProbeFailsLeft--
			}
			b.mu.Unlock()
			return nil, errors.New("fake tasklist probe error")
		}
		if !b.nt8Running && b.nt8LingerLeft > 0 && (b.exitWaitProbeError || b.exitWaitProbeErrorPersistent) {
			b.exitWaitProbeError = false // one-shot consumed
			b.mu.Unlock()
			return nil, errors.New("fake tasklist probe error during exit wait")
		}
		running := b.nt8Running
		if running && b.startDelayRemaining > 0 {
			// Delayed healthy start: Start-Process launched it, but tasklist
			// does not see the process for the first N polls.
			b.startDelayRemaining--
			running = false
		}
		if !running && b.nt8LingerLeft > 0 {
			running = true
			b.nt8LingerLeft--
		}
		b.mu.Unlock()
		if running {
			return []byte("\"NinjaTrader.exe\",\"4242\",\"Console\",\"1\",\"1,234,567 K\"\r\n"), nil
		}
		return []byte("INFO: No tasks are running which match the specified criteria.\r\n"), nil
	}
	// powershell.exe stop/start: CloseMainWindow exits NT8 (and drops the census
	// ack) unless it hangs; Stop-Process force-kills; Start-Process brings it
	// back and models the AddOn reconnect.
	for _, a := range args {
		if strings.Contains(a, "CloseMainWindow") {
			b.mu.Lock()
			if b.closeFailsWhenNotRunning && !b.nt8Running {
				b.mu.Unlock()
				return []byte("You cannot call a method on a null-valued expression."), errors.New("exit status 1")
			}
			if !b.nt8HangsOnClose {
				b.nt8Running = false
				b.addonConnected = false // the census disappears when NT8 exits
			}
			if b.flipSimOnClose {
				b.simTradeable = false
			}
			b.mu.Unlock()
		}
		if strings.Contains(a, "Stop-Process") {
			b.mu.Lock()
			b.nt8Running = false
			b.addonConnected = false
			b.nt8LingerLeft = b.nt8ExitLinger // the old process takes a moment to fully exit
			b.mu.Unlock()
		}
		if strings.Contains(a, "Start-Process") {
			b.mu.Lock()
			if b.startFails && !b.addonRestored {
				// FORWARD start only: Start-Process itself errors (the start
				// command fails, not a launch-then-exit).
				b.mu.Unlock()
				return nil, errors.New("fake Start-Process failure")
			}
			if b.startDoesNotBringUp && !b.addonRestored {
				// FORWARD start only: Start-Process returns success but the
				// launched process is absent (launch-then-immediate-exit) —
				// reproduce the restart-evidence gap. The rollback's own
				// re-restart is unaffected so a rollback can still recover.
				b.nt8Running = false
				b.addonConnected = false
				b.mu.Unlock()
				return []byte(""), nil
			}
			b.nt8Running = true
			b.startDelayRemaining = b.startDelayPolls
			b.startProbeFailsLeft = 0
			b.startProbePersist = b.startProbeErrorPersistent
			if !b.startProbePersist {
				if b.startProbeErrorCount > 0 {
					b.startProbeFailsLeft = b.startProbeErrorCount
				} else if b.startProbeError {
					b.startProbeFailsLeft = 1
				}
			}
			if !b.addonRestored {
				// FORWARD restart: remember what it was running, then bring up
				// the NEW build on a NEW connection.
				target := b.manifestBuild
				if b.catchupBuild != "" {
					target = b.catchupBuild // catch-up rebuilds the install's own build
				}
				// round 2: a SECOND forward start in the same job (the ack wait's
				// start of a crashed NinjaTrader) already runs the target build —
				// it must not overwrite what ran before the Update (the rollback
				// restores THAT).
				if b.addonBuildBeforeRestart == "" || b.addonBuild != target {
					b.addonBuildBeforeRestart = b.addonBuild
				}
				if !b.noReconnect {
					b.addonConnected = true
					b.addonConnectedAt = b.clock.Now()
					if !b.reconnectOldBuild {
						b.addonBuild = target
					}
					if !b.reconnectSameSeq {
						b.addonSeq++
					}
				}
			} else {
				// ROLLBACK re-restart: the OLD DLL is restored, so the AddOn
				// comes back on the OLD build over a NEW connection. round 2: the
				// build a running AddOn reports changes only when NinjaTrader
				// loads the DLL — at this start, never at the file restore.
				if b.addonBuildBeforeRestart != "" {
					b.addonBuild = b.addonBuildBeforeRestart
				}
				if !b.noRollbackReconnect && !b.reconnectSameSeq {
					b.addonSeq++
					b.addonConnected = true
					b.addonConnectedAt = b.clock.Now()
				}
			}
			b.mu.Unlock()
		}
	}
	return []byte(""), nil
}

// tasklistImage is the image a `tasklist /FI "IMAGENAME eq <x>"` asks for, or "".
func tasklistImage(args []string) string {
	for _, a := range args {
		if strings.HasPrefix(a, "IMAGENAME eq ") {
			return strings.TrimSpace(strings.TrimPrefix(a, "IMAGENAME eq "))
		}
	}
	return ""
}

// winFlag returns the argument following -<flag> (e.g. -Out, -o), or "".
func winFlag(args []string, flag string) string {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == flag {
			return args[i+1]
		}
	}
	return ""
}

// hasWinFlag reports whether args contains the bare switch <flag> (e.g. -Custom).
func hasWinFlag(args []string, flag string) bool {
	for _, a := range args {
		if a == flag {
			return true
		}
	}
	return false
}

// windowsToWSL undoes addonbuild.wslToWindows for the UNC form the build's -o
// dir uses (\\wsl.localhost\<distro>\tmp\... → /tmp/...).
func windowsToWSL(p string) string {
	const prefix = `\\wsl.localhost\`
	if strings.HasPrefix(p, prefix) {
		rest := strings.TrimPrefix(p, prefix)
		if i := strings.IndexByte(rest, '\\'); i >= 0 {
			rest = rest[i+1:] // drop the distro segment
		}
		return "/" + strings.ReplaceAll(rest, "\\", "/")
	}
	return strings.ReplaceAll(p, "\\", "/")
}

// install is the install verb at the production handler.
func (r *rig) install() {
	r.t.Helper()
	if resp := r.w.Handle(updaterwire.NewInstall(boxReleaseID, boxJobID)); !resp.OK || resp.State != "requested" {
		r.t.Fatalf("install verb: %+v", resp)
	}
}

// drive runs the job to its next stop on the calling goroutine.
func (r *rig) drive() error {
	ctx := r.box.driveCtx
	if ctx == nil {
		ctx = context.Background()
	}
	return r.w.drive(ctx, boxJobID)
}

func (r *rig) job() updaterjob.Job {
	r.t.Helper()
	j, err := updaterjob.Read(r.data, boxJobID)
	if err != nil {
		r.t.Fatal(err)
	}
	return j
}

func (r *rig) hold() store.MaintenanceHoldState { return store.ReadMaintenanceHold(r.data) }

// states is the job's history as "state/phase" strings.
func states(j updaterjob.Job) []string {
	out := make([]string, len(j.Transitions))
	for i, t := range j.Transitions {
		out[i] = string(t.State) + "/" + string(t.Phase)
	}
	return out
}

func receiptSteps(j updaterjob.Job) []string {
	out := make([]string, len(j.Receipts))
	for i, rc := range j.Receipts {
		s := rc.Step
		if !rc.OK {
			s += "(fail)"
		}
		out[i] = s
	}
	return out
}

// expect records a call and checks the job on disk: its own state, started;
// with afterHold, this job's hold must be on disk too.
func (b *box) expect(call string, afterHold bool, want ...updaterjob.State) {
	b.expectJob(call, boxJobID, afterHold, want...)
}

func (b *box) expectJob(call, jobID string, afterHold bool, want ...updaterjob.State) {
	b.mu.Lock()
	b.calls = append(b.calls, call)
	b.mu.Unlock()
	j, err := updaterjob.Read(b.data, jobID)
	if err != nil {
		b.violate("%s: job unreadable: %v", call, err)
		return
	}
	okState := false
	for _, s := range want {
		okState = okState || j.State == s
	}
	if !okState || j.Phase != updaterjob.PhaseStarted {
		b.violate("%s ran while the job on disk is %s/%s (want %v/started)", call, j.State, j.Phase, want)
	}
	if afterHold {
		if s, _ := ReadHoldFor(b.data, jobID); s != HoldOurs {
			b.violate("%s ran at %s without this job's hold on disk (%s)", call, j.State, s)
		}
	}
}

func (b *box) violate(format string, a ...any) {
	b.mu.Lock()
	b.violations = append(b.violations, fmt.Sprintf(format, a...))
	b.mu.Unlock()
}

func (b *box) noViolations(t *testing.T) {
	t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.violations) > 0 {
		t.Fatalf("persist-before / hold violations:\n  %s", strings.Join(b.violations, "\n  "))
	}
}

func (b *box) callCount(name string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := 0
	for _, c := range b.calls {
		if c == name {
			n++
		}
	}
	return n
}

// ── the fake activation library ─────────────────────────────────────────────

type fakeLib struct{ b *box }

func (f *fakeLib) rc(step string, err error, ev map[string]string) Receipt {
	now := f.b.clock.Now()
	r := Receipt{Step: step, StartedAt: now, EndedAt: now, OK: err == nil, Evidence: ev}
	if err != nil {
		r.Err = err.Error()
	}
	return r
}

func (f *fakeLib) Resolve(dir string) (Release, error) {
	f.b.expect("resolve", false, updaterjob.StateVerified)
	var m struct {
		SourceSHA string `json:"source_sha"`
		Signature string `json:"signature_verdict"`
	}
	raw, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		return Release{}, err
	}
	if err := json.Unmarshal(raw, &m); err != nil || m.SourceSHA == "" || m.Signature == "" {
		return Release{}, fmt.Errorf("manifest refused")
	}
	return Release{Dir: dir, SHA: m.SourceSHA, Binary: filepath.Join(dir, f.b.relBinName), Dist: filepath.Join(dir, "web", "dist"),
		ReleaseFile: filepath.Join(dir, "RELEASE"), ManifestPath: filepath.Join(dir, "manifest.json")}, nil
}

func (f *fakeLib) Stage(rel Release) (Receipt, error) {
	f.b.expect("stage", false, updaterjob.StatePreflightOK)
	return f.rc("stage", nil, map[string]string{"vcs.revision": rel.SHA, "vcs.modified": "false"}), nil
}

func (f *fakeLib) Backup(dbPath, dest string) (Receipt, error) {
	f.b.expect("backup", true, updaterjob.StateBackupDone)
	if st, err := os.Stat(dest); err == nil && st.Size() > 0 {
		return f.rc("backup", nil, map[string]string{"already": "true"}), nil
	}
	if err := copyFile(dbPath, dest); err != nil {
		return f.rc("backup", err, nil), err
	}
	return f.rc("backup", nil, map[string]string{"integrity_check": "ok"}), nil
}

func (f *fakeLib) Snapshot(install Release, dest string) (Receipt, error) {
	f.b.expect("snapshot", true, updaterjob.StateBackupDone)
	out := snapshotRelease(dest, install.SHA, filepath.Base(install.Binary)) // snapshot keeps the install's basename
	for _, p := range [][2]string{{install.Binary, out.Binary}, {install.ReleaseFile, out.ReleaseFile}} {
		if err := copyFile(p[0], p[1]); err != nil {
			return f.rc("snapshot", err, nil), err
		}
	}
	if err := copyTree(install.Dist, out.Dist); err != nil {
		return f.rc("snapshot", err, nil), err
	}
	return f.rc("snapshot", nil, map[string]string{"captured": "binary,dist,RELEASE"}), nil
}

// installHalves copies rel's three halves into dst's paths.
func installHalves(rel, dst Release) error {
	if err := copyFile(rel.Binary, dst.Binary); err != nil {
		return err
	}
	if err := copyFile(rel.ReleaseFile, dst.ReleaseFile); err != nil {
		return err
	}
	if err := safepath.RemoveAllTemp(dst.Dist); err != nil {
		return err
	}
	return copyTree(rel.Dist, dst.Dist)
}

// kill plays the identity-guarded SIGKILL + systemd relaunch: the new process
// runs whatever binary is installed. The boot LINE is written later, on the
// first Watch — R1a predictor pin: the log the worker predicts must be ABSENT
// while Activate runs, exactly as on the box (the new process writes its boot
// line only after it relaunches).
func (b *box) kill(id Identity) (Identity, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if id != b.id {
		return Identity{}, fmt.Errorf("pid %d is no longer the process this identity names — refusing to signal", id.PID)
	}
	b.id = Identity{PID: b.id.PID + 100, StartTicks: b.id.StartTicks + 7}
	sha, _ := parseBinaryBody(b.instBinary())
	b.running = sha
	b.clock.Advance(6 * time.Second) // RestartSec=5 + boot
	// round 2 (P1-1): accept_seq is PER BOT PROCESS
	// (provider/ninjatrader/maintenance_wire.go: s.maint.seq starts at 0 in every
	// process). The relaunched bot counts from 0 again: a running AddOn
	// reconnects to it as accept_seq 1, a closed NinjaTrader leaves it at 0 —
	// exactly the 2026-12-05 rollback, where the old AddOn came back as seq 1.
	if b.addonConnected && b.addonDownSince == 0 {
		b.addonSeq = 1
		b.addonConnectedAt = b.clock.Now()
	} else {
		b.addonSeq = 0
	}
	b.restarts++
	return b.id, nil
}

// instBinary is the install's binary: vl-bin when present, else vl-bin
// (R5 removes the vl branch) — the same rule target.InstallBinaryPath uses.
func (b *box) instBinary() string {
	if _, err := os.Stat(filepath.Join(b.inst, "vl-bin")); err == nil {
		return filepath.Join(b.inst, "vl-bin")
	}
	return filepath.Join(b.inst, "vl-bin")
}

// writeBootLine appends the relaunched process's boot line to logPath — called
// from Watch (AFTER Activate/RollbackTo returned), never from kill.
func (b *box) writeBootLine(logPath string) error {
	b.mu.Lock()
	sha, status, level, pid := b.running, "OK", "INFO", b.id.PID
	if b.refuseBoot[sha] {
		status, level = "REFUSED", "ERRO" // main.go logs the refused line at ERROR
	}
	now := b.clock.Now().In(time.Local)
	b.mu.Unlock()
	line := fmt.Sprintf("%s [%s] main/main.go:322 🔐 BOOT INTEGRITY %s — rev %s · pid %d · built 2026-09-24T00:00:00Z · expected %s · goldens PASS\n",
		logStampCT(now), level, status, sha[:12], pid, sha[:12])
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.WriteString(line)
	return err
}

func (f *fakeLib) Activate(rel, prev Release, id Identity) (Identity, Receipt, error) {
	f.b.expect("activate", true, updaterjob.StateActivated)
	if j, err := updaterjob.Read(f.b.data, boxJobID); err == nil {
		if j.IdentityBefore == nil || *j.IdentityBefore != id || j.WatchSince == nil || j.LogOffset == nil {
			f.b.violate("activate(%v) without that identity and the boot-watch inputs persisted first", id)
		}
	}
	f.b.mu.Lock()
	f.b.activateIDs = append(f.b.activateIDs, id)
	f.b.mu.Unlock()
	if err := installHalves(rel, prev); err != nil {
		return Identity{}, f.rc("activate", err, nil), err
	}
	next, err := f.b.kill(id)
	if err != nil {
		return Identity{}, f.rc("activate", err, nil), err
	}
	return next, f.rc("activate", nil, map[string]string{"release": rel.SHA, "prev": prev.SHA, "killed": "SIGKILL"}), nil
}

func (f *fakeLib) Watch(rel Release, id Identity, opts WatchOpts) (Receipt, error) {
	f.b.expect("watch", true, updaterjob.StateBooted, updaterjob.StateRollingBack)
	// The relaunched process's boot line lands only after the Activate (or
	// RollbackTo) returned — write it now, to the path the worker predicted.
	if err := f.b.writeBootLine(opts.LogPath); err != nil {
		return f.rc("watch", err, nil), err
	}
	f.b.mu.Lock()
	f.b.watchOpts = append(f.b.watchOpts, opts)
	f.b.watchSHAs = append(f.b.watchSHAs, rel.SHA)
	fail, running := f.b.watchFail[rel.SHA], f.b.running
	f.b.mu.Unlock()
	ev := map[string]string{"expect_sha": rel.SHA}
	if fail || running != rel.SHA {
		f.b.clock.Advance(opts.Within)
		err := fmt.Errorf("not proven within %s: no boot line for %s", opts.Within, rel.SHA)
		return f.rc("watch", err, ev), err
	}
	ev["boot_line"] = "found after the kill"
	return f.rc("watch", nil, ev), nil
}

func (f *fakeLib) RollbackTo(prev, install Release, id Identity) (Identity, Receipt, error) {
	f.b.expect("rollback", true, updaterjob.StateRollingBack)
	if j, err := updaterjob.Read(f.b.data, boxJobID); err == nil {
		f.b.mu.Lock()
		f.b.rollbackAtt = append(f.b.rollbackAtt, j.Attempts)
		f.b.mu.Unlock()
	}
	f.b.mu.Lock()
	f.b.rollbackIDs = append(f.b.rollbackIDs, id)
	f.b.rollbackArg = append(f.b.rollbackArg, [2]Release{prev, install})
	fail, distFail := f.b.rollbackFail, f.b.rollbackDistFail
	f.b.mu.Unlock()
	if fail {
		err := errors.New("restore binary: rename: read-only file system")
		return Identity{}, f.rc("rollback", err, map[string]string{"restore": prev.SHA}), err
	}
	if distFail {
		// The #206 review fold scenario: the binary and RELEASE are restored,
		// the dist restore FAILS, and the systemd unit relaunches onto the
		// restored old binary before RollbackTo returns (its own kill never
		// runs — activation.RollbackTo errors out of atomicSwapDir). The
		// install now serves the FAILED release's bundle on the old binary.
		if err := copyFile(prev.Binary, install.Binary); err != nil {
			return Identity{}, f.rc("rollback", err, nil), err
		}
		if err := copyFile(prev.ReleaseFile, install.ReleaseFile); err != nil {
			return Identity{}, f.rc("rollback", err, nil), err
		}
		next, err := f.b.kill(id) // Restart=on-failure relaunch
		if err != nil {
			return Identity{}, f.rc("rollback", err, nil), err
		}
		err = errors.New("restore dist: injected partial restore")
		return next, f.rc("rollback", err, map[string]string{"restore": prev.SHA}), err
	}
	if err := installHalves(prev, install); err != nil {
		return Identity{}, f.rc("rollback", err, nil), err
	}
	next, err := f.b.kill(id)
	if err != nil {
		err = fmt.Errorf("ROLLBACK FAILED — %w", err)
		return Identity{}, f.rc("rollback", err, nil), err
	}
	return next, f.rc("rollback", nil, map[string]string{"restore": prev.SHA, "restored": "binary,dist,RELEASE"}), nil
}

func (f *fakeLib) CurrentIdentity() (Identity, error) {
	f.b.mu.Lock()
	defer f.b.mu.Unlock()
	return f.b.id, nil
}

// ── the fake release re-proof ───────────────────────────────────────────────

type fakeRel struct{ b *box }

func (f *fakeRel) Verdict(releaseID string) (Verdict, error) {
	if f.b.verdictMissing || releaseID != boxReleaseID {
		return Verdict{}, fmt.Errorf("no verdict for %q", releaseID)
	}
	return Verdict{ReleaseID: releaseID, SourceSHA: boxNew, ReleaseDir: f.b.relDir, ManifestSHA256: strings.Repeat("ab", 32),
		SignerFingerprint: "SHA256:fakeReleaseKey", Artifacts: 5}, nil
}

func (f *fakeRel) Rehash(v Verdict) (int, error) {
	f.b.expect("rehash", false, updaterjob.StateDownloaded)
	return v.Artifacts, nil
}

func (f *fakeRel) Reverify(v Verdict) (ReleaseFacts, error) {
	dir := v.ReleaseDir
	arts := map[string]string{}
	// The signed manifest's build id: the NEXT release's for the install path,
	// the RUNNING release's for a catch-up re-proof (m355 — the catch-up must
	// expect the verified running release's build, not the next release's).
	build := f.b.manifestBuild
	if filepath.Clean(dir) != filepath.Clean(f.b.relDir) {
		build = f.b.runningReleaseBuild
	}
	for _, rel := range []string{"web/dist/index.html", "ninjascript/VLTrader.cs", "ninjascript/VLTraderTCPClient.cs", calendarFile, f.b.relBinName} {
		if f.b.noCS && strings.HasPrefix(rel, "ninjascript/") {
			continue
		}
		sum, err := sha256File(filepath.Join(dir, filepath.FromSlash(rel)))
		if err != nil {
			return ReleaseFacts{}, err
		}
		arts[rel] = sum
	}
	facts := ReleaseFacts{ReleaseID: v.ReleaseID, SourceSHA: v.SourceSHA, ManifestSHA256: v.ManifestSHA256,
		SignerFingerprint: v.SignerFingerprint, AddonBuildID: build, Artifacts: arts}
	if f.b.reverifyTamper != nil {
		f.b.reverifyTamper(&facts)
	}
	return facts, nil
}

// ── the fake host ───────────────────────────────────────────────────────────

type fakeHost struct{ b *box }

func (h *fakeHost) Now() time.Time { return h.b.clock.Now() }

func (h *fakeHost) Sleep(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	h.b.clock.Advance(d)
	if h.b.pollHook != nil {
		h.b.pollHook()
	}
	return nil
}

func (h *fakeHost) LockHolder() (string, error) {
	h.b.mu.Lock()
	defer h.b.mu.Unlock()
	return h.b.lockHolder, nil
}

// LockAcquire simulates `vl-lock.sh acquire`. Free (lockHolder "") takes it
// as our session; held refuses naming the holder; an error flag fails it.
func (h *fakeHost) LockAcquire(session, task string, minutes int) (bool, string, error) {
	h.b.mu.Lock()
	defer h.b.mu.Unlock()
	h.b.lockAcquireCalls++
	h.b.lockAcquireSessions = append(h.b.lockAcquireSessions, session)
	if h.b.lockAcquireErr != nil {
		return false, "", h.b.lockAcquireErr
	}
	if h.b.lockHolder == "" {
		h.b.lockHolder = session
		return true, "", nil
	}
	return false, h.b.lockHolder, nil
}

// LockRelease simulates `vl-lock.sh release` (only the holder may release).
func (h *fakeHost) LockRelease(session string) error {
	h.b.mu.Lock()
	defer h.b.mu.Unlock()
	h.b.lockReleaseCalls++
	if h.b.lockReleaseErr != nil {
		return h.b.lockReleaseErr
	}
	if h.b.lockHolder == "" {
		return nil // the script's no-lock no-op
	}
	if h.b.lockHolder != session {
		return fmt.Errorf("release refused: '%s' is not the holder ('%s')", session, h.b.lockHolder)
	}
	h.b.lockHolder = ""
	return nil
}

func (h *fakeHost) BuildInfo(binary string) (string, string, error) {
	sha, mod := parseBinaryBody(binary)
	if sha == "" {
		return "", "", fmt.Errorf("%s: no build info", binary)
	}
	return sha, mod, nil
}

func (h *fakeHost) ExeOf(pid int) (string, error) {
	h.b.mu.Lock()
	defer h.b.mu.Unlock()
	if pid != h.b.id.PID {
		return "", fmt.Errorf("no such process %d", pid)
	}
	if h.b.exe != "" {
		return h.b.exe, nil
	}
	return h.b.instBinary(), nil // R5 removes: vl-bin when the install carries it
}

// AddonRestore simulates the reverse of addon_place (W-ADDON-ONE-CLICK): it
// records the backup dir and fails when the test asks it to (the real OSHost
// MOVE-back is covered by its own unit test; the rig never touches real files
// here, because tests use fake backup paths).
func (h *fakeHost) AddonRestore(docsDir, backupDir, preJobBuild string) error {
	h.b.mu.Lock()
	h.b.addonRestoreCalls = append(h.b.addonRestoreCalls, backupDir)
	err := h.b.addonRestoreErr
	fail := h.b.addonRestoreFail
	h.b.mu.Unlock()
	if err != nil {
		return err
	}
	if fail {
		return fmt.Errorf("addon restore: fake failure")
	}
	// The restored DLL is the OLD one: the next NinjaTrader start loads it (the
	// fake's rollback Start-Process switches the reported build — round 2: a
	// running AddOn keeps reporting the build it loaded until NT8 restarts), and
	// the next restart is the rollback's.
	h.b.mu.Lock()
	if !h.b.addonConnected && h.b.addonBuildBeforeRestart != "" {
		h.b.addonBuild = h.b.addonBuildBeforeRestart // nothing loaded: what the folder holds
	}
	h.b.addonRestored = true
	h.b.mu.Unlock()
	return nil
}

// FriendFlat plays the friend's health + positions probe from the box knobs.
func (h *fakeHost) FriendFlat(ctx context.Context, baseURL string) (FriendFlatView, error) {
	name := h.friendNameForURL(baseURL)
	h.b.mu.Lock()
	defer h.b.mu.Unlock()
	if h.b.friendFlatProbes == nil {
		h.b.friendFlatProbes = map[string]int{}
	}
	h.b.friendFlatProbes[name]++
	flat := h.b.friendFlat[name]
	// flip to true after N probes (deferred → flat)
	if n, ok := h.b.friendFlatAfter[name]; ok && h.b.friendFlatProbes[name] > n {
		flat = true
	}
	v := FriendFlatView{Flat: flat}
	if has, ok := h.b.friendHasTraders[name]; ok && has {
		v.HasTraders = true
		v.Traders = h.b.friendTraders[name]
	}
	return v, nil
}

func (h *fakeHost) FriendRestart(ctx context.Context, unit string) error {
	name := strings.TrimSuffix(strings.TrimPrefix(unit, "vl-friend@"), ".service")
	h.b.mu.Lock()
	defer h.b.mu.Unlock()
	if h.b.friendRestartCalls == nil {
		h.b.friendRestartCalls = map[string]int{}
	}
	h.b.friendRestartCalls[name]++
	if err, ok := h.b.friendRestartErr[name]; ok {
		delete(h.b.friendRestartErr, name) // consumed once
		return err
	}
	return nil
}

func (h *fakeHost) FriendBootOK(ctx context.Context, unit string, since time.Time, expectedSHA string) (bool, string, error) {
	name := strings.TrimSuffix(strings.TrimPrefix(unit, "vl-friend@"), ".service")
	h.b.mu.Lock()
	defer h.b.mu.Unlock()
	if err, ok := h.b.friendBootErr[name]; ok {
		delete(h.b.friendBootErr, name) // consumed once
		return false, "", err
	}
	restarts := 0
	if h.b.friendRestartCalls != nil {
		restarts = h.b.friendRestartCalls[name]
	}
	results := h.b.friendBootResults[name]
	// one result per restart; the LAST restart's result is what a fresh boot
	// check sees (index restarts-1). Absent result = boot never OK.
	if restarts > 0 && len(results) >= restarts {
		ok := results[restarts-1]
		if ok {
			return true, h.b.friendBootRev[name], nil
		}
		return false, "", nil
	}
	return false, "", nil
}

// friendNameForURL maps a friend baseURL back to the friend name via its web
// port (the box records name → web_port in friendWebPorts).
func (h *fakeHost) friendNameForURL(baseURL string) string {
	port := ""
	if i := strings.LastIndex(baseURL, ":"); i >= 0 {
		port = baseURL[i+1:]
	}
	h.b.mu.Lock()
	defer h.b.mu.Unlock()
	for name, p := range h.b.friendWebPorts {
		if fmt.Sprintf("%d", p) == port {
			return name
		}
	}
	return port
}

// ── the app (httptest) ──────────────────────────────────────────────────────

func (b *box) serveApp(w http.ResponseWriter, r *http.Request) {
	auth := func() bool {
		b.mu.Lock()
		bad := b.badToken
		b.mu.Unlock()
		b.mu.Lock()
		echo := b.echo500
		b.mu.Unlock()
		if echo {
			http.Error(w, "internal error: request carried "+r.Header.Get("Authorization"), http.StatusInternalServerError)
			return false
		}
		if bad || r.Header.Get("Authorization") != "Bearer "+boxToken {
			http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
			return false
		}
		return true
	}
	switch r.URL.Path {
	case "/api/health":
		b.mu.Lock()
		rev := b.running[:12]
		if b.healthRev != "" {
			rev = b.healthRev
		}
		b.mu.Unlock()
		body := map[string]any{"status": "ok", "time": "x", "revision": rev}
		b.mu.Lock()
		if b.healthNT8 != nil {
			body["nt8"] = b.healthNT8
		}
		if b.healthCMEOpen != nil {
			body["cme_open"] = *b.healthCMEOpen
		}
		if b.healthReopens != "" {
			body["cme_reopens_at"] = b.healthReopens
		}
		b.mu.Unlock()
		json.NewEncoder(w).Encode(body)
	case "/api/maintenance":
		if auth() {
			json.NewEncoder(w).Encode(b.maintenanceView())
		}
	case "/api/installation-gate":
		if auth() {
			json.NewEncoder(w).Encode(b.gateView())
		}
	case "/":
		body, err := os.ReadFile(filepath.Join(b.inst, "web", "dist", "index.html"))
		if err != nil {
			http.Error(w, "no ui", http.StatusServiceUnavailable)
			return
		}
		w.Write(body)
	default:
		http.NotFound(w, r)
	}
}

// ack is the AddOn's current maintenance_ack: it answers the hold ON DISK,
// resent every 5 s (received = the last 5 s tick; age = now − received).
func (b *box) ack() *AckView {
	b.mu.Lock()
	connected, build, stale, ackJob, lag, wall, seq := b.addonConnected, b.addonBuild, b.ackStale, b.ackJob, b.ackLag, b.wallStep, b.addonSeq
	down, connectedAt := b.addonDownSince, b.addonConnectedAt
	b.mu.Unlock()
	if !connected || down > 0 {
		return nil
	}
	st := store.ReadMaintenanceHold(b.data)
	now := b.clock.Now().UTC()
	// The 5 s tick never predates the connection it rides (a connection Start-Process
	// just brought up has not acked before it existed); ackLag still ages it.
	tick := now.Truncate(5 * time.Second)
	if tick.Before(connectedAt) {
		tick = connectedAt.UTC()
	}
	recv := tick.Add(-lag)
	// wallStep shifts ONLY the rendered wall time (the thing the old code
	// compared); AgeMs keeps measuring the monotonic age of the SAME ack.
	a := &AckView{Received: recv.Add(wall).Format(time.RFC3339Nano), AgeMs: now.Sub(recv).Milliseconds(), BuildID: build, AcceptSeq: seq}
	b.mu.Lock()
	b.ackAges = append(b.ackAges, a.AgeMs) // the age sequence the worker OBSERVED
	b.mu.Unlock()
	if st.Held && !st.Corrupt {
		a.Held, a.JobID = true, st.Hold.JobID
	}
	if stale {
		a.AgeMs = 20000
	}
	if ackJob != "" {
		a.JobID = ackJob
	}
	return a
}

func (b *box) maintenanceView() MaintenanceView {
	st := store.ReadMaintenanceHold(b.data)
	v := MaintenanceView{State: "clear", Drained: true, AddonAck: b.ack()}
	if st.Held {
		job, since := st.Hold.JobID, st.Hold.Since
		v.Held, v.State, v.JobID, v.Since = true, "held", &job, &since
	}
	b.mu.Lock()
	if b.maintJob != "" {
		mj := b.maintJob
		v.JobID = &mj
	}
	b.mu.Unlock()
	return v
}

func (b *box) gateView() GateView {
	st := store.ReadMaintenanceHold(b.data)
	b.mu.Lock()
	flat, plannerHeld, simTradeable, omitLeg := b.flat, b.plannerInFlight, b.simTradeable, b.omitLeg
	b.mu.Unlock()
	a := b.ack()
	job := "n/a"
	if st.Held {
		job = st.Hold.JobID
	}
	// The prehold census leg (trader/installation_gate.go): a never-held
	// connection (no ack) PASSES — the other flat legs vouch for it; an ack
	// that exists must be fresh AND flat — except a STALE FLAT census, which
	// passes exactly like no census (prehold-stale-census, owner order
	// 2026-10-02 10:15 CT): a stale census is never stronger evidence than no
	// census, so the second install of one bot process needs no restart.
	preholdCensusPass, preholdCensusDetail := true, "no census — never held"
	if a != nil {
		switch {
		case a.AgeMs > ackMaxAgeMs && flat:
			preholdCensusPass, preholdCensusDetail = true, fmt.Sprintf("census is %d ms old (from an earlier hold) — flat, treated as no census", a.AgeMs)
		case a.AgeMs > ackMaxAgeMs:
			preholdCensusPass, preholdCensusDetail = false, fmt.Sprintf("census ack is %d ms old (max %d) and not flat", a.AgeMs, ackMaxAgeMs)
		default:
			preholdCensusPass, preholdCensusDetail = flat, fmt.Sprintf("flat=%v", flat)
		}
	}
	censusAge := "n/a"
	if a != nil {
		censusAge = fmt.Sprintf("%dms", a.AgeMs)
	}
	// The census is the AddOn's own report: it DISAPPEARS when NT8 exits (the
	// AddOn disconnects). The leg must fail then — reality, not the old fake
	// that let the census survive signalClose (CTO STOP-AND-FIX 2026-10-17).
	censusPass, censusDetail := flat && a != nil, fmt.Sprintf("age=%s — flat=%v", censusAge, flat)
	if a == nil {
		censusDetail = "no census — the AddOn is disconnected"
	}
	legs := []GateLeg{
		{Name: "hold", Pass: st.Held, Detail: "held=" + fmt.Sprint(st.Held)},
		{Name: "go_drained", Pass: st.Held, Detail: "barrier engaged"},
		{Name: "in_flight_sends", Pass: true, Detail: "0"},
		{Name: "queued_signals", Pass: true, Detail: "0"},
		{Name: "planner_in_flight", Pass: !plannerHeld, Detail: func() string {
			if plannerHeld {
				return "waiting for the AI plan (started 12:03:05)"
			}
			return "none"
		}()},
		{Name: "traders_nt8", Pass: true, Detail: "1 NT8 trader"},
		{Name: "addon_ack", Pass: st.Held && a != nil && a.Held && a.JobID == job, Detail: "ack"},
		{Name: "addon_census", Pass: censusPass, Detail: censusDetail},
		{Name: "addon_census_prehold", Pass: preholdCensusPass, Detail: preholdCensusDetail},
		{Name: "ledger_exposure", Pass: flat, Detail: "arms"},
		{Name: "sim_accounts", Pass: simTradeable, Detail: func() string {
			if simTradeable {
				return "1 bound account(s) SIM-tradeable"
			}
			return "t1: bound account Sim101 is not SIM-tradeable"
		}()},
		{Name: "trader_cutover:t1", Pass: flat && !b.cutoverStale, Detail: func() string {
			if b.cutoverStale {
				return "working_orders: snapshot stale (AddOn down)"
			}
			return "legs 1,2,4"
		}()},
	}
	if omitLeg != "" {
		filtered := legs[:0]
		for _, l := range legs {
			if l.Name != omitLeg {
				filtered = append(filtered, l)
			}
		}
		legs = filtered
	}
	ready := true
	for _, l := range legs {
		ready = ready && l.Pass
	}
	gv := GateView{Ready: ready, JobID: job, Legs: legs, Traders: []string{"t1"}, Note: "test"}
	// UPDATER-NT8-CLOSED: the fake gate mirrors trader/installation_gate.go —
	// the nt8_absent view is ATTACHED whenever an NT8 trader exists (also when
	// the link is up: eligible=false, ready=false), and its flags are computed
	// from the knobs; the override probes the worker's own eligibility check.
	b.mu.Lock()
	downSince, inflight, queued, planner, sim, dbOpen := b.addonDownSince, b.absentInflight, b.absentQueued, b.absentPlanner, b.absentSim, b.absentDbOpen
	override, eligible, ready := b.absentOverride, b.absentEligible, b.absentReady
	if override && b.absentFlapAt > 0 {
		b.absentViewReads++
		if b.absentViewReads >= b.absentFlapAt {
			eligible, ready = false, true // flap: eligible is gone, ready lies
		}
	}
	b.mu.Unlock()
	abs := &NT8AbsentView{}
	if override {
		abs.Eligible, abs.Ready = eligible, ready
		if ready {
			abs.LinkDownSince = "2026-09-28T04:00:00Z"
		}
	} else if downSince > 0 {
		downAt := b.clock.Now().Add(-downSince)
		abs.Eligible = downSince >= 60*time.Second
		abs.LinkDownSince = downAt.UTC().Format(time.RFC3339Nano)
	}
	if abs.Eligible || ready {
		absLegs := []GateLeg{
			{Name: "hold", Pass: st.Held, Detail: "held=" + fmt.Sprint(st.Held)},
			{Name: "go_drained", Pass: st.Held, Detail: "barrier engaged"},
			{Name: "in_flight_sends", Pass: !inflight, Detail: fmt.Sprintf("in_flight_sends=%v", inflight)},
			{Name: "queued_signals", Pass: queued == 0, Detail: fmt.Sprintf("queued_signals=%d", queued)},
			{Name: "planner_in_flight", Pass: !planner, Detail: "none"},
			{Name: "ledger_exposure", Pass: flat, Detail: fmt.Sprintf("flat=%v", flat)},
			{Name: "sim_accounts", Pass: sim, Detail: "Sim101 tradeable"},
			{Name: "db_open_positions", Pass: !dbOpen, Detail: "0 open rows"},
		}
		abs.Ready = true
		for _, l := range absLegs {
			abs.Ready = abs.Ready && l.Pass
		}
		abs.Legs = absLegs
	}
	gv.NT8Absent = abs
	return gv
}

// ── files ───────────────────────────────────────────────────────────────────

func binaryBody(sha string) string { return "VLBIN rev=" + sha + " modified=false\n" }

func parseBinaryBody(p string) (sha, modified string) {
	b, err := os.ReadFile(p)
	if err != nil {
		return "", ""
	}
	for _, f := range strings.Fields(string(b)) {
		if v, ok := strings.CutPrefix(f, "rev="); ok {
			sha = v
		}
		if v, ok := strings.CutPrefix(f, "modified="); ok {
			modified = v
		}
	}
	return sha, modified
}

func writeFile(t *testing.T, p, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func copyFile(src, dst string) error {
	b, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	return os.WriteFile(dst, b, 0o755)
}

func copyTree(src, dst string) error {
	return filepath.Walk(src, func(p string, fi os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		if fi.IsDir() {
			return os.MkdirAll(filepath.Join(dst, rel), 0o755)
		}
		return copyFile(p, filepath.Join(dst, rel))
	})
}

// allBytes is every file under the dirs, concatenated (for leak scans).
func allBytes(t *testing.T, dirs ...string) map[string][]byte {
	t.Helper()
	out := map[string][]byte{}
	for _, d := range dirs {
		filepath.Walk(d, func(p string, fi os.FileInfo, err error) error {
			if err != nil || fi.IsDir() || fi.Mode()&os.ModeSocket != 0 {
				return nil
			}
			if b, err := os.ReadFile(p); err == nil {
				out[p] = b
			}
			return nil
		})
	}
	return out
}

func sortedKeys(m map[string][]byte) []string {
	k := make([]string, 0, len(m))
	for p := range m {
		k = append(k, p)
	}
	sort.Strings(k)
	return k
}

// resumeRequest is the attended CLI's frame (a _test.go file is outside the
// resume census by design: it is never linked into a binary).
func resumeRequest(jobID string) updaterwire.Request { return updaterwire.NewResume(jobID) }

func updaterwireInstallOf(jobID string) updaterwire.Request {
	return updaterwire.NewInstall(boxReleaseID, jobID)
}

func updaterwireStatusOf(jobID string) updaterwire.Request { return updaterwire.NewStatus(jobID) }
