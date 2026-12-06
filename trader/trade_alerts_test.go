package trader

import (
	"strings"
	"sync"
	"testing"
	"time"

	"vl/internal/tradealert"
	ntwire "vl/provider/ninjatrader"
	"vl/store"
)

// Trade alerts (owner order 2026-11-28) at the PRODUCTION call site: the NT8
// order_update handler (onArmedOrderUpdate). An ORDER — placed, working,
// rejected — is not a fill and sends nothing; the FILL frame sends exactly one
// "IN" message, built from the row the handler wrote, with the arm's setup and
// stop / target. A send error never changes what the handler writes.

type taSink struct {
	mu   sync.Mutex
	msgs []string
	err  error
}

func (s *taSink) send(text string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return s.err
	}
	s.msgs = append(s.msgs, text)
	return nil
}

func (s *taSink) got() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.msgs...)
}

func wireTradeAlerts(t *testing.T, st *store.Store, sink *taSink) *tradealert.Notifier {
	t.Helper()
	n := tradealert.New(tradealert.Config{Store: st, Send: sink.send, Enabled: func() bool { return true }})
	restore := st.Position().SetEventSink(n.Enqueue)
	t.Cleanup(func() { restore(); n.Close() })
	return n
}

func TestTradeAlertOrderIsNotAFillOnlyTheFillMessages(t *testing.T) {
	at, st := resetTrader(t, store.StrategyConfig{})
	if err := st.Trader().Create(&store.Trader{ID: at.id, UserID: "default", Name: "hoang", AIModelID: "m", ExchangeID: "x", InitialBalance: 1000}); err != nil {
		t.Fatal(err)
	}
	sink := &taSink{}
	n := wireTradeAlerts(t, st, sink)
	ledger := st.ArmedOrders()
	if err := ledger.UpsertArm(&store.ArmedOrderDB{TraderID: at.id, PlanID: "2026-11-25:NY:" + at.id, Version: 1, Session: "NY",
		Scenario: "isb-1600-1", Side: "long", EntryPx: 25447, StopPx: 25403.75, TargetPx: 25520, State: store.StatePlacePending,
		SignalID: "sig-ord", Condition: "ISB"}); err != nil {
		t.Fatal(err)
	}
	// the order is ACCEPTED and WORKING at the broker — no fill
	at.onArmedOrderUpdate(ntwire.OrderUpdatePayload{SignalID: "sig-ord", OrderName: "sig-ord", State: "working", Symbol: "MNQ", Account: "Sim101"}, ledger)
	// a protective child order working — still no fill
	at.onArmedOrderUpdate(ntwire.OrderUpdatePayload{SignalID: "sig-ord", OrderName: "sig-ord-sl", State: "working", Symbol: "MNQ", Account: "Sim101"}, ledger)
	if !n.Flush(5 * time.Second) {
		t.Fatal("notifier did not drain")
	}
	if got := sink.got(); len(got) != 0 {
		t.Fatalf("an ORDER (no fill) produced a trade message: %q", got)
	}
	// the FILL
	at.onArmedOrderUpdate(ntwire.OrderUpdatePayload{SignalID: "sig-ord", State: "filled", FillPrice: 25447, Quantity: 1, Symbol: "MNQ", Account: "Sim101"}, ledger)
	if !n.Flush(10 * time.Second) {
		t.Fatal("notifier did not drain")
	}
	got := sink.got()
	if len(got) != 1 {
		t.Fatalf("the fill sent %d messages, want 1: %q", len(got), got)
	}
	for _, p := range []string{"IN", "hoang", "LONG", "1 MNQ", "@ 25447.00", "stop 25403.75", "target 25520.00", "setup ISB", "Sim101"} {
		if !strings.Contains(got[0], p) {
			t.Fatalf("fill message lacks %q:\n%s", p, got[0])
		}
	}
	t.Logf("production-path entry message:\n%s", got[0])
	// a rejected order afterwards is still not a fill
	at.onArmedOrderUpdate(ntwire.OrderUpdatePayload{SignalID: "sig-other", OrderName: "sig-other", State: "rejected", Reason: "price check", Symbol: "MNQ", Account: "Sim101"}, ledger)
	n.Flush(5 * time.Second)
	if got := sink.got(); len(got) != 1 {
		t.Fatalf("a rejected order produced a trade message: %q", got)
	}
}

// A failing sender does not change the row the fill handler writes.
func TestTradeAlertSendErrorLeavesTheFillHandlerWriteUnchanged(t *testing.T) {
	at, st := resetTrader(t, store.StrategyConfig{})
	sink := &taSink{err: errTradeAlertTest}
	n := wireTradeAlerts(t, st, sink)
	ledger := st.ArmedOrders()
	if err := ledger.UpsertArm(&store.ArmedOrderDB{TraderID: at.id, PlanID: "2026-11-25:NY:" + at.id, Version: 1, Session: "NY",
		Scenario: "S1", Side: "short", EntryPx: 25159, StopPx: 25170, TargetPx: 25100, State: store.StateWorking, SignalID: "sig-err"}); err != nil {
		t.Fatal(err)
	}
	at.onArmedOrderUpdate(ntwire.OrderUpdatePayload{SignalID: "sig-err", State: "filled", FillPrice: 25159, Quantity: 1, Symbol: "MNQ", Account: "Sim101"}, ledger)
	n.Flush(10 * time.Second)
	pos, err := st.Position().GetOpenPositionBySymbol(at.id, at.futuresSymbol(), "SHORT")
	if err != nil || pos == nil || pos.Quantity != 1 || pos.EntryPrice != 25159 || pos.Account != "Sim101" || pos.EntryOrderID != "sig-err" {
		t.Fatalf("fill handler write changed under a failing trade alert: %+v %v", pos, err)
	}
	if s := n.Stats(); s.Failed != 1 || s.Sent != 0 {
		t.Fatalf("failed send not counted: %+v", s)
	}
}

type tradeAlertTestErr struct{}

func (tradeAlertTestErr) Error() string { return "telegram 502 (test)" }

var errTradeAlertTest error = tradeAlertTestErr{}
