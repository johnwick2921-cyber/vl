package ninjatrader

// release/combined-1130 (2026-11-30): NO NEW real-account entry on a CME trading
// date whose calendar row is not "normal" — a shortened / early-close day, a
// holiday morning (Good Friday 2026 halts 08:15), a closure, an evening that
// belongs to such a date (CMETradingDateKey), a year the calendar does not
// cover — and none in the last 30 minutes before ANY early close. SIM is
// unchanged, and exits (close, protective stop, cancel) are never blocked.
// The gate is judged at a clock the test controls (realGateNow).

import (
	"strings"
	"testing"
	"time"

	ntwire "vl/provider/ninjatrader"
)

func setRealGateClock(t *testing.T, at time.Time) {
	t.Helper()
	prev := realGateNow
	realGateNow = func() time.Time { return at }
	t.Cleanup(func() { realGateNow = prev })
}

func realCalAt(t *testing.T, y int, mo time.Month, d, h, mi int) time.Time {
	t.Helper()
	loc, err := time.LoadLocation("America/Chicago")
	if err != nil {
		t.Fatal(err)
	}
	return time.Date(y, mo, d, h, mi, 0, 0, loc)
}

func TestRealAccountNoEntryOnANonNormalCalendarDate(t *testing.T) {
	cases := []struct {
		name string
		now  time.Time
		want string // "" = allowed; else a fragment the refusal must name
	}{
		{"ordinary Tuesday 10:00", realCalAt(t, 2026, 12, 1, 10, 0), ""},
		{"ordinary Monday evening (trading date Tue)", realCalAt(t, 2026, 11, 30, 19, 0), ""},
		{"New Year's Eve 2026 is a sourced NORMAL row", realCalAt(t, 2026, 12, 31, 10, 0), ""},
		{"Thanksgiving 10:00 (halt 12:00)", realCalAt(t, 2026, 11, 26, 10, 0), "not a normal CME session"},
		{"Thanksgiving eve 19:00 (its trading date is Thanksgiving)", realCalAt(t, 2026, 11, 25, 19, 0), "2026-11-26"},
		{"day after Thanksgiving 08:30 (close 12:15)", realCalAt(t, 2026, 11, 27, 8, 30), "SHORTENED"},
		{"Good Friday 2026 morning 07:00 (halt 08:15)", realCalAt(t, 2026, 4, 3, 7, 0), "SHORTENED"},
		{"Christmas Eve 09:00 (close 12:15)", realCalAt(t, 2026, 12, 24, 9, 0), "Christmas Eve"},
		{"Christmas Day (closed)", realCalAt(t, 2026, 12, 25, 10, 0), "CLOSED"},
		{"MLK 2027 morning (halt 12:00)", realCalAt(t, 2027, 1, 18, 9, 0), "not a normal CME session"},
		{"a year the calendar does not cover", realCalAt(t, 2031, 3, 4, 10, 0), "does not cover"},
		{"last 30 min before the 12:15 close", realCalAt(t, 2026, 11, 27, 11, 50), "last 30 min before an early close"},
		{"last 30 min before Good Friday's 08:15 halt", realCalAt(t, 2026, 4, 3, 7, 50), "last 30 min before an early close"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newRealGateFixture(t)
			var sunk, cal []string
			f.tr.SetRealRefusalSink(func(acct, what, reason string) { sunk = append(sunk, reason) })
			f.tr.SetRealCalendarRefusalSink(func(acct, what, reason string) { cal = append(cal, reason) })
			setRealGateClock(t, c.now)
			err := f.tr.entryAccountOK("LTE1", "test entry", 1)
			if c.want == "" {
				if err != nil {
					t.Fatalf("a normal CME date must admit a real entry, got %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("want refused (%s), got allowed", c.want)
			}
			if !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), "[guard=real_account]") {
				t.Fatalf("refusal %q must name %q and the guard", err, c.want)
			}
			// Final review P3-5: the calendar refusal is BY DESIGN (a real
			// account on a non-normal date), not an incident — it goes to the
			// calendar notice (log + at most one P2 per CT day), never to the
			// real-refusal P0 sink.
			if len(cal) != 1 || len(sunk) != 0 {
				t.Fatalf("the calendar refusal must reach the calendar notice once and never the P0 refusal sink: calendar=%v p0=%v", cal, sunk)
			}
		})
	}
}

// The calendar rule is an ENTRY rule: the three entry sends refuse through the
// production methods, and a SIM account on the same date is unchanged.
func TestRealAccountCalendarRuleOnTheProductionEntrySends(t *testing.T) {
	f := newRealGateFixture(t)
	setRealGateClock(t, realCalAt(t, 2026, 11, 27, 9, 0)) // shortened, close 12:15
	if _, err := f.tr.OpenWithBracket("MNQ", "long", 1, 29000, 29100); err == nil || !strings.Contains(err.Error(), "not a normal CME session") {
		t.Fatalf("OpenWithBracket on a shortened date must be refused by the calendar rule, got %v", err)
	}
	if _, err := f.tr.PlaceLimitEntry("MNQ", "long", 1, 29000, 28990, 29100); err == nil || !strings.Contains(err.Error(), "not a normal CME session") {
		t.Fatalf("an armed limit entry on a shortened date must be refused by the calendar rule, got %v", err)
	}
	if err := f.tr.entryAccountOK("Sim101", "sim entry", 1); err != nil {
		t.Fatalf("SIM is unchanged on a shortened date, got %v", err)
	}
}

// Exits are never blocked: on a shortened date, inside the last 30 minutes,
// with the real account holding a position (the early-close flat's case), the
// close, the cancel and the protective stop all pass the account gate.
func TestRealAccountCalendarRuleNeverBlocksExits(t *testing.T) {
	f := newRealGateFixture(t)
	setRealGateClock(t, realCalAt(t, 2026, 11, 27, 12, 10)) // close 12:15 − 5 min: the early-close flat minute
	f.srv.SeedPositionsForTestAt("LTE1", []ntwire.OpenPosition{{Symbol: "MNQ", Side: "long", Quantity: 1, AvgPrice: 29000}}, time.Now())
	guarded := func(err error) bool {
		return err != nil && (strings.Contains(err.Error(), "[guard=real_account]") || strings.Contains(err.Error(), "not tradeable") || strings.Contains(err.Error(), "CME session"))
	}
	if err := f.tr.exitAccountOK("LTE1", "protective stop", "MNQ", "long", 1); err != nil {
		t.Fatalf("the protective stop for a held real position must pass on a shortened date, got %v", err)
	}
	if err := f.tr.PlaceProtectiveStopIf("MNQ", "long", 1, 28980, "rescue-cal", "early close", nil); guarded(err) {
		t.Fatalf("PlaceProtectiveStopIf must pass the account gate on a shortened date, got %v", err)
	}
	if _, err := f.tr.CloseLong("MNQ", 1); guarded(err) {
		t.Fatalf("the early-close flat's CloseLong on a real account must never be refused by an account gate, got %v", err)
	}
	if err := f.tr.CancelStopOrders("MNQ"); guarded(err) {
		t.Fatalf("CancelStopOrders must never be refused by an account gate, got %v", err)
	}
}
