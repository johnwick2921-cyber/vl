// Package updatereadiness answers, BEFORE the owner presses Update, whether
// this box can do the one-click walk-away update hands-free (W-ADDON-ONE-CLICK,
// owner order 2026-10-17: "click Update, then nothing else"). Check returns one
// row per precondition with ok and a plain-words fix that a caller of
// GET /api/updates/readiness can show (no page calls it).
//
// Every probe is read-only. The tests use fake directories only; nothing here
// ever touches the real NinjaTrader install or a live process.
package updatereadiness

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"vl/internal/addonbuild"
)

// Item is one precondition: ok, and a plain-words fix when it is not.
type Item struct {
	Item string `json:"item"`
	OK   bool   `json:"ok"`
	Fix  string `json:"fix"`
	// Detail is optional extra evidence (a version, a connection list).
	Detail string `json:"detail,omitempty"`
}

// Runner runs one external command and returns its combined output. Tests pass
// a fake; production passes RunViaExec.
type Runner func(ctx context.Context, name string, args ...string) ([]byte, error)

// Config carries the NinjaTrader Documents folder and the seams.
type Config struct {
	// DocsDir is the NinjaTrader 8 Documents folder (the WSL path, e.g.
	// /mnt/c/Users/<u>/Documents/NinjaTrader 8). Empty → Detect is used.
	DocsDir string
	// Detect finds the single NT8 Documents folder. nil → DefaultDetect, the scan
	// of /mnt/c/Users/*/Documents/NinjaTrader 8 only (not OneDrive, not
	// VL_NT8_DOCS_DIR; the updater's addonbuild.Detect also scans OneDrive).
	Detect func() (string, error)
	// Run executes a command; nil → the powershell probe fails closed.
	Run Runner
	// Accounts returns the best-known NT account list — the LIVE list now when
	// the AddOn is connected, else the last persisted snapshot (DS-108's
	// persistence). nil → the accounts item fails closed ("no accounts known").
	Accounts func(ctx context.Context) (AccountsInfo, error)
	// AddOnBuild returns the running AddOn build id vs the release's. nil →
	// the item reports it as checked during the update (the worker owns the
	// release side of the comparison).
	AddOnBuild func(ctx context.Context) (AddOnBuildInfo, error)
	// RealFlat reports a non-SIM account that a trader's owner-confirmed real
	// account binding holds AND that NT8 shows flat with no working orders
	// (2026-11-29). nil → every non-SIM account fails, as before.
	RealFlat func(name string) bool
}

// Account is one NinjaTrader account as the AddOn reports it.
type Account struct {
	Name  string `json:"name"`
	IsSim bool   `json:"is_sim"`
}

// AccountsInfo is the best-known account list: Live is true when it came from
// the connected AddOn just now, false when it is the last persisted snapshot
// (SeenAt is when that snapshot was received).
type AccountsInfo struct {
	Live     bool      `json:"live"`
	SeenAt   time.Time `json:"seen_at,omitempty"`
	Accounts []Account `json:"accounts"`
}

// AddOnBuildInfo carries the two sides of the "AddOn build in NT8 vs release"
// comparison. Running is the build id the connected AddOn last reported (empty
// when NT8 is closed / never said hello); Release is the AddOn build the
// release installs (empty when the caller does not know it — e.g. the bot's
// readiness page, where the worker owns the release side).
type AddOnBuildInfo struct {
	Running string `json:"running,omitempty"`
	Release string `json:"release,omitempty"`
}

// RunViaExec is the production Runner.
func RunViaExec(timeout time.Duration) Runner {
	return func(ctx context.Context, name string, args ...string) ([]byte, error) {
		cctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		return exec.CommandContext(cctx, name, args...).CombinedOutput()
	}
}

// DefaultDetect finds the single /mnt/c/Users/*/Documents/NinjaTrader 8 whose
// bin/Custom exists; 0 or >1 is an error naming what it saw.
func DefaultDetect() (string, error) {
	users, err := filepath.Glob("/mnt/c/Users/*")
	if err != nil {
		return "", err
	}
	var hits []string
	for _, u := range users {
		docs := filepath.Join(u, "Documents", "NinjaTrader 8")
		if fi, err := os.Stat(filepath.Join(docs, "bin", "Custom")); err == nil && fi.IsDir() {
			hits = append(hits, docs)
		}
	}
	switch len(hits) {
	case 0:
		return "", fmt.Errorf("no NinjaTrader 8 Documents folder under /mnt/c/Users/*")
	case 1:
		return hits[0], nil
	default:
		sort.Strings(hits)
		return "", fmt.Errorf("more than one NinjaTrader 8 Documents folder: %s", strings.Join(hits, ", "))
	}
}

func (c Config) docsDir() (string, error) {
	if c.DocsDir != "" {
		return c.DocsDir, nil
	}
	detect := c.Detect
	if detect == nil {
		detect = DefaultDetect
	}
	return detect()
}

// windowsPath renders a WSL /mnt/<drive>/… path as C:\… for powershell.exe.
func windowsPath(wsl string) string {
	p := filepath.ToSlash(wsl)
	if len(p) >= 6 && strings.HasPrefix(p, "/mnt/") {
		drive := strings.ToUpper(p[5:6])
		rest := strings.TrimPrefix(p[6:], "/")
		return drive + `:\` + strings.ReplaceAll(rest, "/", `\`)
	}
	return strings.ReplaceAll(p, "/", `\`)
}

// Check runs every precondition and returns them in a stable order:
// docs dir, compiler, powershell, connect-on-startup, migration, accounts,
// addon build.
func Check(ctx context.Context, c Config) []Item {
	out := make([]Item, 0, 7)

	docs, err := c.docsDir()
	if err != nil {
		out = append(out, Item{Item: "NT8 Documents folder", OK: false, Fix: "NinjaTrader 8 is not installed (or not found). Install NinjaTrader 8, then press Update again.", Detail: err.Error()})
		// The rest depends on the docs dir; report them as not-checkable.
		for _, row := range [][2]string{
			{"NT8 Roslyn compiler", "The NinjaTrader folder is missing — see the first item."},
			{"Connect on startup", "The NinjaTrader folder is missing — see the first item."},
			{"One-time AddOn migration", "The NinjaTrader folder is missing — see the first item."},
		} {
			out = append(out, Item{Item: row[0], OK: false, Fix: row[1]})
		}
		// powershell, accounts and the addon build are independent of the
		// docs dir.
		out = append(out, checkPowershell(ctx, c))
		out = append(out, checkAccounts(ctx, c))
		out = append(out, checkAddOnBuild(ctx, c))
		return out
	}

	out = append(out, Item{Item: "NT8 Documents folder", OK: true, Fix: ""})
	out = append(out, checkCompiler(ctx, c, docs))
	out = append(out, checkPowershell(ctx, c))
	out = append(out, checkConnectOnStartup(docs))
	out = append(out, checkMigration(docs))
	out = append(out, checkAccounts(ctx, c))
	out = append(out, checkAddOnBuild(ctx, c))
	return out
}

func checkCompiler(ctx context.Context, c Config, docs string) Item {
	it := Item{Item: "NT8 Roslyn compiler"}
	// GAP 2: file presence alone is not enough. THIS bot's embedded
	// build-addon.ps1 loads Roslyn from NT8's bin, resolves its dependencies and
	// compiles one small AddOn type (of NinjaTrader.Core): red when
	// NinjaTrader.Core or the compiler cannot be used. It does not test the
	// release's AddOn source, nor the updater (which builds with its own copy),
	// and it need not look where the updater looks: no Exe is set here, so the
	// script always gets C:\Program Files\NinjaTrader 8\bin, and DefaultDetect
	// takes /mnt/c/Users/*/Documents only (no OneDrive). The updater honours
	// VL_NT8_DOCS_DIR, and VL_NT8_EXE when it is written with forward slashes
	// (addonbuild.nt8BinWindows), and also looks in OneDrive. The caller
	// (handleUpdatesReadiness) gives each command 10 s: a slower probe is red.
	ok, detail := addonbuild.CompilerProbe(ctx, addonbuild.Config{
		DocsDir:       docs,
		PowerShellExe: "powershell.exe",
		Run:           c.Run,
	})
	it.OK = ok
	it.Detail = detail
	if !ok {
		it.Fix = "NinjaTrader's built-in Roslyn compiler could not compile through the no-SDK build script — reinstall or repair NinjaTrader 8 (Control Panel → NinjaTrader → Repair), then press Update again."
	}
	return it
}

var (
	openTagRe = regexp.MustCompile(`<([A-Za-z0-9]+Options)>`)
	csuRe     = regexp.MustCompile(`<ConnectOnStartup>(true|false)</ConnectOnStartup>`)
	nameRe    = regexp.MustCompile(`<Name>([^<]*)</Name>`)
)

type connection struct {
	block, name, csu string
}

// parseConnections reads the <ConnectOptions> blocks of Config.xml: one
// connection per <ConnectOnStartup> element, associated with its enclosing
// <XxxOptions> block and the connection's <Name>.
func parseConnections(xml string) []connection {
	opens := openTagRe.FindAllStringSubmatchIndex(xml, -1)
	csus := csuRe.FindAllStringSubmatchIndex(xml, -1)
	names := nameRe.FindAllStringSubmatchIndex(xml, -1)

	var conns []connection
	for _, csu := range csus {
		pos := csu[0]
		// The enclosing block is the nearest preceding <XxxOptions> open that
		// is not the <ConnectOptions> wrapper itself.
		block := ""
		blockStart := -1
		for i := len(opens) - 1; i >= 0; i-- {
			tag := xml[opens[i][2]:opens[i][3]]
			if opens[i][0] < pos && tag != "ConnectOptions" {
				block = tag
				blockStart = opens[i][1]
				break
			}
		}
		// The connection <Name> is the last <Name> between the block open and
		// this ConnectOnStartup element.
		name := ""
		for i := range names {
			if names[i][0] > blockStart && names[i][0] < pos {
				name = xml[names[i][2]:names[i][3]]
			}
		}
		conns = append(conns, connection{block: block, name: strings.TrimSpace(name), csu: xml[csu[2]:csu[3]]})
	}
	return conns
}

func checkConnectOnStartup(docs string) Item {
	it := Item{Item: "Connect on startup"}
	xml, err := os.ReadFile(filepath.Join(docs, "Config.xml"))
	if err != nil {
		it.OK = false
		it.Fix = "Could not read NinjaTrader's Config.xml — open NinjaTrader → Connections and tick 'Connect on startup' on the Tradovate connection, then save."
		it.Detail = err.Error()
		return it
	}
	var tradovate []string
	anyTrue := false
	for _, conn := range parseConnections(string(xml)) {
		if strings.Contains(conn.block, "Tradovate") {
			state := conn.csu == "true"
			tradovate = append(tradovate, fmt.Sprintf("%s=%s", conn.name, onOff(state)))
			if state {
				anyTrue = true
			}
		}
	}
	it.Detail = strings.Join(tradovate, ", ")
	if anyTrue {
		it.OK = true
		return it
	}
	it.OK = false
	it.Fix = "No Tradovate connection has 'Connect on startup' ticked — open NinjaTrader → Connections → configure the Tradovate connection → tick 'Connect on startup' → save."
	return it
}

func onOff(b bool) string {
	if b {
		return "on"
	}
	return "off"
}

func checkPowershell(ctx context.Context, c Config) Item {
	it := Item{Item: "PowerShell reachable"}
	if c.Run == nil {
		it.OK = false
		it.Fix = "PowerShell could not be probed (no command runner)."
		return it
	}
	if _, err := c.Run(ctx, "powershell.exe", "-NoProfile", "-NonInteractive", "-Command", "exit 0"); err != nil {
		it.OK = false
		it.Fix = "PowerShell is not reachable from WSL — the update needs it to build and restart NinjaTrader. Enable WSL→Windows interop (or install PowerShell), then press Update again."
		return it
	}
	it.OK = true
	return it
}

func checkMigration(docs string) Item {
	it := Item{Item: "One-time AddOn migration"}
	addons := filepath.Join(docs, "bin", "Custom", "AddOns")
	matches, _ := filepath.Glob(filepath.Join(addons, "VL*.cs"))
	if len(matches) == 0 {
		it.OK = true
		return it
	}
	it.OK = false
	it.Fix = "The old VL*.cs files are still in NinjaTrader's AddOns folder — the very first update needs ONE F5 in NinjaTrader after they are moved out, and only that once."
	it.Detail = fmt.Sprintf("%d file(s): %s", len(matches), strings.Join(matches, ", "))
	return it
}

// checkAccounts is the sim_accounts readiness leg (release #35, owner 10:0x CT:
// the first install stalled because NT8 was closed and the bot had never seen
// the accounts). OK needs at least one account AND every account SIM; the
// detail says "live" or "last seen hh:mm" so the owner knows which list the
// gate will use.
func checkAccounts(ctx context.Context, c Config) Item {
	it := Item{Item: "NinjaTrader accounts known"}
	if c.Accounts == nil {
		it.OK = false
		it.Fix = "The bot has not seen NinjaTrader's accounts — open NinjaTrader once and log in to Tradovate, then press Update again."
		return it
	}
	info, err := c.Accounts(ctx)
	if err != nil {
		it.OK = false
		it.Fix = "The bot could not read NinjaTrader's accounts — open NinjaTrader once and log in to Tradovate, then press Update again."
		it.Detail = err.Error()
		return it
	}
	if len(info.Accounts) == 0 {
		it.OK = false
		it.Fix = "The bot has not seen NinjaTrader's accounts — open NinjaTrader once and log in to Tradovate, then press Update again."
		return it
	}
	names := make([]string, 0, len(info.Accounts))
	var liveAccounts []string
	for _, a := range info.Accounts {
		names = append(names, a.Name+"="+onOff(a.IsSim))
		if !a.IsSim {
			// REAL ACCOUNT (2026-11-29): the owner-confirmed real account, flat
			// with no working orders, does not block Update.
			if c.RealFlat != nil && c.RealFlat(a.Name) {
				names[len(names)-1] = a.Name + "=real-confirmed-flat"
				continue
			}
			liveAccounts = append(liveAccounts, a.Name)
		}
	}
	source := "live"
	if !info.Live {
		if info.SeenAt.IsZero() {
			source = "last seen (time unknown)"
		} else {
			source = "last seen " + info.SeenAt.Format("15:04")
		}
	}
	it.Detail = source + " — " + strings.Join(names, ", ")
	if len(liveAccounts) > 0 {
		it.OK = false
		it.Fix = "Account " + strings.Join(liveAccounts, ", ") + " is not SIM — the bot only trades SIM. Make every account SIM, then press Update again."
		return it
	}
	it.OK = true
	return it
}

// checkAddOnBuild is INFORMATIONAL, never a blocker: the walk-away update
// rebuilds, places and restarts NinjaTrader on any mismatch, so no owner action
// is ever needed here. It reports the two build ids the caller knows.
func checkAddOnBuild(ctx context.Context, c Config) Item {
	it := Item{Item: "AddOn build in NT8 vs release"}
	if c.AddOnBuild == nil {
		it.OK = true
		it.Detail = "checked during the update (the worker compares the AddOn build after install)"
		return it
	}
	b, err := c.AddOnBuild(ctx)
	if err != nil {
		it.OK = true
		it.Detail = "could not read the AddOn build (" + err.Error() + ") — the update rebuilds it regardless"
		return it
	}
	switch {
	case b.Running == "" && b.Release == "":
		it.Detail = "NinjaTrader is closed — the update builds + places, then starts NinjaTrader"
	case b.Running == "":
		it.Detail = "NinjaTrader is closed — the update builds + places AddOn build " + b.Release + ", then starts NinjaTrader"
	case b.Release == "":
		it.Detail = "NT8 runs " + b.Running + " — the release AddOn build is compared during the update"
	case b.Running == b.Release:
		it.Detail = "NT8 runs " + b.Running + " — matches the release"
	default:
		it.Detail = "NT8 runs " + b.Running + ", release is " + b.Release + " — the update rebuilds + restarts NinjaTrader"
	}
	it.OK = true
	return it
}
