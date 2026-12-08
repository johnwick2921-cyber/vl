package trader

import (
	"fmt"
	"testing"
	"time"

	ntwire "vl/provider/ninjatrader"
	nttrader "vl/trader/ninjatrader"
)

// ── m198 #43-B pins, REWRITTEN by P1-B (live audit 2026-12-07) ──────────────
//
// m198 pinned "a wrong-side stop move is a FULL FLATTEN — exactly ONE close per
// loop" because the close wire was Account.Flatten of the whole side. That
// flatten is what closed another position on 12-06 19:52 (rows 1900/1901,
// −$34 each). P1-B confines the exit to the leg's OWN size: each leg whose BE /
// trail is through the market re-prices its OWN take-profit through the
// market (leg-scoped modify_bracket) — so N legs send N leg exits and the side
// is never flattened. m198's concern (N flattens for N legs) cannot recur: no
// loop sends a side close while the leg's own TP stands.

// m198LegExits stubs the fresh-price seam (through the market), the side-close
// wire (counting — must stay 0), the leg-TP modify seam (recording each wire
// leg) and a fresh broker book holding each leg's OWN take-profit.
func m198LegExits(t *testing.T, seamPrice float64, legs [3]mentorLeg) (*int, *[]int) {
	t.Helper()
	oldPrice := mentorLatestPriceSeam
	mentorLatestPriceSeam = func(*AutoTrader) (float64, bool) { return seamPrice, true }
	t.Cleanup(func() { mentorLatestPriceSeam = oldPrice })
	closes := 0
	oldClose := mentorCloseLegAtMarketWire
	mentorCloseLegAtMarketWire = func(*AutoTrader, *nttrader.TCPTrader, string, int) error {
		closes++
		return nil
	}
	t.Cleanup(func() { mentorCloseLegAtMarketWire = oldClose })
	var wires []int
	oldMod := modifyBracketWire
	modifyBracketWire = func(_ *nttrader.TCPTrader, _ string, _ string, wireLeg int, tp float64) error {
		// Only a TP re-priced THROUGH the market (a long's sell limit at or
		// below the price) is a leg exit; a resonance runner "uncap" (a far
		// TP) is a different modify on the same seam.
		if tp <= seamPrice {
			wires = append(wires, wireLeg)
		}
		return nil
	}
	t.Cleanup(func() { modifyBracketWire = oldMod })
	var orders []ntwire.NT8Order
	for _, l := range legs {
		if l.SignalID == "" {
			continue
		}
		suf := "-tp"
		if l.Wire >= 2 {
			suf = fmt.Sprintf("-tp%d", l.Wire)
		}
		orders = append(orders, ntwire.NT8Order{Name: l.SignalID + suf, State: "Working", LimitPrice: 16, Quantity: l.Qty})
	}
	oldBook := mentorStopBook
	mentorStopBook = func(*nttrader.TCPTrader) (ntwire.OrderSnapshotPayload, time.Time, bool) {
		return ntwire.OrderSnapshotPayload{Orders: orders}, time.Now(), true
	}
	t.Cleanup(func() { mentorStopBook = oldBook })
	return &closes, &wires
}

func m198AssertLegExits(t *testing.T, what string, closes *int, wires *[]int, want ...int) {
	t.Helper()
	if *closes != 0 {
		t.Fatalf("P1-B: %s flattened the side %d time(s) — the exit must be the leg's own size", what, *closes)
	}
	if fmt.Sprint(*wires) != fmt.Sprint(want) {
		t.Fatalf("%s: want one leg-scoped exit per leg %v, got %v", what, want, *wires)
	}
}

// m198SplitLegs returns 2-leg and 3-leg split shapes for the BE-half loop and
// mentorBEBeforePartialStep (both iterate ALL legs).
func m198SplitLegs() []struct {
	name string
	legs [3]mentorLeg
} {
	return []struct {
		name string
		legs [3]mentorLeg
	}{
		{"2-leg", [3]mentorLeg{
			{SignalID: "s-1", Qty: 2, Stop: 9, Wire: 1},
			{SignalID: "s-2", Qty: 2, Stop: 9, Wire: 2, Final: true},
		}},
		{"3-leg", [3]mentorLeg{
			{SignalID: "s-1", Qty: 2, Stop: 9, Wire: 1},
			{SignalID: "s-2", Qty: 1, Stop: 9, Wire: 2},
			{SignalID: "s-3", Qty: 1, Stop: 9, Wire: 3, Final: true},
		}},
	}
}

// TestM198BEHalfLoopStopsOnThroughMarket — the mode-B BE-half loop
// (mentor_exit_drive.go, trail mode "off") moves every open leg to the entry.
// A through-market BE exits EACH leg on its own size (P1-B), never the side.
func TestM198BEHalfLoopStopsOnThroughMarket(t *testing.T) {
	for _, tc := range m198SplitLegs() {
		t.Run(tc.name, func(t *testing.T) {
			at, _ := newDriveAT(t)                         // mentor_trail_mode=off → the BE-half loop
			closes, wires := m198LegExits(t, 9.5, tc.legs) // below entry 10 → long BE stop 10 is through the market
			p := &mentorLivePos{
				Pos:  mentorPosition{Symbol: "MNQ", Side: "long", Origin: "PHL", Entry: 10, Stop: 9, Target: 16, R: 2, Mode: "B"},
				Legs: tc.legs,
			}
			at.mentorRegisterLivePos("s-1", p)
			// high 13.5 ≥ entry+half (13) → armed; the fresh seam 9.5 is below the BE stop 10.
			at.mentorExitDrivePos(nil, p, 11, 13.5, 9.8, 0)
			m198AssertLegExits(t, "BE-half loop "+tc.name, closes, wires, legWires(tc.legs, false)...)
		})
	}
}

// TestM198BEBeforePartialStopsOnThroughMarket — mentorBEBeforePartialStep
// (stage 0) iterates ALL legs. Drive it directly (its production caller is
// mentorExitDriveCandle): the entry-frame close is past BE (c=11) while the
// fresh 1m seam is through the market (9.5).
func TestM198BEBeforePartialStopsOnThroughMarket(t *testing.T) {
	for _, tc := range m198SplitLegs() {
		t.Run(tc.name, func(t *testing.T) {
			at, _ := newDriveAT(t)
			closes, wires := m198LegExits(t, 9.5, tc.legs)
			p := &mentorLivePos{
				Pos:  mentorPosition{Symbol: "MNQ", Side: "long", Origin: "PHL", Entry: 10, Stop: 9, Target: 16, R: 2, Mode: "B"},
				Legs: tc.legs,
			}
			at.mentorRegisterLivePos("s-1", p)
			at.mentorBEBeforePartialStep(nil, p, 11)
			m198AssertLegExits(t, "BE-before-partial "+tc.name, closes, wires, legWires(tc.legs, false)...)
		})
	}
}

// m198RunnerLegs returns the split shapes for the BE-after-partial and
// candle-trail loops — those iterate the RUNNER legs only, so the 2-leg shape
// has a single runner (trivially one close) and the 3-leg shape has two runners
// (the mutant-catcher: two closes without the fix).
func m198RunnerLegs() []struct {
	name string
	legs [3]mentorLeg
} {
	return []struct {
		name string
		legs [3]mentorLeg
	}{
		{"2-leg", [3]mentorLeg{
			{SignalID: "s-1", Qty: 3, Stop: 9, Wire: 1},
			{SignalID: "s-2", Qty: 2, Stop: 10, Wire: 2, Final: true},
		}},
		{"3-leg", [3]mentorLeg{
			{SignalID: "s-1", Qty: 3, Stop: 9, Wire: 1},
			{SignalID: "s-2", Qty: 1, Stop: 10, Wire: 2},
			{SignalID: "s-3", Qty: 1, Stop: 10, Wire: 3, Final: true},
		}},
	}
}

// TestM198BEAfterPartialStopsOnThroughMarket — the BE-after-partial loop
// (mentorExitDriveCandle, ArmedBE=false) moves each RUNNER to the entry. A
// through-market BE exits each runner on its own size (P1-B).
func TestM198BEAfterPartialStopsOnThroughMarket(t *testing.T) {
	for _, tc := range m198RunnerLegs() {
		t.Run(tc.name, func(t *testing.T) {
			at, _ := newDriveAT(t)
			// The runners still hold the ORIGINAL stop 9 (BE not armed yet) —
			// a broker stop already AT the BE price needs no exit at all.
			legs := tc.legs
			for i := range legs {
				if legs[i].SignalID != "" {
					legs[i].Stop = 9
				}
			}
			closes, wires := m198LegExits(t, 9.5, legs)
			p := &mentorLivePos{
				Pos:  mentorPosition{Symbol: "MNQ", Side: "long", Origin: "PHL", Entry: 10, Stop: 9, Target: 16, R: 2, Mode: "B", Scaled: true, ArmedBE: false},
				Legs: legs,
			}
			at.mentorRegisterLivePos("s-1", p)
			// scaledNow=true, ArmedBE=false → BE-after-partial; c=11 past BE 10.
			at.mentorExitDriveCandle(nil, p, 11, 12, 10, true, false, true, true, [3]bool{})
			m198AssertLegExits(t, "BE-after-partial "+tc.name, closes, wires, legWires(tc.legs, true)...)
		})
	}
}

// TestM198CandleTrailStopsOnThroughMarket — the candle-trail loop
// (mentorExitDriveCandle, ArmedBE=true) moves each RUNNER to one tick beyond
// the closed candle's low (long) / high (short). A through-market trail (the
// fresh 1m seam is below the new candle-trail stop) exits each runner on its
// own size (P1-B).
func TestM198CandleTrailStopsOnThroughMarket(t *testing.T) {
	for _, tc := range m198RunnerLegs() {
		t.Run(tc.name, func(t *testing.T) {
			at, _ := newDriveAT(t)
			closes, wires := m198LegExits(t, 9.5, tc.legs)
			p := &mentorLivePos{
				Pos:  mentorPosition{Symbol: "MNQ", Side: "long", Origin: "PHL", Entry: 10, Stop: 9, Target: 16, R: 2, Mode: "B", Scaled: true, ArmedBE: true},
				Legs: tc.legs,
			}
			at.mentorRegisterLivePos("s-1", p)
			// scaledNow=true, ArmedBE=true, scaledBefore=true, trail=true →
			// candle-trail. cand = l−tick = 10.5−0.25 = 10.25 > leg stop 10
			// (tighter); the fresh seam 9.5 is below cand → through the market.
			at.mentorExitDriveCandle(nil, p, 11, 11.5, 10.5, true, true, true, true, [3]bool{})
			m198AssertLegExits(t, "candle-trail "+tc.name, closes, wires, legWires(tc.legs, true)...)
		})
	}
}

// legWires lists the wire legs a loop drives: every leg, or the runners only
// (the Final runner and the wire-2 runner partial).
func legWires(legs [3]mentorLeg, runnersOnly bool) []int {
	var out []int
	for _, l := range legs {
		if l.SignalID == "" || l.Qty <= 0 {
			continue
		}
		if runnersOnly && l.Wire == 1 {
			continue
		}
		out = append(out, l.Wire)
	}
	return out
}
