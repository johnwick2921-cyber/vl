// m337 — the AddOn source is snapshotted against VL_BUILD_ID.
//
// The class-6 hole this closes: #45 shipped a source change to
// ninjascript/VLTraderTCPClient.cs (m227 bug-hunt #4: order_update de-dupe keys
// on state+filled) WITHOUT bumping VL_BUILD_ID, so the #43 and #45 AddOns
// reported the same build id and a bot could print match=yes against the older
// DLL. This pin records a sha256 over every ninjascript/*.cs file PAIRED with
// the VL_BUILD_ID the snapshot was taken at: if the .cs text changes without the
// build id moving, the test fails and tells the author to bump it.
package trader

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"testing"
)

// addonSourceSnapshots is the APPEND-ONLY list of (VL_BUILD_ID, sha256 over
// ninjascript/*.cs) pairs, oldest first; the LAST pair is the source as it is now.
// Bumping the AddOn means: bump VL_BUILD_ID in VLTraderTCPClient.cs and APPEND one
// pair {new id, new sha}. A build id appears once, so moving the sha under the same
// id by appending is red (fix/addon-builder-nt8-819-1125 review P1-2: the updater's
// "the placed AddOn is already the release's build" reads the id, and the install
// path trusts a build id only when it moved). Editing a recorded pair in place is a
// change to a value that is already on record: no test can see it, a reviewer must.
type addonSourceSnapshot struct{ build, sha string }

var addonSourceSnapshots = []addonSourceSnapshot{
	{build: "2026-10-22-d", sha: "c8f71a6556634b8803a168d4563d968d867f56ef34547ac9718a5c4f4b266a8c"},
	{build: "2026-11-29-r", sha: "5fa6aebd101793c204f5c38e7999818d27752bb0c2027f80f2f356a53ccedbf5"}, // real account (2026-11-29)
	{build: "2026-11-29-s", sha: "1c62d164b393d1b1e95075edcfe070d1063d0bab79e0dc01d116ed509e5e7bf6"}, // real account review round 2: seq floor per connection, resting-entry cancel, qty reduce-only stop
	{build: "2026-11-29-t", sha: "79b317e8a8c14eeaa6e0d65f280f6ca4950efe6dcc415fec17446148cf1c0c4b"}, // real account final review: cancel falls back to the account's Orders after a restart (entry only), report from the order's own account, second wall refuses while a working entry rests
	{build: "2026-12-05-a", sha: "7eb5c44a4761be9f0b6c2335ec15024894d568f317bcfd2c82ca868f3294487b"}, // connected gate: no BarsRequest until a data connection is Connected and the trading hours are loaded (NT8 crash 2026-12-05 13:18:20)
	{build: "2026-12-05-b", sha: "ff8661ad27d6a545eca2f4d1fee91f28aa1896301ae99087ccf9bdfdae19e7c3"}, // review round 2: the gate keys on the SERVING data connection (Instrument.GetMarketDataConnection; every price connection when unread) held Connected 30 s without a break (clock restarted by every status event); retry probes first then takes the queue in one lock
	{build: "2026-12-07-a", sha: "472b1273bd4e6e3786a6c5e9ec606db27e2c1c7b29b857e4ba12957531f62268"}, // contract roll (live audit P1-A): entry refused unless the frame's contract, NT8's front month and the bars agree; closes/protective stops on the HELD contract; subscribed ACK on every rebuild + front-month-move rebuild; ACK/heartbeat report front month, bars contract and NT8's next rollover (VLContractRoll.cs). Re-pinned once in the audit-fix review round (2026-12-08, never shipped as 93ff2112…): a roll rebuild does not carry the old contract's dedup cursor (harness K6)
	{build: "2026-12-08-a", sha: "8f49943f0fa2bb8841db370f5197824fe712dcee3d1511b48f60e1233448d98c"}, // audit-fix round 3: F2 modify_bracket acts on a leg's RESTORED orders after a restart (VLBracketRecovery, same-OCO TP only); F3 the roll watchdog rebuilds only on NT8's own front month (RollTrigger), ACK front_source; F6 a failed positions read refuses close/stop instead of the front month
	{build: "2026-12-08-b", sha: "5a23671ba7da358a51a85a3dcef1dd343f22d5d4d4f64736a8cc27dcaa5bc34f"}, // audit-fix round 4: G1 a reconnect / re-subscribe re-opens the already-named contract on the date-rule fallback (ResolveForSubscribe, KeepNamedContract); G2 restored brackets' accounts hooked (ModifyRestoredBracket + every account with a live VL exit order, at start and on connect); G3 the subscribed ACK before the requests; G5 receipts carry order_qty + leg_filled_qty (VLBracketRecovery.LegFilledQty)
}

const addonSourceDir = "../ninjascript"

// addonSourceFilesSHA256 hashes every ninjascript/*.cs file in lexical order,
// concatenated raw. The set is globbed, so an ADDED or REMOVED .cs also moves
// the hash — the snapshot covers the whole AddOn source, not one file.
func addonSourceFilesSHA256() (string, error) {
	matches, err := filepath.Glob(addonSourceDir + "/*.cs")
	if err != nil {
		return "", err
	}
	sort.Strings(matches)
	h := sha256.New()
	for _, path := range matches {
		b, err := os.ReadFile(path)
		if err != nil {
			return "", err
		}
		h.Write(b)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// addonBuildIDFromSource reads VL_BUILD_ID straight out of the C# source so the
// pin cannot go green on a typo in a restated copy (A24).
func addonBuildIDFromSource() string {
	b, err := os.ReadFile(addonSourceDir + "/VLTraderTCPClient.cs")
	if err != nil {
		return ""
	}
	m := regexp.MustCompile(`VL_BUILD_ID\s*=\s*"([^"]+)"`).FindStringSubmatch(string(b))
	if m == nil {
		return ""
	}
	return m[1]
}

// checkAddonSourceSnapshot is the rule over the list: build ids and shas are each
// unique; the current source (sum, id) must be the LAST pair; a source that moved while
// VL_BUILD_ID names an already-recorded build is "bump VL_BUILD_ID", and a new id is
// "append the pair".
func checkAddonSourceSnapshot(sum, id string, hist []addonSourceSnapshot) error {
	if len(hist) == 0 {
		return fmt.Errorf("no recorded AddOn source snapshot")
	}
	ids, shas := map[string]bool{}, map[string]bool{}
	for _, p := range hist {
		if ids[p.build] {
			return fmt.Errorf("build id %q is recorded twice — a build id names exactly one AddOn source: bump VL_BUILD_ID instead of recording a second sha for %q", p.build, p.build)
		}
		if shas[p.sha] {
			return fmt.Errorf("sha %s is recorded twice", p.sha)
		}
		ids[p.build], shas[p.sha] = true, true
	}
	last := hist[len(hist)-1]
	if sum == last.sha && id == last.build {
		return nil // the AddOn source is exactly the last snapshot
	}
	for _, p := range hist {
		if p.build == id {
			return fmt.Errorf("ninjascript/*.cs changed (sha %s) but VL_BUILD_ID is still %q, recorded with sha %s — bump VL_BUILD_ID in VLTraderTCPClient.cs and APPEND {%q-new, %s}", sum, id, p.sha, id, sum)
		}
	}
	return fmt.Errorf("ninjascript/*.cs changed and VL_BUILD_ID moved to %q — APPEND {build: %q, sha: %q} to addonSourceSnapshots (never edit a recorded pair)", id, id, sum)
}

// TestAddonSourceSnapshotTracksBuildID — the current ninjascript/*.cs sha256 paired
// with VL_BUILD_ID must be the last recorded pair. Mutant: change a .cs comment
// without bumping → RED; change it and append a pair with the SAME id → RED.
func TestAddonSourceSnapshotTracksBuildID(t *testing.T) {
	sum, err := addonSourceFilesSHA256()
	if err != nil {
		t.Fatalf("cannot hash ninjascript/*.cs: %v", err)
	}
	if err := checkAddonSourceSnapshot(sum, addonBuildIDFromSource(), addonSourceSnapshots); err != nil {
		t.Fatal(err)
	}
}

// TestAddonSourceSnapshotRuleRefusesAMovedShaWithoutABump pins the rule itself on
// synthetic pairs, so it is red without touching the real source.
func TestAddonSourceSnapshotRuleRefusesAMovedShaWithoutABump(t *testing.T) {
	a1 := addonSourceSnapshot{"2026-10-22-d", "s1"}
	a2 := addonSourceSnapshot{"2026-10-22-d", "s2"} // the same id, a new sha
	b2 := addonSourceSnapshot{"2026-11-28-a", "s2"}
	for _, c := range []struct {
		name    string
		sum, id string
		hist    []addonSourceSnapshot
		ok      bool
	}{
		{"unchanged", "s1", a1.build, []addonSourceSnapshot{a1}, true},
		{"source moved, id not bumped, list untouched", "s2", a1.build, []addonSourceSnapshot{a1}, false},
		{"source moved, id not bumped, a pair appended with the same id", "s2", a1.build, []addonSourceSnapshot{a1, a2}, false},
		{"source moved, id bumped, pair appended", "s2", b2.build, []addonSourceSnapshot{a1, b2}, true},
		{"source moved, id bumped, pair not appended", "s2", b2.build, []addonSourceSnapshot{a1}, false},
		{"source back to an older snapshot under the new id", "s1", b2.build, []addonSourceSnapshot{a1, b2}, false},
		{"the same sha recorded twice", "s2", b2.build, []addonSourceSnapshot{{"2026-10-01-a", "s2"}, b2}, false},
	} {
		err := checkAddonSourceSnapshot(c.sum, c.id, c.hist)
		if (err == nil) != c.ok {
			t.Errorf("%s: err %v, want ok=%v", c.name, err, c.ok)
		}
	}
}

// TestAddonSourceForbidsRFormatOnIntegralFields — m373 P0: e.Filled is an int,
// so `e.Filled.ToString("R", …)` throws a FormatException on EVERY order_update
// ("R" is float/double-only), which starved Go of order_update frames since the
// #45 boot (47× "order_update frame failed: Format specifier was invalid" in the
// NT8 log). The double/float uses of "R" in the JSON value emitter (v is double /
// v is float f) are LEGITIMATE and must stay. MUTANT: restore `.Filled.ToString("R"`
// (or `.Quantity.ToString("R"`) → this test RED.
func TestAddonSourceForbidsRFormatOnIntegralFields(t *testing.T) {
	forbidden := []string{
		`.Filled.ToString("R"`,
		`.Quantity.ToString("R"`,
	}
	matches, err := filepath.Glob(addonSourceDir + "/*.cs")
	if err != nil {
		t.Fatalf("glob ninjascript/*.cs: %v", err)
	}
	for _, path := range matches {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		for _, pat := range forbidden {
			if bytes.Contains(b, []byte(pat)) {
				t.Fatalf("%s contains %q — an int/long field formatted with \"R\" throws FormatException; drop the \"R\" (m373)", path, pat)
			}
		}
	}
}
