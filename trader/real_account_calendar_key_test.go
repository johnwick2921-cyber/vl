package trader

// release/combined-1130: the CME-calendar refusal reasons are stable across
// cycles (one key per distinct reason) and distinct from each other. Since the
// final review (P3-5) the calendar refusal no longer rides the P0 real-refusal
// path at all: it goes to the calendar notice (log + ONE P2 per account per CT
// day, real_account_final_review_test.go); these key pins keep the reasons
// well-formed for the log and the named error.

import (
	"testing"
	"time"

	ntTrader "vl/trader/ninjatrader"
)

func TestRealCalendarRefusalDedupesPerReason(t *testing.T) {
	loc := chicagoLoc()
	at := func(h, m int) time.Time { return time.Date(2026, 11, 27, h, m, 0, 0, loc) } // close 12:15
	r0830, r1005 := ntTrader.RealCalendarRefusal(at(8, 30)), ntTrader.RealCalendarRefusal(at(10, 5))
	r1150, r1200 := ntTrader.RealCalendarRefusal(at(11, 50)), ntTrader.RealCalendarRefusal(at(12, 0))
	for _, r := range []string{r0830, r1005, r1150, r1200} {
		if r == "" {
			t.Fatal("a shortened date must refuse a real entry at every minute")
		}
	}
	if realRefusalKey(r0830) != realRefusalKey(r1005) {
		t.Fatalf("one reason, two cycles: one key\n%q\n%q", realRefusalKey(r0830), realRefusalKey(r1005))
	}
	if realRefusalKey(r1150) != realRefusalKey(r1200) {
		t.Fatalf("the last-30-min reason must keep one key across its minutes\n%q\n%q", realRefusalKey(r1150), realRefusalKey(r1200))
	}
	if realRefusalKey(r0830) == realRefusalKey(r1150) {
		t.Fatalf("the last-30-min refusal and the non-normal-date refusal are distinct reasons: %q", realRefusalKey(r0830))
	}
	if got := ntTrader.RealCalendarRefusal(time.Date(2026, 12, 1, 10, 0, 0, 0, loc)); got != "" {
		t.Fatalf("an ordinary Tuesday is a normal date, got %q", got)
	}
}
