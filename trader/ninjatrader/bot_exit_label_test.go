package ninjatrader

import (
	"testing"
	"time"

	ntwire "vl/provider/ninjatrader"
	"vl/store"
)

// P1-B (audit 2026-12-07): the bot's own exit expectation is consumed by the
// FIRST matching receipt, never matches another leg/side/account, and expires
// after botExitLabelTTL (a later human flatten is never mislabelled).
func TestBotExitCauseMatchingAndTTL(t *testing.T) {
	s := ntwire.NewTCPServer(nil)
	tr := NewTCPTrader(s, "MNQ", "SimP1B")
	now := time.Now()

	tr.NoteBotLegExit("sig-a", 2)
	if got := botExitCause(ntwire.PositionClosePayload{SignalID: "sig-a", Leg: 1, ExitReason: "tp", Account: "SimP1B"}, "MNQ", now); got != "" {
		t.Fatalf("another leg must not match, got %q", got)
	}
	if got := botExitCause(ntwire.PositionClosePayload{SignalID: "sig-a", Leg: 2, ExitReason: "sl", Account: "SimP1B"}, "MNQ", now); got != "" {
		t.Fatalf("the leg's STOP filling is not the bot's exit, got %q", got)
	}
	if got := botExitCause(ntwire.PositionClosePayload{SignalID: "sig-a", Leg: 2, ExitReason: "tp", Account: "SimP1B"}, "MNQ", now); got != store.CloseReasonBotExit {
		t.Fatalf("the leg's own TP fill after the bot re-priced it = %q, want bot_exit", got)
	}
	if got := botExitCause(ntwire.PositionClosePayload{SignalID: "sig-a", Leg: 2, ExitReason: "tp", Account: "SimP1B"}, "MNQ", now); got != "" {
		t.Fatalf("an expectation is consumed once, got %q", got)
	}

	tr.NoteBotSideClose("short")
	if got := botExitCause(ntwire.PositionClosePayload{SignalID: "Close", PositionSide: "short", ExitReason: "manual", Account: "OtherAcct"}, "MNQ", now); got != "" {
		t.Fatalf("another account must not match, got %q", got)
	}
	if got := botExitCause(ntwire.PositionClosePayload{SignalID: "Close", PositionSide: "short", ExitReason: "manual", Account: "SimP1B"}, "MNQ", now.Add(botExitLabelTTL+time.Second)); got != "" {
		t.Fatalf("an expired expectation must not label a later flatten, got %q", got)
	}
	tr.NoteBotSideClose("short")
	if got := botExitCause(ntwire.PositionClosePayload{SignalID: "Close", PositionSide: "short", ExitReason: "manual", Account: "SimP1B"}, "MNQ", time.Now()); got != store.CloseReasonBotExit {
		t.Fatalf("the bot's own side close = %q, want bot_exit", got)
	}
	if store.ExitCauseFromBroker(store.CloseReasonBotExit) != store.CloseReasonBotExit {
		t.Fatal("the stored cause must round-trip through ExitCauseFromBroker")
	}
}
