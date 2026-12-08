// Position events (trade alerts, owner order 2026-11-28) — the one place a
// trader_positions FILL change is announced to an observer.
//
// WHY HERE. A position row is written by eight different methods from five
// callers (the AI fill poll, the armed/mentor fill handler, the NT8 exit
// receipts, the NT8 reconcile, the crypto position builder). Hooking each caller
// would miss the next one; hooking the store write means every fill that reaches
// trader_positions is announced and nothing else is: an ORDER (armed_orders,
// trader_orders, a placement receipt) never writes this table, so it can never
// produce a trade message.
//
// CONTRACT, each pinned by internal/tradealert tests:
//   - emitted only AFTER the write committed (an error, a guarded no-op such as
//     ClosePosition on a row close-sync already closed, or a pending NT8 receipt
//     emits nothing);
//   - the sink is called synchronously but must not block (the production sink
//     is a non-blocking enqueue); a PANIC in the sink is recovered here and
//     logged, so it can never reach the caller's order / close path;
//   - no sink installed (the default, every test that does not install one, a
//     friend instance) = a no-op;
//   - the event carries only what the writer knew at the write; the observer
//     reads the rest (names, stop/target, the day's total) off the trading path.
package store

import (
	"sync/atomic"
	"time"

	"vl/logger"
)

// PositionEventKind is what happened to the position's size.
type PositionEventKind string

const (
	// PositionOpened — a new OPEN row (a first fill, or a position adopted
	// from the broker by reconcile / snapshot: Source says which).
	PositionOpened PositionEventKind = "open"
	// PositionAdded — an OPEN row grew (a scale-in / a later part of a fill).
	PositionAdded PositionEventKind = "add"
	// PositionReduced — an OPEN row shrank and stays OPEN (a partial exit).
	PositionReduced PositionEventKind = "partial"
	// PositionClosed — the row went CLOSED.
	PositionClosed PositionEventKind = "close"
)

// PositionEvent is one committed fill change of a trader_positions row.
type PositionEvent struct {
	Kind       PositionEventKind
	PositionID int64
	TraderID   string // "" when the writer did not have it (the observer reads the row)
	// Qty is the contracts this change moved (the fill), 0 = the writer did not
	// know it (SetPositionQuantityAndPrice knows only the new cumulative size).
	Qty float64
	// Price is this fill's price; for an add written from a cumulative broker
	// frame it is the new AVERAGE entry (AvgPrice=true). 0 = unknown.
	Price    float64
	AvgPrice bool
	// QtyAfter is the row's open size after the change (0 on a close), -1 =
	// unknown.
	QtyAfter float64
	// LegPnL is the P&L of THIS exit leg as the writer computed it (NT8 exit
	// receipts, the position builder); nil = not computed by the writer.
	LegPnL *float64
	// BrokerReason is the broker's own word for an exit ("sl", "tp", "exit"),
	// "" when the writer had none.
	BrokerReason string
	// Cause (P1-B, audit 2026-12-07) is the stored cause the writer knew
	// beyond the broker's word (store.CloseReasonBotExit for the bot's own
	// exit); "" = read the cause from BrokerReason.
	Cause string
	// Settled: the writer committed every column the observer reads —
	// pnl_corrected included — in the SAME transaction as this change, so the
	// message may be composed at once. Only ApplyNT8Exit sets it. Every other
	// close / partial close (the legacy close path stamps pnl_corrected a few
	// statements AFTER ClosePositionFully; the reconcile closes) is composed
	// after the observer's compose delay, re-reading the row then.
	Settled bool
	// Writer names the store method that wrote it (logs and tests only).
	Writer string
	// AtMs is the FILL's time when the writer knows it: Create /
	// CreateOpenPosition the entry time, ClosePositionFully the exit time it
	// is handed, ApplyNT8Exit the receipt's exit time. 0 = the writer does not
	// know it (ReducePositionQuantity, ClosePosition, ClosePositionUnresolved,
	// UpdatePositionQuantityAndPrice, SetPositionQuantityAndPrice) and emit
	// stamps the WALL time of the commit — the message then shows when the
	// row was written, which for those writers is within the fill's poll /
	// reconcile pass, not the broker's fill time.
	AtMs int64
}

// SetEventSink installs the observer of this PositionStore's fill changes and
// returns the restore. nil uninstalls. One sink per store; main.go installs
// the trade-alert notifier on the owner's box.
func (s *PositionStore) SetEventSink(fn func(PositionEvent)) (restore func()) {
	if s == nil {
		return func() {}
	}
	var prev *func(PositionEvent)
	if fn == nil {
		prev = s.sink.Swap(nil)
	} else {
		prev = s.sink.Swap(&fn)
	}
	return func() { s.sink.Store(prev) }
}

// emit hands one committed change to the sink. Never panics, never blocks
// beyond what the sink does (the production sink is a non-blocking enqueue).
func (s *PositionStore) emit(ev PositionEvent) {
	if s == nil {
		return
	}
	p := s.sink.Load()
	if p == nil || *p == nil {
		return
	}
	if ev.AtMs == 0 {
		ev.AtMs = time.Now().UnixMilli()
	}
	defer func() {
		if r := recover(); r != nil {
			logger.Errorf("📨 trade alert: position event sink panicked on %s pos=%d (%s): %v — ignored, the position write stands", ev.Kind, ev.PositionID, ev.Writer, r)
		}
	}()
	(*p)(ev)
}

// positionSink is the atomic holder type (kept here so position.go's struct
// stays one line).
type positionSink = atomic.Pointer[func(PositionEvent)]

func pnlPtr(v float64) *float64 { return &v }

// ByID reads one position row by its id (nil, nil when absent). The trade-alert
// observer uses it to compose a message off the trading path.
func (s *PositionStore) ByID(id int64) (*TraderPosition, error) {
	if s == nil || s.db == nil || id == 0 {
		return nil, nil
	}
	var pos TraderPosition
	err := s.db.Where("id = ?", id).Limit(1).Find(&pos).Error
	if err != nil {
		return nil, err
	}
	if pos.ID == 0 {
		return nil, nil
	}
	return &pos, nil
}
