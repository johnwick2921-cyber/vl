package trader

// release/combined-1130: the CME-calendar refusal of a real entry rides the
// existing real-refusal path (wireRealAccount's sink → emitAlert, key
// account|CT day|realRefusalKey(reason)). One distinct reason is one push per
// day however many cycles hit it; the "last 30 min" reason and the "not a
// normal session" reason never share a key.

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
