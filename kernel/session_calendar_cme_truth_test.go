package kernel

// CME REAL HOURS (owner ruling 2026-11-29: "cme hour"; replaces the 2026-09-07
// FULL CLOSURE ruling for Thanksgiving and the UNESTABLISHED-closed rows).
//
// The table below is copied BY HAND from CME Group's own Globex trading-hours
// service (cmegroup.com/services/trading-hours-by-product — the data behind
// https://www.cmegroup.com/trading-hours.html, holiday tab), read from Wayback
// Machine captures because cmegroup.com refuses automated fetches. Product: MNQ
// (Micro E-mini Nasdaq-100, CME id 8668) where the capture carries it, otherwise
// ES (E-mini S&P 500, id 133) — the equity-index group shares one Globex
// schedule (every MNQ capture below matches its ES twin). The raw captures and a
// per-date quote file live in the wave's evidence folder
// (mm-course/oct/build/cmecal-1129/thbp/*.json, holiday-sources.json).
//
// How CME says it, and how the calendar says it:
//   - "12:00 preopen (trading date D+1), 17:00 open (trading date D+1)" on D —
//     the market trades the morning, HALTS at 12:00 and reopens 17:00 for the
//     next trading date  →  class shortened, close_ct 12:00.
//   - "HH:MM closed" on D with no reopen until the weekend ends (a Friday) —
//     shortened, close_ct HH:MM (Good Friday 2026: 08:15; Juneteenth and July 3
//     2026: 12:00; 11-27 and 12-24: 12:15).
//   - no session at all on D (the eve closes at 16:00 with no 17:00 open) —
//     closed.
//
// This test walks EVERY calendar row against the table, both directions, and
// then walks every MINUTE of each holiday's window (the eve's 16:30 to D 23:59)
// against the open intervals written straight from CME's events — a second
// representation, so a class that parses but evaluates wrongly is caught too.

import (
	"strings"
	"testing"
	"time"
)

type cmeTruthRow struct {
	date     string
	class    SessionClass
	closeCT  string // shortened only
	eveOpen  bool   // does a session open at 17:00 on the eve (Sunday for a Monday)?
	dayStop  string // the minute D's trading stops ("" = no trading on D at all)
	reopen17 bool   // does a session open at 17:00 on D itself?
	window   string // the CME capture this row was copied from
}

// cmeTruth — copied from the CME captures; every line quotes the window.
var cmeTruth = []cmeTruthRow{
	// 2025-12-31 16:00 closed; 2026-01-01 17:00 open (trading date 01-02).
	{"2026-01-01", SessionClosed, "", false, "", true, "fromEventDate=2025-12-31&toEventDate=2026-01-02"},
	// 01-18 17:00 open (td 01-20); 01-19 12:00 preopen, 17:00 open (td 01-20).
	{"2026-01-19", SessionShortened, "12:00", true, "12:00", true, "fromEventDate=2026-01-18&toEventDate=2026-01-20"},
	{"2026-02-16", SessionShortened, "12:00", true, "12:00", true, "fromEventDate=2026-02-15&toEventDate=2026-02-17"},
	// 04-02 17:00 open (td 04-03); 04-03 08:15 closed; next open Sun 04-05 17:00.
	{"2026-04-03", SessionShortened, "08:15", true, "08:15", false, "fromEventDate=2026-04-02&toEventDate=2026-04-06"},
	{"2026-05-25", SessionShortened, "12:00", true, "12:00", true, "fromEventDate=2026-05-24&toEventDate=2026-05-26"},
	// 06-18 17:00 open (td 06-22); 06-19 12:00 closed.
	{"2026-06-19", SessionShortened, "12:00", true, "12:00", false, "fromEventDate=2026-06-18&toEventDate=2026-06-20"},
	// 07-02 17:00 open (td 07-06); 07-03 12:00 closed.
	{"2026-07-03", SessionShortened, "12:00", true, "12:00", false, "fromEventDate=2026-07-01&toEventDate=2026-07-04"},
	// Saturday: no Globex session (the capture's "05:00 open / 17:00 closed"
	// Saturday entries carry no trading — zero stored MNQ bars on 07-04 / 06-20).
	{"2026-07-04", SessionClosed, "", false, "", false, "fromEventDate=2026-07-03&toEventDate=2026-07-05"},
	{"2026-09-07", SessionShortened, "12:00", true, "12:00", true, "fromEventDate=2026-09-06&toEventDate=2026-09-08"},
	// 11-25 17:00 open (td 11-27); 11-26 12:00 preopen, 17:00 open; 11-27 12:15 closed.
	{"2026-11-26", SessionShortened, "12:00", true, "12:00", true, "fromEventDate=2026-11-25&toEventDate=2026-11-27"},
	{"2026-11-27", SessionShortened, "12:15", true, "12:15", false, "fromEventDate=2026-11-25&toEventDate=2026-11-27"},
	// 12-23 17:00 open (td 12-24); 12-24 12:15 closed; next open Sun 12-27 17:00.
	{"2026-12-24", SessionShortened, "12:15", true, "12:15", false, "fromEventDate=2026-12-23&toEventDate=2026-12-25"},
	{"2026-12-25", SessionClosed, "", false, "", false, "fromEventDate=2026-12-24&toEventDate=2026-12-27"},
	// 12-30 17:00 open (td 12-31); 12-31 16:00 closed; next open Sun 2027-01-03.
	{"2026-12-31", SessionNormal, "", true, "16:00", false, "fromEventDate=2026-12-30&toEventDate=2027-01-03"},
	{"2027-01-01", SessionClosed, "", false, "", false, "fromEventDate=2026-12-30&toEventDate=2027-01-03"},
	{"2027-01-18", SessionShortened, "12:00", true, "12:00", true, "fromEventDate=2027-01-17&toEventDate=2027-01-19"},
	{"2027-02-15", SessionShortened, "12:00", true, "12:00", true, "fromEventDate=2027-02-14&toEventDate=2027-02-16"},
	// 03-25 16:00 closed; next open Sun 03-28 17:00 — Good Friday 2027 is closed.
	{"2027-03-26", SessionClosed, "", false, "", false, "fromEventDate=2027-03-24&toEventDate=2027-03-28"},
	{"2027-05-31", SessionShortened, "12:00", true, "12:00", true, "fromEventDate=2027-05-30&toEventDate=2027-06-01"},
	// 06-17 17:00 open (td 06-21); 06-18 12:00 closed.
	{"2027-06-18", SessionShortened, "12:00", true, "12:00", false, "fromEventDate=2027-06-17&toEventDate=2027-06-20"},
	{"2027-07-05", SessionShortened, "12:00", true, "12:00", true, "fromEventDate=2027-07-04&toEventDate=2027-07-06"},
	{"2027-09-06", SessionShortened, "12:00", true, "12:00", true, "fromEventDate=2027-09-05&toEventDate=2027-09-07"},
	{"2027-11-25", SessionShortened, "12:00", true, "12:00", true, "fromEventDate=2027-11-24&toEventDate=2027-11-26"},
	{"2027-11-26", SessionShortened, "12:15", true, "12:15", false, "fromEventDate=2027-11-24&toEventDate=2027-11-26"},
	// 12-23 16:00 closed; next open Sun 12-26 17:00 — Fri 12-24 is CLOSED
	// (Christmas observed; 12-25 is a Saturday).
	{"2027-12-24", SessionClosed, "", false, "", false, "fromEventDate=2027-12-22&toEventDate=2027-12-26"},
	{"2027-12-25", SessionClosed, "", false, "", false, "fromEventDate=2027-12-22&toEventDate=2027-12-26"},
	// 12-31 16:00 closed (an ordinary Friday close); next open Sun 2028-01-02.
	{"2027-12-31", SessionNormal, "", true, "16:00", false, "fromEventDate=2027-12-31&toEventDate=2028-01-02"},
}

const cmeTruthService = "cmegroup.com/services/trading-hours-by-product"

func TestSessionCalendarMatchesCMEPublishedHours(t *testing.T) {
	byDate := map[string]cmeTruthRow{}
	for _, r := range cmeTruth {
		byDate[r.date] = r
	}
	seen := map[string]bool{}
	for _, d := range sessionCal.Dates {
		seen[d.Date] = true
		want, ok := byDate[d.Date]
		if !ok {
			t.Errorf("%s (%s): calendar row has no CME truth row — every row must be checked against CME", d.Date, d.Name)
			continue
		}
		if d.Class != want.class {
			t.Errorf("%s (%s): class=%s, CME says %s (%s)", d.Date, d.Name, d.Class, want.class, want.window)
		}
		if d.CloseCT != want.closeCT {
			t.Errorf("%s (%s): close_ct=%q, CME says %q (%s)", d.Date, d.Name, d.CloseCT, want.closeCT, want.window)
		}
		if d.Unestablished {
			t.Errorf("%s (%s): still UNESTABLISHED — CME has published it", d.Date, d.Name)
		}
		if !strings.Contains(d.Source, cmeTruthService) || !strings.Contains(d.Source, want.window) {
			t.Errorf("%s (%s): source must cite the CME capture it was copied from (%s, %s), got %q", d.Date, d.Name, cmeTruthService, want.window, d.Source)
		}
		if !strings.Contains(d.Source, "owner ruling 2026-11-29") {
			t.Errorf("%s (%s): source must record the owner ruling 2026-11-29 (CME real hours)", d.Date, d.Name)
		}
	}
	for _, r := range cmeTruth {
		if !seen[r.date] {
			t.Errorf("%s: CME truth row missing from the calendar", r.date)
		}
	}
	if n := SessionCalendarUnestablishedCount(); n != 0 {
		t.Errorf("unestablished rows = %d, want 0 — every 2026/2027 holiday is published by CME", n)
	}
}

func cmeHHMM(t *testing.T, day time.Time, hhmm string) time.Time {
	t.Helper()
	c, ok := parseCloseCT(day, hhmm)
	if !ok {
		t.Fatalf("bad HH:MM %q", hhmm)
	}
	return c
}

// TestSessionCalendarMinuteWalkMatchesCME walks every minute from the eve's
// 16:30 CT to the holiday's 23:59 CT and compares IsCMEOpen (and the data
// gate's IsCMETradingExpected) with the open intervals CME publishes.
func TestSessionCalendarMinuteWalkMatchesCME(t *testing.T) {
	loc := CTLocation()
	for _, r := range cmeTruth {
		day, err := time.ParseInLocation("2006-01-02", r.date, loc)
		if err != nil {
			t.Fatalf("bad date %q", r.date)
		}
		eve := day.AddDate(0, 0, -1)
		start := time.Date(eve.Year(), eve.Month(), eve.Day(), 16, 30, 0, 0, loc)
		eveOpen := time.Date(eve.Year(), eve.Month(), eve.Day(), 17, 0, 0, 0, loc)
		midnight := time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, loc)
		d17 := time.Date(day.Year(), day.Month(), day.Day(), 17, 0, 0, 0, loc)
		end := midnight.AddDate(0, 0, 1)
		var stop time.Time
		if r.dayStop != "" {
			stop = cmeHHMM(t, day, r.dayStop)
		}
		bad := 0
		for m := start; m.Before(end); m = m.Add(time.Minute) {
			var want bool
			switch {
			case m.Before(eveOpen):
				want = false // the eve's daily break / weekend
			case m.Before(midnight):
				want = r.eveOpen
			case m.Before(d17):
				want = r.eveOpen && r.dayStop != "" && m.Before(stop)
			default:
				want = r.reopen17
			}
			got := IsCMEOpen(m)
			if got != want {
				if bad < 3 {
					t.Errorf("%s: %s CT IsCMEOpen=%v, CME says %v (%s)", r.date, m.Format("Mon 01-02 15:04"), got, want, r.window)
				}
				bad++
			}
			if exp := IsCMETradingExpected(m); exp != got {
				if bad < 3 {
					t.Errorf("%s: %s CT IsCMETradingExpected=%v disagrees with IsCMEOpen=%v", r.date, m.Format("Mon 01-02 15:04"), exp, got)
				}
				bad++
			}
		}
		if bad > 3 {
			t.Errorf("%s: %d minutes disagree with CME in total", r.date, bad)
		}
	}
}
