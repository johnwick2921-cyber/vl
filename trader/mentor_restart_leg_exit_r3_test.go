package trader

import (
	"os"
	"testing"
	"time"

	ntwire "vl/provider/ninjatrader"
	nttrader "vl/trader/ninjatrader"
)

// ── AUDIT-FIX ROUND 3 — F2 (P2, exits) ─────────────────────────────────────────
//
// After an NT8/AddOn restart, a 3-pair mentor plan whose leg 1 has taken its TP
// needs its through-the-market break-even exit for the runner legs: path 1 (the
// side close) is skipped (the side, 3, is not one leg's size) and path 2 (the
// leg's own TP re-priced through the market on modify_bracket) was REFUSED by the
// AddOn — placedBrackets is empty after a restart — so TPExitRefused latched and
// the legs kept their ORIGINAL stop for good.
//
// The fix is the AddOn's (2026-12-08-a, VLBracketRecovery + ModifyRestoredBracket,
// pinned in deploy/addon/harness/contractroll B1-B8 and the source-shape pin
// TestR3F2ModifyBracketRecoversRestoredOrders): with no in-memory bracket it
// re-prices the leg's OWN restored TP when the leg's own stop stands in the same
// OCO group. This reproduction (short 5 as 2/1/2, leg 1 filled, BE 26829.75,
// 4 candles) drives the PRODUCTION exit drive on the loopback bridge against a
// fake AddOn that answers modify_bracket the way each build does.

const r3f2Sig = "c0ffee00-8430-4ef8-9841-91982a5c1955"

type r3f2Addon struct {
	recovers bool // true = AddOn 2026-12-08-a (acts on the restored orders); false = <= 2026-12-07-a (refuses: no placedBrackets)
}

// r3f2Book is the restored GTC book after leg 1's TP: legs 2 and 3, each pair
// in its own OCO group; tp2/tp3 at the given prices.
func r3f2Book(b *p1bBridge, tp2, tp3 float64) {
	sl2 := p1bStop(r3f2Sig+"-sl2", p1bBoxStop, 1)
	sl2.OCO = r3f2Sig + "-exit2"
	t2 := p1bTP(r3f2Sig+"-tp2", tp2, 1)
	t2.OCO = r3f2Sig + "-exit2"
	sl3 := p1bStop(r3f2Sig+"-sl3", p1bBoxStop, 2)
	sl3.OCO = r3f2Sig + "-exit3"
	t3 := p1bTP(r3f2Sig+"-tp3", tp3, 2)
	t3.OCO = r3f2Sig + "-exit3"
	b.s.OrderSnapshots().PutAt(ntwire.OrderSnapshotPayload{Account: "Sim101", Orders: []ntwire.NT8Order{sl2, t2, sl3, t3}}, time.Now().Add(20*time.Second))
}

func r3f2Run(t *testing.T, a r3f2Addon) (b *p1bBridge, legsExited [3]bool, refused [3]bool, mods []ntwire.ModifyBracketPayload, closes []ntwire.ClosePositionPayload, moves []ntwire.MoveStopPayload) {
	b = p1bFixture(t)
	prev := mentorSentSplit
	mentorSentSplit = func(at *AutoTrader, s string) (nttrader.SentSplit, bool) {
		if s == r3f2Sig {
			return nttrader.SentSplit{Leg1Qty: 2, Leg1TP: p1bBoxTgt, Leg2Qty: 1, Leg2TP: 26800.00}, true
		}
		return prev(at, s)
	}
	t.Cleanup(func() { mentorSentSplit = prev })
	b.positions("short", 5, p1bBoxEntry)
	b.register(r3f2Sig, "short", "BOX", 5, p1bBoxEntry, p1bBoxStop, 26780.00)
	lp := b.at.mentorLivePos[r3f2Sig]
	if lp == nil || lp.Legs[0].Qty != 2 || lp.Legs[1].Qty != 1 || lp.Legs[2].Qty != 2 || lp.Legs[2].Wire != 3 {
		t.Fatalf("fixture: a 3-pair 2/1/2 plan, got %+v", lp)
	}
	// Leg 1's TP fills (receipt) — 3 contracts remain; then NT8 + the AddOn restart:
	// the GTC orders of legs 2 and 3 are restored, the AddOn's placedBrackets is empty.
	b.receipt(r3f2Sig, "short", "tp", 1, 2, p1bBoxTgt, p1bMinute(0).Add(-90*time.Second))
	b.positions("short", 3, p1bBoxEntry)
	tp2, tp3 := 26800.00, 26780.00
	r3f2Book(b, tp2, tp3)
	be := b.at.mentorBEStop("short", p1bBoxEntry, 0.25)
	if be != 26829.75 {
		t.Fatalf("fixture: BE must be 26829.75, got %.2f", be)
	}
	seen := 0
	for i := 0; i < 4; i++ { // four closed candles past BE, the latest price back AT it
		b.setPrice(be)
		b.candle(p1bMinute(i), 26831.00, 26833.00, 26826.00, be-1.0)
		_, ms, _ := b.frames()
		for _, m := range ms[seen:] {
			if !a.recovers {
				continue // the old AddOn: modify_bracket_error, nothing changes at NT8
			}
			// the 2026-12-08-a AddOn: the leg's own restored TP (same OCO group as its
			// stop) is re-priced; NT8 fills it at once and its OCO cancels the leg's stop.
			switch m.Leg {
			case 2:
				tp2 = m.NewTakeProfit
			case 3:
				tp3 = m.NewTakeProfit
			}
		}
		seen = len(ms)
		r3f2Book(b, tp2, tp3)
	}
	moves, mods, closes = b.frames()
	b.at.mentorExitMu.Lock()
	for i := range lp.Legs {
		legsExited[i] = lp.Legs[i].Exited || !lp.Legs[i].TPExitSentAt.IsZero()
		refused[i] = lp.Legs[i].TPExitRefused
	}
	b.at.mentorExitMu.Unlock()
	return
}

// The leg exits by its OWN TP re-priced through the market (leg-scoped
// modify_bracket, never a side close), the re-price is seen applied (not
// TPExitRefused), its receipt closes it, and the runner (leg 3, 2 contracts)
// keeps its stop — nothing moves or closes it. RED against the <= 2026-12-07-a
// AddOn (R3F2_OLD_ADDON=1: modify_bracket refused after the restart): the leg is
// TPExitRefused and never exits.
//
// Leg 3's own through-the-market exit is a separate leg-3-scoped re-price that
// ModifyBracketLeg sends only to an AddOn proven >= MinAddonBuildLeg3; this bridge
// proves no build, so the runner's attempt is refused Go-side (close_failed) and
// it keeps its broker stop — which is the point here: leg 2's exit never touches
// the runner's orders (harness B1: only -tp2 is selected).
func TestR3F2RestartLegExitThroughMarket(t *testing.T) {
	addon := r3f2Addon{recovers: os.Getenv("R3F2_OLD_ADDON") != "1"}
	b, _, refused, mods, closes, moves := r3f2Run(t, addon)
	if len(closes) != 0 {
		t.Fatalf("a through-the-market leg exit must never close the side (3 > the leg's 1): %+v", closes)
	}
	if len(moves) != 0 {
		t.Fatalf("a stop through the market is never sent as a move_stop: %+v", moves)
	}
	if len(mods) != 1 || mods[0].SignalID != r3f2Sig || mods[0].Leg != 2 || mods[0].NewStopLoss != 0 || mods[0].NewTakeProfit <= 26829.75 {
		t.Fatalf("want ONE leg-2-scoped TP re-price through the market (> BE 26829.75 for a short), got %+v", mods)
	}
	if refused[1] {
		t.Fatalf("F2: after the restart the AddOn refused the leg's TP re-price (no placedBrackets) — TPExitRefused latched and leg 2 keeps its ORIGINAL stop %.2f for good", p1bBoxStop)
	}
	// NT8 fills the re-priced TP: the leg's receipt closes it.
	b.receipt(r3f2Sig, "short", "tp", 2, 1, mods[0].NewTakeProfit, time.Now())
	b.at.mentorExitMu.Lock()
	lp := b.at.mentorLivePos[r3f2Sig]
	leg2Exited := lp != nil && lp.Legs[1].Exited
	var runner mentorLeg
	if lp != nil {
		runner = lp.Legs[2]
	}
	b.at.mentorExitMu.Unlock()
	if !leg2Exited {
		t.Fatal("F2: leg 2's through-the-market exit must complete on its receipt")
	}
	if runner.Exited || runner.TPExitRefused || !runner.TPExitSentAt.IsZero() || runner.Stop != p1bBoxStop {
		t.Fatalf("the runner (leg 3) keeps its own stop %.2f — nothing of leg 2's exit touches it: %+v", p1bBoxStop, runner)
	}
}
