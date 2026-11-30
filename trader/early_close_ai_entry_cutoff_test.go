package trader

// Final review P2-1 (2026-11-29): a plain AI trader could RE-ENTER after the
// early-close flat. integ P3-4 made the early-close flat (close − 5m) cover
// every trader type, but only as an EXIT: enforceEODFlatAt flattens the AI
// book at 11:55 on a 12:00 holiday and nothing refused the next decision —
// entryBlockedByLastEntryAt and forceFlatWindowAt both return at once for a
// trader with no Day Plan and no mentor. So the 11:56 decision could open a
// position into the 12:00 halt, to ride the holiday afternoon (or Good
// Friday 2026's 08:15 halt into a three-day weekend).
//
// Now the decision and agent entry paths refuse a NEW entry from
// mentorEarlyCloseLeadMin (15) minutes before a shortened day's close through
// the close, while EARLY_CLOSE_FLAT_ALL is on (the default). Exits never cross
// this chain; ordinary days are unchanged; EARLY_CLOSE_FLAT_ALL=off restores
// the old behaviour.

import (
	"strings"
	"testing"
	"time"

	"vl/kernel"
)

func aiDecisionAdmit(at *AutoTrader, now time.Time) (string, bool) {
	return at.admitEntry(admitIntent{Path: admitDecision, Symbol: "MNQ", Action: "open_long", Now: now,
		Decision: &kernel.Decision{Action: "open_long", Symbol: "MNQ"}})
}

func isEarlyCloseEntryRefusal(reason string) bool {
	return strings.HasPrefix(reason, "last_entry_cutoff:") && strings.Contains(reason, "shortened day")
}

func TestEarlyCloseRefusesAIEntriesBeforeTheClose(t *testing.T) {
	cases := []struct {
		name    string
		now     time.Time
		refused bool
	}{
		{"MLK 2026 11:44 (before close − 15m)", hm(ctDay(2026, 1, 19), 11, 44, 0), false},
		{"MLK 2026 11:45 (close − 15m)", hm(ctDay(2026, 1, 19), 11, 45, 0), true},
		{"MLK 2026 11:46", hm(ctDay(2026, 1, 19), 11, 46, 0), true},
		{"MLK 2026 11:56 (after the 11:55 flat)", hm(ctDay(2026, 1, 19), 11, 56, 0), true},
		{"MLK 2026 11:59", hm(ctDay(2026, 1, 19), 11, 59, 0), true},
		{"Good Friday 2026 07:59", hm(ctDay(2026, 4, 3), 7, 59, 0), false},
		{"Good Friday 2026 08:01", hm(ctDay(2026, 4, 3), 8, 1, 0), true},
		{"Good Friday 2026 08:12 (after the 08:10 flat)", hm(ctDay(2026, 4, 3), 8, 12, 0), true},
		{"ordinary Tuesday 2026-11-17 11:59", hm(ctDay(2026, 11, 17), 11, 59, 0), false},
		{"ordinary Tuesday 2026-11-17 15:50", hm(ctDay(2026, 11, 17), 15, 50, 0), false},
	}
	for _, c := range cases {
		at, _, _ := aiEarlyCloseTrader(t, hm(c.now, 7, 0, 0), "sig-aientry-"+c.now.Format("0102-1504"))
		setTraderClock(t, c.now)
		if c.refused && !kernel.IsCMEOpen(c.now) {
			t.Fatalf("premise: %s is inside CME's open hours (the cutoff, not the halt, refuses)", c.name)
		}
		reason, refused := aiDecisionAdmit(at, c.now)
		got := refused && isEarlyCloseEntryRefusal(reason)
		if got != c.refused {
			t.Errorf("%s: decision path early-close refusal=%v, want %v (refused=%v %q)", c.name, got, c.refused, refused, reason)
		}
		// The agent door (the chat / manual-entry path) asks the same chain.
		areason, arefused := at.AdmitManualEntryBracketAt("MNQ", "open_long", 90, 130, c.now)
		agot := arefused && isEarlyCloseEntryRefusal(areason)
		if agot != c.refused {
			t.Errorf("%s: agent path early-close refusal=%v, want %v (refused=%v %q)", c.name, agot, c.refused, arefused, areason)
		}
	}
}

// The predicate itself, so a moved lead or a dropped calendar read is caught
// without the admission chain in front of it.
func TestEarlyCloseEntryCutoffPredicate(t *testing.T) {
	mlk := ctDay(2026, 1, 19)
	if why, b := earlyCloseEntryBlockedAt(hm(mlk, 11, 45, 0)); !b || !strings.Contains(why, "11:45") || !strings.Contains(why, "12:00") {
		t.Fatalf("MLK 11:45 must be refused naming the 11:45 cutoff and the 12:00 close, got %v %q", b, why)
	}
	if _, b := earlyCloseEntryBlockedAt(hm(mlk, 11, 44, 59)); b {
		t.Fatal("MLK 11:44:59 is before close − 15m: not refused")
	}
	if _, b := earlyCloseEntryBlockedAt(hm(mlk, 17, 30, 0)); b {
		t.Fatal("MLK 17:30 belongs to the next trading date (an ordinary day): not refused")
	}
	if mentorEarlyCloseLeadMin <= earlyCloseFlatMarginMin {
		t.Fatalf("the entry lead (%d) must exceed the flat margin (%d) so nothing opens after the flat", mentorEarlyCloseLeadMin, earlyCloseFlatMarginMin)
	}
}

// EARLY_CLOSE_FLAT_ALL=off restores the old behaviour: no early-close entry
// refusal for an AI trader.
func TestEarlyCloseEntryCutoffRevertSwitch(t *testing.T) {
	t.Setenv("EARLY_CLOSE_FLAT_ALL", "off")
	now := hm(ctDay(2026, 1, 19), 11, 56, 0)
	at, _, _ := aiEarlyCloseTrader(t, hm(now, 7, 0, 0), "sig-aientry-off")
	setTraderClock(t, now)
	if reason, refused := aiDecisionAdmit(at, now); refused && isEarlyCloseEntryRefusal(reason) {
		t.Fatalf("EARLY_CLOSE_FLAT_ALL=off: no early-close entry refusal, got %q", reason)
	}
	if _, b := earlyCloseEntryBlockedAt(now); b {
		t.Fatal("EARLY_CLOSE_FLAT_ALL=off: the predicate must be inert")
	}
}

// Exits are never refused by the cutoff: the early-close flat still closes the
// AI book at 11:55 with the entry cutoff in force.
func TestEarlyCloseEntryCutoffNeverBlocksTheFlat(t *testing.T) {
	day := ctDay(2026, 1, 19)
	at, rt, _ := aiEarlyCloseTrader(t, hm(day, 7, 0, 0), "sig-aientry-flat")
	flat := hm(day, 11, 55, 0)
	setTraderClock(t, flat)
	if _, b := earlyCloseEntryBlockedAt(flat); !b {
		t.Fatal("premise: 11:55 is inside the entry cutoff")
	}
	if !at.enforceEODFlatAt(flat) || !hasEvent(rt, "close_long:MNQ") {
		t.Fatalf("the early-close flat must still close the AI position under the entry cutoff, wire=%v", rt.snapshot())
	}
}
