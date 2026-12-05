package trader

import (
	"os"
	"strings"
	"testing"
)

// fix/nt8-autostart-1205 — the AddOn's CONNECTED GATE (build 2026-12-05-a).
//
// The gate's decision and the bars manager's queue/retry are pinned at RUNTIME
// by the C# callback harness (deploy/addon/harness: G0–G7, compiled against the
// production VLBarsSubscriptionManager.cs + VLBarsRequestGate.cs). Two wires live
// in files the harness cannot compile (they need the real NinjaTrader types), so
// they are pinned here on the source, the way addon_source_snapshot pins the id:
//   - VLTraderTCPClient.OnVLConnectionStatusUpdate tells the bars manager about
//     EVERY status change (the retry of a subscribe queued while NT8 was still
//     connecting — 2026-12-05 13:18:18 — runs off this call);
//   - the history-pull manager is built WITH the gate, and VLHistoryPull answers
//     a not-ready pull before it constructs any BarsRequest.

func readAddonSource(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(addonSourceDir + "/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// methodBody returns the text from the method's signature to the next
// top-level member (good enough for a pin: it must contain the call).
func methodBody(t *testing.T, src, sig string) string {
	t.Helper()
	i := strings.Index(src, sig)
	if i < 0 {
		t.Fatalf("no %q in the AddOn source", sig)
	}
	rest := src[i+len(sig):]
	if j := strings.Index(rest, "\n        private "); j >= 0 {
		rest = rest[:j]
	}
	return rest
}

func TestAddonStatusChangeRetriesTheQueuedBarsRequests(t *testing.T) {
	src := readAddonSource(t, "VLTraderTCPClient.cs")
	body := methodBody(t, src, "private void OnVLConnectionStatusUpdate(object sender, ConnectionStatusEventArgs e)")
	if !strings.Contains(body, "barsManager?.OnDataConnectionStatusChanged();") {
		t.Fatal("OnVLConnectionStatusUpdate must call barsManager?.OnDataConnectionStatusChanged() on every status change — a subscribe queued while NT8 was connecting would otherwise wait for the 60 s backoff")
	}
}

func TestAddonHistoryPullIsGated(t *testing.T) {
	cli := readAddonSource(t, "VLTraderTCPClient.cs")
	if !strings.Contains(cli, "new VLHistoryPullManager(SendFrame, LogInfo, LogWarn,\n                    () => barsManager != null ? barsManager.ProbeWaitingFor() : null)") {
		t.Fatal("the history-pull manager must be built with the bars manager's ProbeWaitingFor gate")
	}
	hp := readAddonSource(t, "VLHistoryPull.cs")
	gate := strings.Index(hp, "gateWaitingFor != null ? gateWaitingFor() : null")
	ctor := strings.Index(hp, "request = new BarsRequest(instrument, from, to);")
	if gate < 0 || ctor < 0 || gate > ctor {
		t.Fatalf("VLHistoryPull must read the gate BEFORE it constructs the BarsRequest (gate at %d, ctor at %d)", gate, ctor)
	}
}

// Every BarsRequest construction in the AddOn sits behind the gate: the two
// managers are the only files that make one.
func TestAddonEveryBarsRequestSiteIsKnown(t *testing.T) {
	for _, f := range []string{"VLTraderTCPClient.cs", "VLContractResolver.cs", "VLInstrumentLookup.cs", "VLRealAccountAuth.cs", "ConnectJsonParser.cs", "VLBarsRequestGate.cs"} {
		if strings.Contains(readAddonSource(t, f), "= new BarsRequest(") {
			t.Errorf("%s constructs a BarsRequest outside the gated managers", f)
		}
	}
	bm := readAddonSource(t, "VLBarsSubscriptionManager.cs")
	if n := strings.Count(bm, "request = new BarsRequest("); n != 1 {
		t.Fatalf("VLBarsSubscriptionManager constructs %d BarsRequests, want 1 (Subscribe, reached only through the gated HandleBarsSubscribe / OnConnectionReconnected)", n)
	}
}
