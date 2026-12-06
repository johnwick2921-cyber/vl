package tradealert

import (
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"vl/internal/ownerpush"
	"vl/kernel"
)

// Every ending of a queued trade message (Q2): sent (tradealert_test.go),
// failed -> retried -> sent (tradealert_test.go), failed -> GIVEN UP, budget
// spent -> DROPPED, no chat bound -> SKIPPED (not retried), queue full ->
// dropped oldest (tradealert_test.go), trader off / env off -> skipped
// (tradealert_test.go). A restart loses the in-memory queue: trade messages are
// not persisted (stated in the guide; the ledger row is the record).

func TestTradeAlertBudgetSpentDropsAndCounts(t *testing.T) {
	st := newStore(t)
	addTrader(t, st, "tr-bud", "budget")
	f := &fakeSender{}
	n := newNotifier(t, st, f, func(c *Config) { c.PerHour = 2 })
	openArmed(t, st, "tr-bud", "s1", "LONG", 1, 25000, sessionBase)
	exitFill(t, st, "tr-bud", "s1", "LONG", "tp", 1, 25010, sessionBase.Add(time.Minute))
	openArmed(t, st, "tr-bud", "s2", "LONG", 1, 25000, sessionBase.Add(2*time.Minute))
	flush(t, n)
	if got := f.got(); len(got) != 2 {
		t.Fatalf("budget 2/hour delivered %d", len(got))
	}
	if s := n.Stats(); s.DroppedBudget != 1 {
		t.Fatalf("dropped_budget = %d, want 1", s.DroppedBudget)
	}
}

func TestTradeAlertGivesUpAfterMaxAttempts(t *testing.T) {
	st := newStore(t)
	addTrader(t, st, "tr-gu", "giveup")
	now := sessionBase
	var mu sync.Mutex
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	f := &fakeSender{fail: 1000, err: errors.New("network down")}
	n := newNotifier(t, st, f, func(c *Config) { c.Now = clock })
	openArmed(t, st, "tr-gu", "s1", "LONG", 1, 25000, sessionBase)
	flush(t, n)
	for i := 0; i < 10 && n.Stats().GaveUp == 0; i++ {
		mu.Lock()
		now = now.Add(10 * time.Minute)
		mu.Unlock()
		flush(t, n)
	}
	s := n.Stats()
	if s.GaveUp != 1 || s.Failed != maxAttempts || s.RetryHeld != 0 {
		t.Fatalf("give-up accounting: %+v (want gave_up 1, failed %d)", s, maxAttempts)
	}
}

func TestTradeAlertUnboundIsSkippedNotRetried(t *testing.T) {
	st := newStore(t)
	addTrader(t, st, "tr-ub", "unbound")
	f := &fakeSender{fail: 1000, err: ownerpush.ErrNotBound}
	n := newNotifier(t, st, f)
	openArmed(t, st, "tr-ub", "s1", "LONG", 1, 25000, sessionBase)
	flush(t, n)
	if s := n.Stats(); s.SkippedUnbound != 1 || s.Failed != 0 || s.RetryHeld != 0 {
		t.Fatalf("unbound must skip without retry: %+v", s)
	}
}

// Q4: "today" is the CME session day — it rolls at 17:00 CT, including on the
// DST change day (2026-11-01, CDT -> CST).
func TestTradeAlertTodayTotalRollsAt1700CT(t *testing.T) {
	for _, day := range []time.Time{
		time.Date(2026, 11, 25, 0, 0, 0, 0, kernel.CTLocation()),
		time.Date(2026, 11, 1, 0, 0, 0, 0, kernel.CTLocation()), // DST ends 02:00
		time.Date(2026, 3, 8, 0, 0, 0, 0, kernel.CTLocation()),  // DST starts 02:00
	} {
		t.Run(day.Format("2006-01-02"), func(t *testing.T) {
			st := newStore(t)
			addTrader(t, st, "tr-roll", "roll")
			before := time.Date(day.Year(), day.Month(), day.Day(), 16, 59, 0, 0, kernel.CTLocation())
			after := time.Date(day.Year(), day.Month(), day.Day(), 17, 1, 0, 0, kernel.CTLocation())
			openArmed(t, st, "tr-roll", "old", "LONG", 1, 25000, before.Add(-time.Hour))
			exitFill(t, st, "tr-roll", "old", "LONG", "tp", 1, 25050, before) // +100, old session
			f := &fakeSender{}
			n := newNotifier(t, st, f)
			openArmed(t, st, "tr-roll", "new", "LONG", 1, 25000, after.Add(-30*time.Second))
			exitFill(t, st, "tr-roll", "new", "LONG", "sl", 1, 24990, after) // -20, new session
			flush(t, n)
			got := f.got()
			if len(got) != 2 {
				t.Fatalf("got %d messages", len(got))
			}
			if !strings.Contains(got[1], "Today (CME day from 17:00 CT): -$20.00 on 1 trade(s)") {
				t.Fatalf("day total did not roll at 17:00 CT:\n%s", got[1])
			}
		})
	}
}
