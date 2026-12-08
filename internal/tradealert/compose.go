package tradealert

import (
	"fmt"
	"math"
	"strings"
	"time"

	"vl/kernel"
	"vl/store"
)

// Compose renders the owner's message for one committed fill change. It reads
// (never writes) the row's trader name, setup, stop / target and the trader's
// session-day total. Every value it cannot read is said as n/a — never a
// fabricated 0.
//
// P&L is pnl_corrected — the column the dashboard's history, the DAY line and
// the nightly report read. A NULL there is UNVERIFIED and is said so (with the
// writer's raw estimate labelled as such), never shown as the trade's P&L.
func Compose(st *store.Store, ev store.PositionEvent, row *store.TraderPosition, prevQty float64, hadPrev bool) string {
	if row == nil {
		return ""
	}
	at := time.UnixMilli(ev.AtMs)
	if ev.AtMs <= 0 {
		at = time.Now()
	}
	who := traderName(st, row.TraderID)
	side := strings.ToUpper(strings.TrimSpace(row.Side))
	sym := strings.TrimSpace(row.Symbol)
	acct := strings.TrimSpace(row.Account)
	if acct == "" {
		acct = "account n/a"
	}
	tail := " · " + acct + " · " + kernel.ClockCT(at)
	manual := ""
	if strings.EqualFold(strings.TrimSpace(row.Origin), "manual") {
		manual = " (manual position — not in the bot's totals)"
	}

	switch ev.Kind {
	case store.PositionOpened:
		px := ev.Price
		if px <= 0 {
			px = row.EntryPrice
		}
		qty := ev.Qty
		if qty <= 0 {
			qty = row.Quantity
		}
		stop, target, levelsFrom := levels(st, row)
		line := fmt.Sprintf("🟢 IN · %s %s %s %s @ %s · stop %s · target %s · setup %s%s",
			who, side, qtyText(qty), sym, price(px), stop, target, setupName(st, row), tail)
		second := levelsFrom
		if src := adoptedNote(row); src != "" {
			if second != "" {
				second += " · "
			}
			second += src
		}
		if second != "" || manual != "" {
			line += "\n" + strings.TrimPrefix(second+manual, " ")
		}
		return line

	case store.PositionAdded:
		after := ev.QtyAfter
		if after <= 0 {
			after = row.Quantity
		}
		add := ev.Qty
		if add <= 0 && hadPrev && after > prevQty {
			add = after - prevQty
		}
		var what string
		switch {
		case add > 0 && !ev.AvgPrice && ev.Price > 0:
			what = fmt.Sprintf("+%s @ %s → now %s, avg entry %s", qtyText(add), price(ev.Price), qtyText(after), price(row.EntryPrice))
		case add > 0:
			what = fmt.Sprintf("+%s → now %s, avg entry %s", qtyText(add), qtyText(after), price(row.EntryPrice))
		default:
			what = fmt.Sprintf("now %s, avg entry %s (contracts added: n/a)", qtyText(after), price(row.EntryPrice))
		}
		return fmt.Sprintf("➕ ADDED · %s %s %s %s%s%s", who, side, sym, what, tail, manual)

	case store.PositionReduced:
		cause := store.ExitCauseFromBroker(ev.BrokerReason)
		if c := strings.TrimSpace(ev.Cause); c != "" {
			cause = c // P1-B: the bot's own exit, not the broker's "tp"/"manual"
		}
		reason := reasonText(cause, ev.BrokerReason)
		total := row.EntryQuantity
		if total <= 0 {
			total = row.Quantity
		}
		leg := "leg P&L n/a"
		if ev.LegPnL != nil {
			leg = "leg " + money(*ev.LegPnL)
		}
		left := ev.QtyAfter
		if left < 0 {
			left = row.Quantity
		}
		return fmt.Sprintf("➖ PART OUT · %s %s %s of %s %s @ %s · %s · %s · %s still open%s%s",
			who, side, qtyText(ev.Qty), qtyNum(total), sym, price(ev.Price), reason, leg, qtyText(left), tail, manual)

	case store.PositionClosed:
		px := ev.Price
		if px <= 0 {
			px = row.ExitPrice
		}
		reason := reasonText(row.CloseReason, ev.BrokerReason)
		total := row.EntryQuantity
		if total <= 0 {
			total = row.Quantity
		}
		qtyPart := qtyText(total)
		if ev.Qty > 0 && ev.Qty < total {
			qtyPart = fmt.Sprintf("last %s of %s", qtyText(ev.Qty), qtyNum(total))
		}
		exitPx := "exit n/a"
		if px > 0 {
			exitPx = "@ " + price(px)
		}
		line := fmt.Sprintf("🔴 OUT · %s %s %s %s %s · %s · %s%s",
			who, side, qtyPart, sym, exitPx, reason, tradePnL(row), tail)
		return line + "\n" + dayLine(st, row, at) + manual
	}
	return ""
}

// tradePnL is the row's P&L as the dashboard shows it: pnl_corrected.
func tradePnL(row *store.TraderPosition) string {
	if store.UnknownPnLReason(row.CloseReason) {
		return "P&L unknown (no exit price captured)"
	}
	if v, ok := row.CorrectedPnL(); ok {
		return "P&L " + money(v)
	}
	if row.RealizedPnL != 0 {
		return fmt.Sprintf("P&L not verified yet (pnl_corrected empty; raw estimate %s)", money(row.RealizedPnL))
	}
	return "P&L not verified yet (pnl_corrected empty)"
}

// dayLine is the trader's CME session-day total (from 17:00 CT), the same read
// as the dashboard DAY line and the nightly report: bot rows, pnl_corrected
// only, unverified rows counted and excluded.
func dayLine(st *store.Store, row *store.TraderPosition, at time.Time) string {
	if st == nil {
		return "Today: n/a"
	}
	day, err := st.Position().BotRealizedPnL(row.TraderID, kernel.CMESessionDayStart(at).UnixMilli())
	if err != nil {
		return "Today: n/a (" + err.Error() + ")"
	}
	n := day.Resolved + day.Unresolved
	out := fmt.Sprintf("Today (CME day from 17:00 CT): %s on %d trade(s)", money(day.Total), n)
	if day.Unresolved > 0 {
		out += fmt.Sprintf(", %d not verified and left out of the total", day.Unresolved)
	}
	return out
}

func traderName(st *store.Store, id string) string {
	if st != nil {
		if t, err := st.Trader().GetByID(id); err == nil && t != nil && strings.TrimSpace(t.Name) != "" {
			return strings.TrimSpace(t.Name)
		}
	}
	return "trader " + shortID(id)
}

// setupName names the setup: the arm's condition (ISB / PHL / PLH / BOX ...)
// when the entry came from an arm, else the scenario's prefix, else n/a.
func setupName(st *store.Store, row *store.TraderPosition) string {
	if st != nil && row.EntryOrderID != "" {
		if a, err := st.ArmedOrders().FindBySignal(row.TraderID, row.EntryOrderID); err == nil && a != nil {
			if c := strings.TrimSpace(a.Condition); c != "" {
				return c
			}
			if c := strings.TrimSpace(a.EntryClass); c != "" {
				return c
			}
		}
	}
	s := strings.TrimSpace(row.CitedScenarioID)
	if s == "" {
		return "n/a"
	}
	if i := strings.IndexByte(s, '-'); i > 0 {
		s = s[:i]
	}
	if len(s) > 16 {
		s = s[:16]
	}
	return s
}

// levels returns the stop and target: the BROKER's accepted values first
// (accepted_risk), then the arm's ledger values, then the excursion row's.
// The note says which source when it is not the broker.
func levels(st *store.Store, row *store.TraderPosition) (stop, target, note string) {
	stop, target = "n/a", "n/a"
	if st == nil {
		return
	}
	if row.EntryOrderID != "" {
		if rows, err := st.AcceptedRisk().ForSignal(row.EntryOrderID); err == nil {
			for i := range rows {
				if rows[i].AcceptedStopPx != nil {
					stop = price(*rows[i].AcceptedStopPx)
					if rows[i].AcceptedTargetPx != nil {
						target = price(*rows[i].AcceptedTargetPx)
					}
					return stop, target, ""
				}
			}
		}
		if a, err := st.ArmedOrders().FindBySignal(row.TraderID, row.EntryOrderID); err == nil && a != nil && (a.StopPx > 0 || a.TargetPx > 0) {
			if a.StopPx > 0 {
				stop = price(a.StopPx)
			}
			if a.TargetPx > 0 {
				target = price(a.TargetPx)
			}
			return stop, target, "stop/target from the bot's order ledger (the broker's accepted values were not in yet)"
		}
	}
	if x, err := st.TradeExcursions().GetByPosition(row.ID); err == nil && x != nil && (x.StopPxInitial > 0 || x.TargetPx > 0) {
		if x.StopPxInitial > 0 {
			stop = price(x.StopPxInitial)
		}
		if x.TargetPx > 0 {
			target = price(x.TargetPx)
		}
		return stop, target, "stop/target from the bot's entry record"
	}
	return stop, target, ""
}

func adoptedNote(row *store.TraderPosition) string {
	switch strings.TrimSpace(row.Source) {
	case "reconcile":
		// The ONE writer of Source="reconcile" (trader/ninjatrader/reconcile.go,
		// untracked positions) materializes the row when NT8 holds a position
		// and the account-scoped AND the trader-scoped open-row lookups both
		// found no row — it never looks at orders, so the message says what was
		// checked: no open row.
		return "adopted from NT8 by the reconcile (NT8 held it and the bot had no open row for it)"
	case "snapshot":
		return "adopted from the broker's position list at start"
	}
	return ""
}

// reasonText puts the stored close reason in plain words; the broker's own
// word is added when it says more.
func reasonText(stored, broker string) string {
	var w string
	switch stored {
	case store.CloseReasonStop:
		w = "stop"
	case store.CloseReasonTarget:
		w = "target"
	case store.CloseReasonManual:
		w = "manual / flatten"
	case store.CloseReasonBotExit:
		w = "bot exit at market (the exit rules closed it)"
	case store.CloseReasonSync:
		w = "closed (the broker named no cause)"
	case store.CloseReasonReconcileFlat:
		w = "reconcile: NT8 flat, exit not captured"
	case store.CloseReasonUnresolved:
		w = "unresolved: no exit captured"
	case "":
		w = "reason n/a"
	default:
		w = stored
	}
	b := strings.ToLower(strings.TrimSpace(broker))
	if b != "" && b != "sl" && b != "tp" && b != "stop" && b != "target" && b != "manual" && stored == store.CloseReasonSync {
		w += " (NT8: " + b + ")"
	}
	return w
}

func qtyNum(q float64) string {
	if q == math.Trunc(q) {
		return fmt.Sprintf("%.0f", q)
	}
	return fmt.Sprintf("%.4g", q)
}

func qtyText(q float64) string { return qtyNum(q) }

func price(p float64) string {
	if p <= 0 || math.IsNaN(p) || math.IsInf(p, 0) {
		return "n/a"
	}
	return fmt.Sprintf("%.2f", p)
}

func money(v float64) string {
	v = math.Round(v*100) / 100
	if v < 0 {
		return fmt.Sprintf("-$%.2f", -v)
	}
	return fmt.Sprintf("+$%.2f", v)
}
