package trader

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"vl/internal/ownerpush"
	"vl/market"
	"vl/store"
)

// INCIDENT 2026-11-25 (fix/nt8-link-down-alert-1129). After a PC restart at
// ~18:05 CT NT8 was not reopened. The calendar the bot ran THEN marked
// Thanksgiving 2026-11-26 a FULL closure (the 2026-09-07 owner ruling), so
// checkFeedDown returned at its closed-market branch on every beat from Wed
// 18:05 to Thu 17:00 and the owner got no FEED DOWN. The only pushes were the
// dead-man escalations, which said "an order snapshot may have stopped
// arriving" although the NT8 TCP link was DOWN.
//
// THE CALENDAR WAS ALSO WRONG (fix/cme-holiday-hours-1129, owner order 2026-11-29
// "cme hour"): CME traded Wed 17:00 -> Thu 12:00 (Thanksgiving is a 12:00 halt,
// not a closure). Under CME's real hours that Wednesday evening is an OPEN
// session, so the same outage raises FEED DOWN at ~18:15 — pinned below by
// TestLinkDownIncident1125UnderCMEHoursRaisesFeedDown. The holiday pins
// therefore anchor on dates that are STILL calendar-closed while the weekly
// schedule is open: Thu 2026-12-24 17:00+ (its trading date is Christmas,
// closed) and Thu 2026-12-31 17:00+ (trading date 2027-01-01, closed), plus the
// 12:00-halt afternoon of Thanksgiving itself.
//
// The rule these pins encode:
//   - CME closed by the HOLIDAY CALENDAR but open by the plain weekly Globex
//     schedule, NT8 TCP link DOWN for longer than feedDownAfter() -> ONE P0
//     `nt8-link-down` "NT8 NOT CONNECTED — open NinjaTrader" per link-down spell,
//     plus the hourly STILL DOWN reminder.
//   - Weekend / daily break (weekly schedule closed): quiet.
//   - A real holiday with NT8 connected: quiet.
//   - OPEN session: never - FEED DOWN already fires there (no double alert).
//
// Every test drives the production seam checkFeedDown -> emitAlert ->
// maybeOwnerPush -> the process ownerpush channel; the owner-push CME-open leg
// is judged at the TEST instant (ownerPushClock), never the wall clock, so the
// "IsCMEOpen gate applied to nt8-link-down" mutant is visible.

const linkDownKind = "nt8-link-down"

// withLinkState stubs the NT8 TCP link read (production: the concrete
// *ntTrader.TCPTrader's connection record).
func withLinkState(t *testing.T, connected bool, downSince time.Time) {
	t.Helper()
	old := ntLinkStateFn
	ntLinkStateFn = func(*AutoTrader) (bool, time.Time, bool) { return connected, downSince, true }
	t.Cleanup(func() { ntLinkStateFn = old })
}

// installPushAt is installPush with the owner-push clock following *clk.
func installPushAt(t *testing.T, clk *time.Time) (*pushRec, func()) {
	t.Helper()
	oldClk := ownerPushClock
	ownerPushClock = func() time.Time { return *clk }
	t.Cleanup(func() { ownerPushClock = oldClk })
	rec := &pushRec{}
	p := ownerpush.New(rec.send)
	t.Cleanup(ownerpush.Use(p))
	return rec, p.Flush
}

func linkDownRows(t *testing.T, st *store.Store) []store.AlertDB {
	t.Helper()
	alerts, err := st.Alert().List("t1", 100)
	if err != nil {
		t.Fatal(err)
	}
	var out []store.AlertDB
	for _, a := range alerts {
		if a.Kind == linkDownKind {
			out = append(out, *a)
		}
	}
	return out
}

// (1) RED before the fix (as the 11-25 instant; moved to 12-24 when CME's real
// hours reopened that Wednesday evening): Thu 12-24 17:16 CT — the evening
// belongs to Christmas 12-25, closed — the bot started 17:05, no bars, NT8 TCP
// link down since 17:05 -> exactly one P0 nt8-link-down row and one owner push.
func TestLinkDownOnCalendarHolidayRaisesOneP0(t *testing.T) {
	now := ctTimeAt(t, "2026-12-24", "17:16")
	rec, flush := installPushAt(t, &now)
	at, st := feedTrader(t)
	at.startTime = ctTimeAt(t, "2026-12-24", "17:05")
	withProvider(t, nil)
	withLinkState(t, false, at.startTime)

	at.checkFeedDown(now)
	flush()

	rows := linkDownRows(t, st)
	if len(rows) != 1 {
		t.Fatalf("holiday + weekly-open + link down 11 min: want exactly 1 %s row, got %d", linkDownKind, len(rows))
	}
	if rows[0].Level != "P0" {
		t.Fatalf("%s must be P0, got %q", linkDownKind, rows[0].Level)
	}
	if rows[0].Title != "NT8 NOT CONNECTED — open NinjaTrader" {
		t.Fatalf("title %q", rows[0].Title)
	}
	if !strings.Contains(rows[0].Body, "since 12-24 17:05 CT") {
		t.Fatalf("body must name when the link went down: %q", rows[0].Body)
	}
	if got := feedAlerts(t, st, "feed-down"); got != 0 {
		t.Fatalf("the closed branch must not raise FEED DOWN, got %d", got)
	}
	msgs := rec.all()
	if n := countContaining(msgs, "NT8 NOT CONNECTED"); n != 1 || len(msgs) != 1 {
		t.Fatalf("want exactly one owner push naming NT8 NOT CONNECTED, got %q", msgs)
	}
	if strings.Contains(msgs[0], "(trader ") {
		t.Fatalf("the link is a box fact (one NT8), told once — no trader label: %q", msgs[0])
	}
}

// (2) The quiet cases and the episode rules.
func TestLinkDownQuietWhenLinkUp(t *testing.T) {
	now := ctTimeAt(t, "2026-12-24", "17:16")
	rec, flush := installPushAt(t, &now)
	at, st := feedTrader(t)
	at.startTime = ctTimeAt(t, "2026-12-24", "17:05")
	withProvider(t, nil)
	withLinkState(t, true, time.Time{})
	at.checkFeedDown(now)
	flush()
	if n := len(linkDownRows(t, st)); n != 0 || len(rec.all()) != 0 {
		t.Fatalf("a holiday with NT8 CONNECTED is quiet: rows=%d pushes=%q", n, rec.all())
	}
}

func TestLinkDownQuietOnTheWeekend(t *testing.T) {
	now := ctTimeAt(t, "2026-11-28", "12:00")
	rec, flush := installPushAt(t, &now)
	at, st := feedTrader(t)
	at.startTime = ctTimeAt(t, "2026-11-28", "09:00")
	withProvider(t, nil)
	withLinkState(t, false, at.startTime)
	at.checkFeedDown(now)
	flush()
	if n := len(linkDownRows(t, st)); n != 0 || len(rec.all()) != 0 {
		t.Fatalf("Saturday (weekly schedule closed) is quiet: rows=%d pushes=%q", n, rec.all())
	}
}

func TestLinkDownQuietInsideTheThreshold(t *testing.T) {
	now := ctTimeAt(t, "2026-12-24", "17:10")
	rec, flush := installPushAt(t, &now)
	at, st := feedTrader(t)
	at.startTime = ctTimeAt(t, "2026-12-24", "17:05")
	withProvider(t, nil)
	withLinkState(t, false, at.startTime)
	at.checkFeedDown(now)
	flush()
	if n := len(linkDownRows(t, st)); n != 0 || len(rec.all()) != 0 {
		t.Fatalf("link down 5 min (< feedDownAfter %s) is quiet: rows=%d pushes=%q", feedDownAfter(), n, rec.all())
	}
}

func TestLinkDownOneEpisodeNoHourlyReminder(t *testing.T) {
	now := ctTimeAt(t, "2026-12-24", "17:16")
	rec, flush := installPushAt(t, &now)
	at, st := feedTrader(t)
	at.startTime = ctTimeAt(t, "2026-12-24", "17:05")
	withProvider(t, nil)
	withLinkState(t, false, at.startTime)

	at.checkFeedDown(now)
	now = ctTimeAt(t, "2026-12-24", "17:17")
	at.checkFeedDown(now)
	flush()
	if n := len(linkDownRows(t, st)); n != 1 {
		t.Fatalf("the same link-down spell re-checked must not add a row, got %d", n)
	}
	if n := countContaining(rec.all(), "NT8 NOT CONNECTED"); n != 1 {
		t.Fatalf("the same spell must push once, got %d: %q", n, rec.all())
	}

	// P2-1 (integ review): a CME closure is long (Christmas: Thu 12:15 -> Sun
	// 17:00) and NinjaTrader closed during it is the owner's choice, so the
	// spell gets NO hourly STILL DOWN — only the pre-open reminder.
	for _, hhmm := range []string{"18:16", "19:16", "23:16"} {
		now = ctTimeAt(t, "2026-12-24", hhmm)
		at.checkFeedDown(now)
	}
	flush()
	if msgs := rec.all(); len(msgs) != 1 {
		t.Fatalf("hours into the spell: want only the one P0 push, got %d: %q", len(msgs), msgs)
	}
	if n := len(linkDownRows(t, st)); n != 1 {
		t.Fatalf("still one row, got %d", n)
	}
}

// (3) Normal-day pin - the untested no-bars branch of checkFeedDown: Monday
// 10:11 CT, the bot started 10:00, no bars at all -> ONE FEED DOWN whose
// episode is the boot instant. With the link DOWN as well, the open session
// still raises FEED DOWN only (no nt8-link-down: no double alert).
func TestFeedDownNoBarsSinceBootOnANormalDay(t *testing.T) {
	for _, linkDown := range []bool{false, true} {
		now := ctTimeAt(t, "2026-11-30", "10:11")
		_, flush := installPushAt(t, &now)
		at, st := feedTrader(t)
		at.startTime = ctTimeAt(t, "2026-11-30", "10:00")
		withProvider(t, nil)
		if linkDown {
			withLinkState(t, false, at.startTime)
		}
		at.checkFeedDown(now)
		flush()
		alerts, _ := st.Alert().List("t1", 50)
		var fd []*store.AlertDB
		for _, a := range alerts {
			if a.Kind == "feed-down" {
				fd = append(fd, a)
			}
		}
		if len(fd) != 1 {
			t.Fatalf("linkDown=%v: no bars 11 min after boot on an open Monday wants 1 feed-down row, got %d", linkDown, len(fd))
		}
		if fd[0].EventID != "feeddown:2026-11-29:10:00 CT" {
			t.Fatalf("linkDown=%v: episode %q, want feeddown:2026-11-29:10:00 CT", linkDown, fd[0].EventID)
		}
		if n := len(linkDownRows(t, st)); n != 0 {
			t.Fatalf("linkDown=%v: an OPEN session must not raise %s (FEED DOWN covers it), got %d", linkDown, linkDownKind, n)
		}
	}
}

// (4) Fix A': the dead-man escalation with the link DOWN names the real cause.
func TestDeadManEscalationNamesTheDownLink(t *testing.T) {
	at, st := feedTrader(t)
	down := ctTimeAt(t, "2026-11-25", "18:05")
	withLinkState(t, false, down)
	at.deadMan.step(false, down.UnixMilli(), nil) // the link drops: blocked episode begins
	at.deadManEscalate(down.Add(6 * time.Minute))
	alerts, _ := st.Alert().List("t1", 20)
	var body, title string
	for _, a := range alerts {
		if a.Kind == "dead_man_reconcile_stuck" {
			body, title = a.Body, a.Title
		}
	}
	if !strings.Contains(body, "NT8 not connected (TCP link down since 18:05 CT) — open NinjaTrader") {
		t.Fatalf("a link-down escalation must name the down link: %q", body)
	}
	if strings.Contains(body, "order snapshot") {
		t.Fatalf("a link-down escalation must not blame order snapshots: %q", body)
	}
	if !strings.Contains(title, "NT8 not connected") {
		t.Fatalf("title %q", title)
	}
}

// With the link UP (reconnected, awaiting reconcile) the order-snapshot wording stays.
func TestDeadManEscalationLinkUpKeepsSnapshotWording(t *testing.T) {
	at, st := feedTrader(t)
	withLinkState(t, true, time.Time{})
	at.deadMan.step(false, 1_000, nil)
	at.deadMan.step(true, 2_000, func() bool { return false })
	for i := int64(0); i < deadManStuckProbeMin; i++ {
		at.deadMan.step(true, 3_000+i*1_000, func() bool { return false })
	}
	at.deadManEscalate(time.UnixMilli(3_000 + deadManStuckProbeMin*1_000))
	alerts, _ := st.Alert().List("t1", 20)
	var body string
	for _, a := range alerts {
		if a.Kind == "dead_man_reconcile_stuck" {
			body = a.Body
		}
	}
	if !strings.Contains(body, "an order snapshot may have stopped arriving") || strings.Contains(body, "not connected") {
		t.Fatalf("a link-UP stuck reconcile keeps the snapshot wording: %q", body)
	}
}

// A link that comes back while the holiday closure lasts ends the spell (its
// reminder is withdrawn); a NEW drop is a new spell with its own row and push.
func TestLinkDownSpellEndsWhenTheLinkReturnsAndReArms(t *testing.T) {
	now := ctTimeAt(t, "2026-12-24", "17:16")
	rec, flush := installPushAt(t, &now)
	at, st := feedTrader(t)
	at.startTime = ctTimeAt(t, "2026-12-24", "17:05")
	withProvider(t, nil)
	withLinkState(t, false, at.startTime)
	at.checkFeedDown(now)

	now = ctTimeAt(t, "2026-12-24", "17:30")
	withLinkState(t, true, time.Time{})
	at.checkFeedDown(now)
	at.feedEpisodeMu.Lock()
	ep, since := at.linkDownEpisode, at.feedDownSince
	at.feedEpisodeMu.Unlock()
	if ep != "" || !since.IsZero() {
		t.Fatalf("link back while closed must end the spell: episode=%q since=%v", ep, since)
	}

	second := ctTimeAt(t, "2026-12-24", "17:40")
	withLinkState(t, false, second)
	now = ctTimeAt(t, "2026-12-24", "17:51")
	at.checkFeedDown(now)
	flush()
	if n := len(linkDownRows(t, st)); n != 2 {
		t.Fatalf("a new drop is a new spell: want 2 rows, got %d", n)
	}
	if n := countContaining(rec.all(), "NT8 NOT CONNECTED"); n != 2 {
		t.Fatalf("a new spell pushes again: got %d: %q", n, rec.all())
	}
}

// A spell still on at the reopen continues as FEED DOWN (no nt8-link-down in the
// open session), and the BACK names when the link first went down.
func TestLinkDownSpellCarriesIntoTheReopenFeedDown(t *testing.T) {
	now := ctTimeAt(t, "2026-12-24", "17:16")
	rec, flush := installPushAt(t, &now)
	at, st := feedTrader(t)
	at.startTime = ctTimeAt(t, "2026-12-24", "17:05")
	withProvider(t, nil)
	withLinkState(t, false, at.startTime)
	at.checkFeedDown(now)

	now = ctTimeAt(t, "2026-12-27", "17:11") // closed Fri 12-25 (Christmas); the calendar reopens Sun 12-27 17:00
	flush()
	before := len(rec.all())
	at.checkFeedDown(now)
	flush()
	if got := rec.all()[before:]; len(got) != 1 || !strings.Contains(got[0], "feed DOWN") {
		t.Fatalf("P3-3: the reopen beat sends the FEED DOWN P0 and NOTHING else (no STILL DOWN on the same beat), got %q", got)
	}
	if n := feedAlerts(t, st, "feed-down"); n != 1 {
		t.Fatalf("the reopen with the link still down wants FEED DOWN, got %d", n)
	}
	if n := len(linkDownRows(t, st)); n != 1 {
		t.Fatalf("no second nt8-link-down in the open session, got %d", n)
	}

	now = ctTimeAt(t, "2026-12-27", "17:20")
	withLinkState(t, true, time.Time{})
	withProvider(t, []market.Kline{{OpenTime: now.UnixMilli() - 30_000 - 60_000}})
	at.checkFeedDown(now)
	flush()
	var back string
	for _, m := range rec.all() {
		if strings.Contains(m, "BACK") {
			back = m
		}
	}
	if !strings.Contains(back, "down since 12-24 17:05 CT") {
		t.Fatalf("the BACK must name the holiday start: %q (all %q)", back, rec.all())
	}
}

// The production link read judges nothing it cannot read: a non-NT trader, or no
// concrete TCPTrader, is known=false (the closed branch stays quiet, the
// dead-man keeps its snapshot wording).
func TestNtLinkStateFnUnknownWithoutATCPTrader(t *testing.T) {
	for _, at := range []*AutoTrader{nil, {exchange: "binance"}, {exchange: "ninjatrader"}} {
		if _, _, known := ntLinkStateFn(at); known {
			t.Fatalf("no TCPTrader must read unknown: %+v", at)
		}
	}
}

// Q4 calendar sweep: the afternoon after the 2026-11-27 early close (12:15 CT)
// is calendar-closed while the weekly schedule runs to 16:00 -> one alert; the
// Friday weekly close, the Mon-Thu daily break and Sunday before 17:00 are quiet.
func TestLinkDownCalendarSweep(t *testing.T) {
	cases := []struct {
		date, downAt, at string
		want             int
	}{
		{"2026-11-27", "12:20", "13:00", 1}, // early-close afternoon, weekly open
		{"2026-11-26", "12:05", "12:30", 1}, // Thanksgiving: CME halts 12:00 — the afternoon is calendar-closed, weekly open
		{"2026-12-24", "17:05", "17:16", 1}, // Thu evening of trading date 12-25 (Christmas, closed)
		{"2026-12-31", "17:05", "17:16", 1}, // Thu evening of trading date 2027-01-01 (closed)
		{"2026-11-25", "18:05", "18:16", 0}, // Wed eve of Thanksgiving: OPEN under CME hours — FEED DOWN owns it
		{"2026-11-27", "15:00", "16:30", 0}, // Friday after 16:00: weekly closed
		{"2026-11-30", "15:50", "16:30", 0}, // Monday daily break
		{"2026-11-29", "10:00", "16:30", 0}, // Sunday before the 17:00 open
	}
	for _, c := range cases {
		now := ctTimeAt(t, c.date, c.at)
		_, flush := installPushAt(t, &now)
		at, st := feedTrader(t)
		at.startTime = ctTimeAt(t, c.date, c.downAt)
		withProvider(t, nil)
		withLinkState(t, false, at.startTime)
		at.checkFeedDown(now)
		flush()
		if n := len(linkDownRows(t, st)); n != c.want {
			t.Fatalf("%s %s (down since %s): want %d %s rows, got %d", c.date, c.at, c.downAt, c.want, linkDownKind, n)
		}
	}
}

// The 11-25 incident re-derived under CME's real hours (fix/cme-holiday-hours-1129):
// Wed 2026-11-25 17:00+ belongs to trading date Thu 11-26, which CME traded to its
// 12:00 halt, so the evening is OPEN. The bot started 18:05 with NinjaTrader
// closed (no bars ever, link down since 18:05): FEED DOWN, not nt8-link-down,
// fires once the 10-minute threshold has passed — at ~18:15 — and the owner is
// told then, not 23 hours later.
func TestLinkDownIncident1125UnderCMEHoursRaisesFeedDown(t *testing.T) {
	now := ctTimeAt(t, "2026-11-25", "18:15")
	rec, flush := installPushAt(t, &now)
	at, st := feedTrader(t)
	at.startTime = ctTimeAt(t, "2026-11-25", "18:05")
	withProvider(t, nil)
	withLinkState(t, false, at.startTime)

	at.checkFeedDown(now) // exactly 10 min: inside the threshold
	if n := feedAlerts(t, st, "feed-down"); n != 0 {
		t.Fatalf("18:15:00 is exactly the threshold (%s): want 0 FEED DOWN, got %d", feedDownAfter(), n)
	}
	now = now.Add(30 * time.Second)
	at.checkFeedDown(now)
	flush()
	if n := feedAlerts(t, st, "feed-down"); n != 1 {
		t.Fatalf("Wed 11-25 18:15:30 is an OPEN session under CME hours: want 1 FEED DOWN, got %d", n)
	}
	if n := len(linkDownRows(t, st)); n != 0 {
		t.Fatalf("an open session never raises %s, got %d", linkDownKind, n)
	}
	alerts, _ := st.Alert().List("t1", 20)
	for _, a := range alerts {
		if a.Kind == "feed-down" && a.EventID != "feeddown:2026-11-25:18:05 CT" {
			t.Fatalf("FEED DOWN episode %q, want the boot instant feeddown:2026-11-25:18:05 CT", a.EventID)
		}
	}
	if n := countContaining(rec.all(), "feed DOWN"); n != 1 {
		t.Fatalf("want exactly one FEED DOWN owner push, got %d: %q", n, rec.all())
	}
}

// ── P2-1 / P3-2 / P3-3 (integ review 2026-11-29) ─────────────────────────────

// timedPush is one owner push with the beat that produced it.
type timedPush struct {
	at  time.Time
	msg string
}

// walkBeats drives checkFeedDown once a minute over [from, to) — the 60 s
// monitor beat — and returns every owner push with the beat that sent it.
func walkBeats(t *testing.T, at *AutoTrader, clk *time.Time, rec *pushRec, flush func(), from, to time.Time) []timedPush {
	t.Helper()
	flush()
	seen := len(rec.all())
	var out []timedPush
	for now := from; now.Before(to); now = now.Add(time.Minute) {
		*clk = now
		at.checkFeedDown(now)
		flush()
		msgs := rec.all()
		for _, m := range msgs[seen:] {
			out = append(out, timedPush{now, m})
		}
		seen = len(msgs)
	}
	return out
}

func describePushes(ps []timedPush) string {
	var b strings.Builder
	for _, p := range ps {
		b.WriteString("\n  " + p.at.In(chicagoLoc()).Format("Mon 01-02 15:04") + "  " + strings.SplitN(p.msg, "\n", 2)[0])
	}
	return b.String()
}

// P2-1 storm: the owner closes NinjaTrader at Thu 2026-12-24 12:30 CT, after the
// 12:15 Christmas Eve close. CME stays shut through Christmas and the weekend
// and reopens Sun 12-27 17:00. Every minute is walked: exactly ONE P0 (12:41),
// NO hourly reminder (before: 1 P0 + a STILL DOWN every hour, ~20 by Fri 16:00),
// and ONE "still not connected — CME opens in 30 min" at Sun 16:30 — never earlier.
func TestLinkDownChristmasClosureOneP0AndOnePreOpenReminder(t *testing.T) {
	clk := ctTimeAt(t, "2026-12-24", "12:30")
	rec, flush := installPushAt(t, &clk)
	at, st := feedTrader(t)
	at.startTime = ctTimeAt(t, "2026-12-24", "09:00")
	withProvider(t, nil)
	withLinkState(t, false, ctTimeAt(t, "2026-12-24", "12:30"))

	pushes := walkBeats(t, at, &clk, rec, flush, ctTimeAt(t, "2026-12-24", "12:30"), ctTimeAt(t, "2026-12-27", "17:00"))
	if len(pushes) != 2 {
		t.Fatalf("12-24 12:30 -> 12-27 17:00 with NT8 closed: want exactly 2 pushes (the P0, the Sun 16:30 pre-open reminder), got %d:%s", len(pushes), describePushes(pushes))
	}
	p0, pre := pushes[0], pushes[1]
	if !strings.Contains(p0.msg, "NT8 NOT CONNECTED") || !p0.at.Equal(ctTimeAt(t, "2026-12-24", "12:41")) {
		t.Fatalf("the P0 must go out at 12:41 (link down > 10 min): %s", describePushes(pushes[:1]))
	}
	if !pre.at.Equal(ctTimeAt(t, "2026-12-27", "16:30")) {
		t.Fatalf("the only reminder must be 30 min before NextCMEOpen (Sun 12-27 17:00): %s", describePushes(pushes[1:]))
	}
	for _, want := range []string{"STILL NOT CONNECTED", "CME opens in 30 min", "12-27 17:00 CT", "since 12-24 12:30 CT", "Open NinjaTrader"} {
		if !strings.Contains(pre.msg, want) {
			t.Fatalf("pre-open reminder %q lacks %q", pre.msg, want)
		}
	}
	if n := len(linkDownRows(t, st)); n != 1 {
		t.Fatalf("one spell, one row: got %d", n)
	}
}

// P2-1: the 11-27 early-close afternoon (close 12:15, weekly schedule open to
// 16:00, then the weekend) with NinjaTrader closed from 12:20 gives ONE push
// through Sunday 16:29, and the pre-open reminder at 16:30.
func TestLinkDownEarlyCloseAfternoonOnePush(t *testing.T) {
	clk := ctTimeAt(t, "2026-11-27", "12:20")
	rec, flush := installPushAt(t, &clk)
	at, _ := feedTrader(t)
	at.startTime = ctTimeAt(t, "2026-11-27", "08:00")
	withProvider(t, nil)
	withLinkState(t, false, ctTimeAt(t, "2026-11-27", "12:20"))

	pushes := walkBeats(t, at, &clk, rec, flush, ctTimeAt(t, "2026-11-27", "12:20"), ctTimeAt(t, "2026-11-29", "16:30"))
	if len(pushes) != 1 || !strings.Contains(pushes[0].msg, "NT8 NOT CONNECTED") {
		t.Fatalf("early-close afternoon + weekend: want exactly 1 push (the P0), got %d:%s", len(pushes), describePushes(pushes))
	}
	more := walkBeats(t, at, &clk, rec, flush, ctTimeAt(t, "2026-11-29", "16:30"), ctTimeAt(t, "2026-11-29", "17:00"))
	if len(more) != 1 || !strings.Contains(more[0].msg, "CME opens in 30 min") || !more[0].at.Equal(ctTimeAt(t, "2026-11-29", "16:30")) {
		t.Fatalf("want the one pre-open reminder at Sun 16:30, got:%s", describePushes(more))
	}
}

// P2-1 exception: a trader holding a position (or a working order) when NT8 is
// not connected hears it again at once — on the NEXT beat, never the P0's own
// (P3-3) — then nothing until the pre-open reminder.
func TestLinkDownHoldingRemindsOnTheNextBeat(t *testing.T) {
	for _, kind := range []string{"position", "working order"} {
		clk := ctTimeAt(t, "2026-12-24", "12:30")
		rec, flush := installPushAt(t, &clk)
		at, st := feedTrader(t)
		at.startTime = ctTimeAt(t, "2026-12-24", "09:00")
		withProvider(t, nil)
		withLinkState(t, false, ctTimeAt(t, "2026-12-24", "12:30"))
		if kind == "position" {
			if err := st.Position().Create(&store.TraderPosition{TraderID: "t1", Symbol: "MNQ", Side: "LONG", Account: "Sim101",
				ExchangeType: "ninjatrader", EntryQuantity: 1, Quantity: 1, EntryPrice: 30000,
				EntryTime: clk.Add(-time.Hour).UnixMilli(), Status: "OPEN"}); err != nil {
				t.Fatal(err)
			}
		} else {
			if err := st.ArmedOrders().UpsertArm(&store.ArmedOrderDB{TraderID: "t1", PlanID: "2026-12-24:NY:t1", Version: 1, Session: "NY",
				Scenario: "S1", Side: "long", EntryPx: 29950, StopPx: 29930, TargetPx: 29990,
				State: store.StateWorking, SignalID: "sig-ld"}); err != nil {
				t.Fatal(err)
			}
		}
		pushes := walkBeats(t, at, &clk, rec, flush, ctTimeAt(t, "2026-12-24", "12:30"), ctTimeAt(t, "2026-12-27", "17:00"))
		if len(pushes) != 3 {
			t.Fatalf("%s: want 3 pushes (P0 12:41, holding reminder 12:42, pre-open Sun 16:30), got %d:%s", kind, len(pushes), describePushes(pushes))
		}
		if !pushes[0].at.Equal(ctTimeAt(t, "2026-12-24", "12:41")) || !strings.Contains(pushes[0].msg, "NT8 NOT CONNECTED") {
			t.Fatalf("%s: P0 first at 12:41:%s", kind, describePushes(pushes))
		}
		if !pushes[1].at.Equal(ctTimeAt(t, "2026-12-24", "12:42")) || !strings.Contains(pushes[1].msg, "STILL NOT CONNECTED") || !strings.Contains(pushes[1].msg, kind) {
			t.Fatalf("%s: the holding reminder goes on the NEXT beat (12:42) and names the %s:%s", kind, kind, describePushes(pushes))
		}
		if !pushes[2].at.Equal(ctTimeAt(t, "2026-12-27", "16:30")) || !strings.Contains(pushes[2].msg, "CME opens in 30 min") {
			t.Fatalf("%s: then the pre-open reminder at Sun 16:30:%s", kind, describePushes(pushes))
		}
	}
}

// P3-2: a FEED DOWN spell that a calendar close interrupts is ONE outage. Thu
// 2026-11-26 (Thanksgiving, CME halts 12:00): the last bar closed 10:00 and NT8
// went down with it; FEED DOWN fires 10:11. At 12:00 the market closes with the
// link still down — the closed branch must NOT raise a second P0 nt8-link-down
// for the same spell (before: one at 12:00). The pre-open reminder (16:30, the
// 17:00 reopen) still comes.
func TestLinkDownNoSecondP0WhenFeedDownRunsIntoTheClosure(t *testing.T) {
	clk := ctTimeAt(t, "2026-11-26", "10:05")
	rec, flush := installPushAt(t, &clk)
	at, st := feedTrader(t)
	at.startTime = ctTimeAt(t, "2026-11-26", "06:00")
	lastBarOpen := ctTimeAt(t, "2026-11-26", "09:59")
	withProvider(t, []market.Kline{{OpenTime: lastBarOpen.UnixMilli()}})
	withLinkState(t, false, ctTimeAt(t, "2026-11-26", "10:00"))

	pushes := walkBeats(t, at, &clk, rec, flush, ctTimeAt(t, "2026-11-26", "10:05"), ctTimeAt(t, "2026-11-26", "16:59"))
	var feedDown, linkDown, other int
	for _, p := range pushes {
		switch {
		case strings.Contains(p.msg, "NT8 NOT CONNECTED"):
			linkDown++
		case strings.Contains(p.msg, "feed DOWN") && !strings.Contains(p.msg, "STILL"):
			feedDown++
		case strings.Contains(p.msg, "CME opens in 30 min"):
			if !p.at.Equal(ctTimeAt(t, "2026-11-26", "16:30")) {
				t.Fatalf("pre-open reminder at %s, want 16:30", p.at)
			}
			other++
		}
	}
	if feedDown != 1 || linkDown != 0 {
		t.Fatalf("one outage across the 12:00 close: want 1 FEED DOWN and 0 nt8-link-down pushes, got %d / %d:%s", feedDown, linkDown, describePushes(pushes))
	}
	if n := len(linkDownRows(t, st)); n != 0 {
		t.Fatalf("no nt8-link-down row for a spell FEED DOWN already reported, got %d", n)
	}
	if other != 1 {
		t.Fatalf("the pre-open reminder still comes once (16:30), got %d:%s", other, describePushes(pushes))
	}
}

// P3-2 boundary: the link coming back during the closure ends the handover; a
// NEW drop later in the same closure is a new fault and gets its P0.
func TestLinkDownNewDropAfterHandoverStillAlerts(t *testing.T) {
	clk := ctTimeAt(t, "2026-11-26", "10:05")
	rec, flush := installPushAt(t, &clk)
	at, _ := feedTrader(t)
	at.startTime = ctTimeAt(t, "2026-11-26", "06:00")
	withProvider(t, []market.Kline{{OpenTime: ctTimeAt(t, "2026-11-26", "09:59").UnixMilli()}})
	withLinkState(t, false, ctTimeAt(t, "2026-11-26", "10:00"))
	_ = walkBeats(t, at, &clk, rec, flush, ctTimeAt(t, "2026-11-26", "10:05"), ctTimeAt(t, "2026-11-26", "12:30"))

	withLinkState(t, true, time.Time{})
	_ = walkBeats(t, at, &clk, rec, flush, ctTimeAt(t, "2026-11-26", "12:30"), ctTimeAt(t, "2026-11-26", "13:00"))
	withLinkState(t, false, ctTimeAt(t, "2026-11-26", "13:00"))
	pushes := walkBeats(t, at, &clk, rec, flush, ctTimeAt(t, "2026-11-26", "13:00"), ctTimeAt(t, "2026-11-26", "13:30"))
	if n := len(pushes); n != 1 || !strings.Contains(pushes[0].msg, "NT8 NOT CONNECTED") {
		t.Fatalf("a new drop at 13:00 after the link came back is a new spell: want its one P0, got:%s", describePushes(pushes))
	}
}

// When the pre-open minute is also the first beat that sees this trader holding
// (the two follow-ups coincide), each goes on its own key: the box-wide pre-open
// message (another trader may already have sent it) never swallows this
// trader's holding message.
func TestLinkDownPreOpenAndHoldingOnOneBeatKeepBothMessages(t *testing.T) {
	clk := ctTimeAt(t, "2026-12-27", "16:30")
	rec, flush := installPushAt(t, &clk)
	at, st := feedTrader(t)
	since := ctTimeAt(t, "2026-12-24", "12:30")
	withLinkState(t, false, since)
	if err := st.Position().Create(&store.TraderPosition{TraderID: "t1", Symbol: "MNQ", Side: "LONG", Account: "Sim101",
		ExchangeType: "ninjatrader", EntryQuantity: 1, Quantity: 1, EntryPrice: 30000,
		EntryTime: since.Add(-time.Hour).UnixMilli(), Status: "OPEN"}); err != nil {
		t.Fatal(err)
	}
	// Another trader on the box already sent the box-wide pre-open message.
	ownerpush.Push(linkDownReminderKey(since, "preopen", ""), "pre-open (other trader)")
	at.feedEpisodeMu.Lock()
	at.linkDownEpisode = "linkdown:" + strconv.FormatInt(since.Unix(), 10)
	at.feedEpisodeMu.Unlock()

	at.linkDownFollowUps(since, clk)
	flush()
	msgs := rec.all()
	if n := countContaining(msgs, "holds an open position"); n != 1 {
		t.Fatalf("the holding message must reach the owner on its own key, got %q", msgs)
	}
	if n := len(msgs); n != 2 {
		t.Fatalf("want the other trader's pre-open + this trader's holding message (pre-open deduped by key), got %d: %q", n, msgs)
	}
}
