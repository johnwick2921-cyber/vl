package tradealert

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"vl/internal/ownerpush"
	"vl/kernel"
	"vl/store"
)

// ── fixture ────────────────────────────────────────────────────────────────

type fakeSender struct {
	mu    sync.Mutex
	msgs  []string
	calls int
	fail  int // fail the first N calls
	err   error
	panic bool
	block chan struct{}
}

func (f *fakeSender) send(text string) error {
	if f.block != nil {
		<-f.block
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.panic {
		panic("sender exploded")
	}
	if f.calls <= f.fail {
		return f.err
	}
	f.msgs = append(f.msgs, text)
	return nil
}

func (f *fakeSender) got() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.msgs...)
}

var sessionBase = time.Date(2026, 11, 25, 14, 0, 0, 0, kernel.CTLocation())

func newStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.New(filepath.Join(t.TempDir(), "ta.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func addTrader(t *testing.T, st *store.Store, id, name string) {
	t.Helper()
	if err := st.Trader().Create(&store.Trader{ID: id, UserID: "default", Name: name, AIModelID: "m", ExchangeID: "x", InitialBalance: 1000}); err != nil {
		t.Fatal(err)
	}
}

func newNotifier(t *testing.T, st *store.Store, f *fakeSender, mod ...func(*Config)) *Notifier {
	t.Helper()
	// no send spacing in the fixture (TestTradeAlertTradeSendsAreSpaced... pins
	// the production 1 s default)
	cfg := Config{Store: st, Send: f.send, Enabled: func() bool { return true }, MinSendGap: -1}
	for _, m := range mod {
		m(&cfg)
	}
	n := New(cfg)
	restore := st.Position().SetEventSink(n.Enqueue)
	t.Cleanup(func() { restore(); n.Close() })
	return n
}

// openArmed is the production write materializeArmedEntry makes at the fill.
func openArmed(t *testing.T, st *store.Store, trader, sig, side string, qty, px float64, at time.Time) *store.TraderPosition {
	t.Helper()
	row := &store.TraderPosition{
		TraderID: trader, ExchangeType: "ninjatrader", ExchangePositionID: "armed_" + sig,
		Symbol: "MNQ", Side: side, Quantity: qty, EntryQuantity: qty, EntryPrice: px,
		EntryTime: at.UnixMilli(), EntryOrderID: sig, Leverage: 1, Status: "OPEN",
		Source: "armed_entry", Account: "Sim101", CitedScenarioID: "mentor-1795615380100855688-1",
	}
	if err := st.Position().CreateOpenPosition(row); err != nil {
		t.Fatal(err)
	}
	return row
}

// exitFill is the production write the NT8 close sync makes for one exit fill.
func exitFill(t *testing.T, st *store.Store, trader, sig, side, reason string, qty, px float64, at time.Time) store.NT8ExitResult {
	t.Helper()
	res, err := st.Position().ApplyNT8Exit(store.NT8ExitReceipt{
		ID: fmt.Sprintf("rcpt-%s-%s-%v-%d", sig, reason, qty, at.UnixMilli()), Account: "Sim101", Symbol: "MNQ", Side: side,
		SignalID: sig, TraderID: trader, ExchangeType: "ninjatrader", Reason: reason,
		Quantity: qty, Price: px, PointValue: 2, ExitMs: at.UnixMilli(), ReceivedMs: at.UnixMilli(),
	})
	if err != nil || !res.Applied {
		t.Fatalf("exit not applied: %+v %v", res, err)
	}
	return res
}

func flush(t *testing.T, n *Notifier) {
	t.Helper()
	if !n.Flush(5 * time.Second) {
		t.Fatal("notifier did not drain")
	}
}

func mustContain(t *testing.T, msg string, parts ...string) {
	t.Helper()
	for _, p := range parts {
		if !strings.Contains(msg, p) {
			t.Fatalf("message lacks %q:\n%s", p, msg)
		}
	}
}

// ── entry ──────────────────────────────────────────────────────────────────

// An entry FILL (the open row the armed fill handler writes) sends exactly one
// message with trader, side, qty, fill price, stop, target, setup and account.
// The stop/target are the BROKER's accepted values when the book reported them.
func TestTradeAlertEntryFillSendsOneMessageWithTheFields(t *testing.T) {
	st := newStore(t)
	addTrader(t, st, "tr-hoang", "hoang")
	if err := st.ArmedOrders().UpsertArm(&store.ArmedOrderDB{TraderID: "tr-hoang", PlanID: "mentor:tr-hoang", Version: 1, Session: "MENTOR",
		Scenario: "mentor-1795615380100855688-1", Side: "short", EntryPx: 25421.25, StopPx: 25440.5, TargetPx: 25217, State: "working",
		SignalID: "sig-in", Condition: "PLH"}); err != nil {
		t.Fatal(err)
	}
	bs, bt := 25441.0, 25217.0
	if err := st.AcceptedRisk().Append(&store.AcceptedRisk{TraderID: "tr-hoang", SignalID: "sig-in", Symbol: "MNQ", Account: "Sim101",
		Side: "SHORT", Quantity: 5, AcceptedStopPx: &bs, AcceptedTargetPx: &bt}); err != nil {
		t.Fatal(err)
	}
	f := &fakeSender{}
	n := newNotifier(t, st, f)
	openArmed(t, st, "tr-hoang", "sig-in", "SHORT", 5, 25421.5, sessionBase)
	flush(t, n)
	got := f.got()
	if len(got) != 1 {
		t.Fatalf("entry fill sent %d messages, want 1: %q", len(got), got)
	}
	mustContain(t, got[0], "IN", "hoang", "SHORT", "5 MNQ", "@ 25421.50", "stop 25441.00", "target 25217.00", "setup PLH", "Sim101", "14:00 CT")
	t.Logf("sample entry message:\n%s", got[0])
}

// A part fill then the completing frame (the cumulative grow) is TWO messages:
// the open of 3 and the add of +2, clearly worded.
func TestTradeAlertScaleInIsItsOwnMessage(t *testing.T) {
	st := newStore(t)
	addTrader(t, st, "tr-a", "alpha")
	f := &fakeSender{}
	n := newNotifier(t, st, f)
	row := openArmed(t, st, "tr-a", "sig-scale", "LONG", 3, 29645, sessionBase)
	flush(t, n)
	if err := st.Position().SetPositionQuantityAndPrice(row.ID, 5, 29645.4); err != nil {
		t.Fatal(err)
	}
	flush(t, n)
	got := f.got()
	if len(got) != 2 {
		t.Fatalf("part fill + completing fill sent %d messages, want 2: %q", len(got), got)
	}
	mustContain(t, got[0], "IN", "3 MNQ", "@ 29645.00")
	mustContain(t, got[1], "ADDED", "alpha", "LONG", "+2", "now 5", "avg entry 29645.40")
	t.Logf("sample add message:\n%s", got[1])
}

// ── exit ───────────────────────────────────────────────────────────────────

// A partial exit is one message (leg P&L, contracts still open); the final exit
// is one message with the trade's P&L (pnl_corrected — the dashboard's number)
// and the trader's CME-day total and trade count from pnl_corrected only.
func TestTradeAlertExitSendsPnLAndTodayTotal(t *testing.T) {
	st := newStore(t)
	addTrader(t, st, "tr-hoang", "hoang")
	// An EARLIER trade today whose P&L was CORRECTED (realized 100, corrected
	// 80): the day total must read the corrected column (wrong-field pin).
	prev := openArmed(t, st, "tr-hoang", "sig-prev", "LONG", 1, 25000, sessionBase.Add(-2*time.Hour))
	exitFill(t, st, "tr-hoang", "sig-prev", "LONG", "tp", 1, 25050, sessionBase.Add(-time.Hour))
	if err := st.GormDB().Exec(`UPDATE trader_positions SET pnl_corrected = 80, realized_pnl = 100 WHERE id = ?`, prev.ID).Error; err != nil {
		t.Fatal(err)
	}

	f := &fakeSender{}
	n := newNotifier(t, st, f)
	openArmed(t, st, "tr-hoang", "sig-out", "SHORT", 5, 25421.5, sessionBase)
	exitFill(t, st, "tr-hoang", "sig-out", "SHORT", "tp", 3, 25402, sessionBase.Add(10*time.Minute))
	exitFill(t, st, "tr-hoang", "sig-out", "SHORT", "sl", 2, 25421.5, sessionBase.Add(20*time.Minute))
	flush(t, n)
	got := f.got()
	if len(got) != 3 {
		t.Fatalf("open + partial + close sent %d messages, want 3: %q", len(got), got)
	}
	// partial: (25421.5-25402)*3*2 = +117.00
	mustContain(t, got[1], "PART OUT", "hoang", "SHORT", "3 of 5 MNQ", "@ 25402.00", "target", "leg +$117.00", "2 still open", "14:10 CT")
	// close: trade total = 117 + 0 = +117.00; day = 80 + 117 = +197.00 on 2
	mustContain(t, got[2], "OUT", "last 2 of 5", "@ 25421.50", "stop", "P&L +$117.00", "Today (CME day from 17:00 CT): +$197.00 on 2 trade(s)", "14:20 CT")
	if strings.Contains(got[2], "+$217.00") {
		t.Fatalf("day total read realized_pnl, not pnl_corrected:\n%s", got[2])
	}
	t.Logf("sample partial message:\n%s", got[1])
	t.Logf("sample exit message:\n%s", got[2])
}

// A reconcile close (pnl_corrected NULL) never shows the writer's estimate as
// the trade's P&L: it says "not verified yet", and the day line counts it as
// left out (wrong-field pin, second half).
func TestTradeAlertUnverifiedCloseIsSaidSo(t *testing.T) {
	st := newStore(t)
	addTrader(t, st, "tr-r", "rec")
	f := &fakeSender{}
	n := newNotifier(t, st, f)
	row := openArmed(t, st, "tr-r", "sig-rec", "LONG", 1, 25000, sessionBase)
	if closed, err := st.Position().ClosePosition(row.ID, 24975, "reconcile_priced", -50, 0, "sync"); err != nil || !closed {
		t.Fatalf("reconcile close: %v %v", closed, err)
	}
	flush(t, n)
	got := f.got()
	if len(got) != 2 {
		t.Fatalf("got %d messages, want 2: %q", len(got), got)
	}
	mustContain(t, got[1], "OUT", "P&L not verified yet", "raw estimate -$50.00", "1 not verified and left out of the total", "+$0.00 on 1 trade(s)")
	if strings.Contains(got[1], "P&L -$50.00") {
		t.Fatalf("an unverified close showed the raw estimate as its P&L:\n%s", got[1])
	}
}

// ── switches ───────────────────────────────────────────────────────────────

// The owner's per-trader switch OFF: no message for that trader; another
// trader (no row = default ON) still gets his.
func TestTradeAlertTraderSwitchOffSendsNothing(t *testing.T) {
	st := newStore(t)
	addTrader(t, st, "tr-off", "quiet")
	addTrader(t, st, "tr-on", "loud")
	if err := st.TradeAlertSettings().Set("tr-off", false); err != nil {
		t.Fatal(err)
	}
	f := &fakeSender{}
	n := newNotifier(t, st, f)
	openArmed(t, st, "tr-off", "sig-off", "LONG", 1, 25000, sessionBase)
	exitFill(t, st, "tr-off", "sig-off", "LONG", "sl", 1, 24990, sessionBase.Add(time.Minute))
	openArmed(t, st, "tr-on", "sig-on", "LONG", 1, 25000, sessionBase)
	flush(t, n)
	got := f.got()
	if len(got) != 1 || !strings.Contains(got[0], "loud") {
		t.Fatalf("switch OFF trader still messaged (or ON trader missed): %q", got)
	}
	if s := n.Stats(); s.SkippedTraderOff != 2 {
		t.Fatalf("skipped_trader_off = %d, want 2", s.SkippedTraderOff)
	}
	// back ON (an overwrite, never a delete) -> messages again
	if err := st.TradeAlertSettings().Set("tr-off", true); err != nil {
		t.Fatal(err)
	}
	openArmed(t, st, "tr-off", "sig-off2", "LONG", 1, 25000, sessionBase.Add(2*time.Minute))
	flush(t, n)
	if got := f.got(); len(got) != 2 || !strings.Contains(got[1], "quiet") {
		t.Fatalf("switch back ON did not message: %q", got)
	}
}

// TRADE_ALERTS=off in the environment: no message for anyone.
func TestTradeAlertEnvOffSendsNothing(t *testing.T) {
	for _, v := range []string{"off", "OFF", "0", "false", "no"} {
		t.Run(v, func(t *testing.T) {
			t.Setenv(EnvVar, v)
			st := newStore(t)
			addTrader(t, st, "tr-e", "env")
			f := &fakeSender{}
			n := newNotifier(t, st, f)
			openArmed(t, st, "tr-e", "sig-e", "LONG", 1, 25000, sessionBase)
			exitFill(t, st, "tr-e", "sig-e", "LONG", "tp", 1, 25010, sessionBase.Add(time.Minute))
			flush(t, n)
			if got := f.got(); len(got) != 0 {
				t.Fatalf("%s=%s still sent %q", EnvVar, v, got)
			}
			if s := n.Stats(); s.SkippedEnvOff != 2 {
				t.Fatalf("skipped_env_off = %d, want 2", s.SkippedEnvOff)
			}
		})
	}
	t.Run("unset-is-on", func(t *testing.T) {
		t.Setenv(EnvVar, "")
		if !EnvEnabled() {
			t.Fatal("unset must be ON")
		}
	})
}

// ── separation from the ops channel ────────────────────────────────────────

// 100 trade messages use none of the ops budget: every one is delivered, and
// an ops alert (a non-P0 kind, which IS bound by the 30/hour backstop, and a
// P0) still goes out at once, with no ops drop.
func TestTradeAlertOpsBudgetUnaffectedBy100TradeMessages(t *testing.T) {
	var opsMu sync.Mutex
	var ops []string
	p := ownerpush.NewE(func(text string) error {
		opsMu.Lock()
		ops = append(ops, text)
		opsMu.Unlock()
		return nil
	})
	p.SetEnabledForTest(func() bool { return true })
	defer ownerpush.Use(p)()

	st := newStore(t)
	addTrader(t, st, "tr-b", "busy")
	f := &fakeSender{}
	n := newNotifier(t, st, f)
	for i := 0; i < 50; i++ {
		sig := fmt.Sprintf("sig-b-%d", i)
		at := sessionBase.Add(time.Duration(i) * time.Minute)
		openArmed(t, st, "tr-b", sig, "LONG", 1, 25000, at)
		exitFill(t, st, "tr-b", sig, "LONG", "tp", 1, 25004, at.Add(10*time.Second))
	}
	flush(t, n)
	if got := f.got(); len(got) != 100 {
		t.Fatalf("delivered %d of 100 trade messages (budget %d/hour must hold them all)", len(got), PerHourDefault)
	}
	if !ownerpush.Push("bar-hole-unfilled|MNQ:1", "ops: missing bars") || !ownerpush.Push("feed-down|ep1", "ops: FEED DOWN") {
		t.Fatalf("an ops alert was refused after 100 trade messages: %+v", p.Stats())
	}
	p.Flush()
	opsMu.Lock()
	defer opsMu.Unlock()
	if len(ops) != 2 {
		t.Fatalf("ops channel delivered %d messages, want exactly the 2 ops alerts (trade messages must not ride it): %q", len(ops), ops)
	}
	if s := p.Stats(); s.Dropped != 0 || s.Held != 0 {
		t.Fatalf("ops channel dropped/held: %+v", s)
	}
}

// ── never blocks ───────────────────────────────────────────────────────────

// With the sender wedged and the queue full, Enqueue still returns at once:
// the oldest waiting message is dropped (counted), the newest kept.
func TestTradeAlertQueueFullNeverBlocksTheCaller(t *testing.T) {
	st := newStore(t)
	addTrader(t, st, "tr-q", "queue")
	f := &fakeSender{block: make(chan struct{})}
	n := newNotifier(t, st, f, func(c *Config) { c.QueueCap = 4; c.SendTimeout = time.Hour })
	defer close(f.block)
	row := openArmed(t, st, "tr-q", "sig-q", "LONG", 1, 25000, sessionBase) // wedges the worker in send
	time.Sleep(50 * time.Millisecond)
	done := make(chan struct{})
	go func() {
		for i := 0; i < 1000; i++ {
			n.Enqueue(store.PositionEvent{Kind: store.PositionAdded, PositionID: row.ID, QtyAfter: float64(i + 2), Writer: "test"})
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Enqueue BLOCKED with the queue full and the sender wedged")
	}
	s := n.Stats()
	if s.DroppedQueueFull < 990 || s.Queued != 4 {
		t.Fatalf("queue-full accounting: %+v (want >=990 dropped, 4 queued)", s)
	}
	n.mu.Lock()
	last := n.q[len(n.q)-1].ev.QtyAfter
	n.mu.Unlock()
	if last != 1001 {
		t.Fatalf("newest message not kept: tail QtyAfter=%v, want 1001", last)
	}
}

// ── never touches the order path ───────────────────────────────────────────

// A sender that fails, or panics, and a sink that panics: every production
// position write still returns nil and writes its row exactly as without the
// alert. A failed send is retried (bounded) and then delivered.
func TestTradeAlertSendErrorNeverTouchesTheOrderPath(t *testing.T) {
	t.Run("failing-sender-retried", func(t *testing.T) {
		st := newStore(t)
		addTrader(t, st, "tr-f", "fail")
		now := sessionBase
		var clockMu sync.Mutex
		clock := func() time.Time { clockMu.Lock(); defer clockMu.Unlock(); return now }
		f := &fakeSender{fail: 2, err: errors.New("telegram 502")}
		n := newNotifier(t, st, f, func(c *Config) { c.Now = clock })
		row := openArmed(t, st, "tr-f", "sig-f", "LONG", 2, 25000, sessionBase)
		res := exitFill(t, st, "tr-f", "sig-f", "LONG", "tp", 2, 25010, sessionBase.Add(time.Minute))
		if !res.Closed || res.Position.ID != row.ID {
			t.Fatalf("exit write changed by the alert: %+v", res)
		}
		flush(t, n)
		if s := n.Stats(); s.Failed != 2 || s.RetryHeld != 2 {
			t.Fatalf("after 2 failures: %+v", s)
		}
		for i := 0; i < 3 && len(f.got()) < 2; i++ {
			clockMu.Lock()
			now = now.Add(5 * time.Minute)
			clockMu.Unlock()
			flush(t, n)
			time.Sleep(20 * time.Millisecond)
		}
		if got := f.got(); len(got) != 2 {
			t.Fatalf("failed sends not retried to delivery: %q stats=%+v", got, n.Stats())
		}
	})
	t.Run("panicking-sender", func(t *testing.T) {
		st := newStore(t)
		addTrader(t, st, "tr-p", "panic")
		f := &fakeSender{panic: true}
		n := newNotifier(t, st, f)
		row := openArmed(t, st, "tr-p", "sig-p", "LONG", 1, 25000, sessionBase)
		res := exitFill(t, st, "tr-p", "sig-p", "LONG", "sl", 1, 24990, sessionBase.Add(time.Minute))
		flush(t, n)
		got, err := st.Position().ByID(row.ID)
		if err != nil || got.Status != "CLOSED" || got.PnlCorrected == nil || *got.PnlCorrected != -20 || !res.Closed {
			t.Fatalf("row not closed as the receipt says: %+v %v", got, err)
		}
		if s := n.Stats(); s.Failed == 0 {
			t.Fatalf("a panicking send was not counted as failed: %+v", s)
		}
	})
	t.Run("panicking-sink", func(t *testing.T) {
		st := newStore(t)
		defer st.Position().SetEventSink(func(store.PositionEvent) { panic("observer exploded") })()
		row := openArmed(t, st, "tr-s", "sig-s", "LONG", 1, 25000, sessionBase)
		res := exitFill(t, st, "tr-s", "sig-s", "LONG", "tp", 1, 25010, sessionBase.Add(time.Minute))
		if !res.Closed || res.Position.ID != row.ID {
			t.Fatalf("a panicking sink broke the exit write: %+v", res)
		}
		if closed, err := st.Position().ClosePosition(row.ID, 1, "x", 0, 0, "sync"); err != nil || closed {
			t.Fatalf("guarded close of a CLOSED row must stay a no-op: %v %v", closed, err)
		}
	})
}

// A guarded no-op (a reconcile close of a row close-sync already closed), a
// pending NT8 receipt and a replayed receipt are NOT fill changes: no message.
func TestTradeAlertNoMessageWithoutACommittedFillChange(t *testing.T) {
	st := newStore(t)
	addTrader(t, st, "tr-n", "noop")
	f := &fakeSender{}
	n := newNotifier(t, st, f)
	// pending: an exit with no open row
	if res, err := st.Position().ApplyNT8Exit(store.NT8ExitReceipt{ID: "pend-1", Account: "Sim101", Symbol: "MNQ", Side: "LONG",
		SignalID: "sig-none", TraderID: "tr-n", Reason: "sl", Quantity: 1, Price: 25000, PointValue: 2, ExitMs: sessionBase.UnixMilli()}); err != nil || !res.Pending {
		t.Fatalf("expected pending: %+v %v", res, err)
	}
	row := openArmed(t, st, "tr-n", "sig-n", "LONG", 1, 25000, sessionBase)
	exitFill(t, st, "tr-n", "sig-n", "LONG", "tp", 1, 25010, sessionBase.Add(time.Minute))
	// replay of the same receipt
	if res, err := st.Position().ApplyNT8Exit(store.NT8ExitReceipt{ID: fmt.Sprintf("rcpt-%s-%s-%v-%d", "sig-n", "tp", 1.0, sessionBase.Add(time.Minute).UnixMilli()),
		Account: "Sim101", Symbol: "MNQ", Side: "LONG", SignalID: "sig-n", TraderID: "tr-n", ExchangeType: "ninjatrader", Reason: "tp",
		Quantity: 1, Price: 25010, PointValue: 2, ExitMs: sessionBase.Add(time.Minute).UnixMilli(), ReceivedMs: sessionBase.Add(time.Minute).UnixMilli()}); err != nil || res.Applied {
		t.Fatalf("replay must be a no-op: %+v %v", res, err)
	}
	if closed, _ := st.Position().ClosePosition(row.ID, 25000, "reconcile_priced", 0, 0, "sync"); closed {
		t.Fatal("guarded close re-closed a CLOSED row")
	}
	flush(t, n)
	if got := f.got(); len(got) != 2 {
		t.Fatalf("want exactly open + close (2), got %d: %q", len(got), got)
	}
}

// ── boot line ──────────────────────────────────────────────────────────────

func TestTradeAlertBootLineReadsTheSwitches(t *testing.T) {
	st := newStore(t)
	addTrader(t, st, "tr-1", "hoang")
	addTrader(t, st, "tr-2", "12345")
	if err := st.TradeAlertSettings().Set("tr-2", false); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvVar, "")
	line := BootLine(st)
	mustContain(t, line, "trade_alerts=on", "hoang=on", "12345=off", fmt.Sprintf("<=%d/hour", PerHourDefault))
	t.Setenv(EnvVar, "off")
	mustContain(t, BootLine(st), "trade_alerts=off (TRADE_ALERTS=off)")
	t.Logf("boot line: %s", line)
}
