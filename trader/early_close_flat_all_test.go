package trader

// integ P3-4 (2026-11-29): the early-close flat (close − earlyCloseFlatMarginMin)
// covered only Day-Plan and mentor traders — enforceEODFlatAt returned at once
// for a plain AI trader, and so did the closed-path retire that calls it. Under
// CME's real hours that let an AI position ride Good Friday 2026's 08:15 halt
// into a three-day weekend, and every 12:00 holiday's halt into the evening.
// Now every trader type is flattened at the early close (exits only: arms
// cancelled, positions closed — never an entry refusal), with the revert switch
// EARLY_CLOSE_FLAT_ALL=off.
//
// Each case drives enforceEODFlatAt (what the 60 s monitor beat's enforceEODFlat
// runs) at a clock the test controls (class 60/113 seam walk), and cmeSessionClosedSkip's retire (the closed-path backstop).

import (
	"testing"
	"time"

	"vl/kernel"
	ntwire "vl/provider/ninjatrader"
)

// aiEarlyCloseTrader is earlyCloseFixture as a plain AI trader: no Day Plan, no
// mentor, no pep — the type the early-close flat used to skip.
func aiEarlyCloseTrader(t *testing.T, now time.Time, sig string) (*AutoTrader, *wireRecorder, chan ntwire.OrderUpdatePayload) {
	t.Helper()
	acks := make(chan ntwire.OrderUpdatePayload, 4)
	at, rt := earlyCloseFixture(t, now, sig, acks)
	at.config.StrategyConfig.DayPlan.PlanEnabled = false
	at.config.StrategyConfig.RiskControl.MentorMode = false
	if at.dayPlanEnabled() || at.mentorEnabled() || at.pepEnabled() {
		t.Fatal("premise: a plain AI trader (no day plan, no mentor, no pep)")
	}
	return at, rt, acks
}

var aiEarlyCloseDays = []struct {
	name       string
	day        time.Time
	flatH      int
	flatM      int
	closeLabel string
}{
	{"Good Friday 2026 (halt 08:15)", ctDay(2026, 4, 3), 8, 10, "08:15"},
	{"MLK 2026 (halt 12:00)", ctDay(2026, 1, 19), 11, 55, "12:00"},
}

func TestEarlyCloseFlattensAPlainAITrader(t *testing.T) {
	for _, c := range aiEarlyCloseDays {
		at, rt, _ := aiEarlyCloseTrader(t, hm(c.day, 7, 0, 0), "sig-ai-"+c.day.Format("0102"))
		before := hm(c.day, c.flatH, c.flatM-1, 30)
		setTraderClock(t, before)
		if at.enforceEODFlatAt(before) || hasEvent(rt, "close_long:MNQ") {
			t.Fatalf("%s: nothing may be flattened before the %02d:%02d flat, wire=%v", c.name, c.flatH, c.flatM, rt.snapshot())
		}
		flat := hm(c.day, c.flatH, c.flatM, 0)
		if !kernel.IsCMEOpen(flat) {
			t.Fatalf("premise: %s %02d:%02d is open", c.name, c.flatH, c.flatM)
		}
		setTraderClock(t, flat)
		if !at.enforceEODFlatAt(flat) {
			t.Errorf("%s: the EOD flat must act on an AI trader at %02d:%02d (close %s − %dm)", c.name, c.flatH, c.flatM, c.closeLabel, earlyCloseFlatMarginMin)
		}
		if !hasEvent(rt, "close_long:MNQ") {
			t.Errorf("%s: the AI trader's open long must be closed before the %s halt; wire=%v", c.name, c.closeLabel, rt.snapshot())
		}
	}
}

// The closed-path backstop retires an AI trader's book too (a beat that missed
// the margin — a restart across the close).
func TestEarlyCloseClosedPathRetiresAnAITrader(t *testing.T) {
	for _, c := range aiEarlyCloseDays {
		at, rt, _ := aiEarlyCloseTrader(t, hm(c.day, 7, 0, 0), "sig-aic-"+c.day.Format("0102"))
		after := hm(c.day, c.flatH, c.flatM+20, 0) // past the halt, CME closed
		if kernel.IsCMEOpen(after) {
			t.Fatalf("premise: %s %s is closed", c.name, after.Format("15:04"))
		}
		setTraderClock(t, after)
		at.retireBookAfterEarlyCloseAt(after)
		if !hasEvent(rt, "close_long:MNQ") {
			t.Errorf("%s: the closed-path retire must flatten the AI trader's position; wire=%v", c.name, rt.snapshot())
		}
	}
}

// EARLY_CLOSE_FLAT_ALL=off restores the old scope: an AI trader is left alone.
func TestEarlyCloseFlatAllRevertSwitch(t *testing.T) {
	t.Setenv("EARLY_CLOSE_FLAT_ALL", "off")
	c := aiEarlyCloseDays[0]
	at, rt, _ := aiEarlyCloseTrader(t, hm(c.day, 7, 0, 0), "sig-aioff")
	flat := hm(c.day, c.flatH, c.flatM, 0)
	setTraderClock(t, flat)
	if at.enforceEODFlatAt(flat) || hasEvent(rt, "close_long:MNQ") {
		t.Fatalf("EARLY_CLOSE_FLAT_ALL=off: an AI trader must not be flattened, wire=%v", rt.snapshot())
	}
}

// Ordinary days are unchanged for an AI trader: no session flat at 14:45, no
// flat at all (the early-close rule is the only one widened).
func TestAITraderOrdinaryDayNotFlattened(t *testing.T) {
	day := ctDay(2026, 11, 20) // an ordinary Friday
	at, rt, _ := aiEarlyCloseTrader(t, hm(day, 7, 0, 0), "sig-aiord")
	for _, now := range []time.Time{hm(day, 12, 10, 0), hm(day, 14, 50, 0), hm(day, 15, 55, 0)} {
		setTraderClock(t, now)
		if at.enforceEODFlatAt(now) || hasEvent(rt, "close_long:MNQ") {
			t.Fatalf("ordinary %s: an AI trader is not flattened by the EOD flat, wire=%v", now.Format("15:04"), rt.snapshot())
		}
	}
}
