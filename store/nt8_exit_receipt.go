// W117 F3 (a982cc74 + c20d0a82 store half, re-derived on today's code) —
// durable NT8 exit receipts. A valid completed position_close frame may beat
// the row update that carries the later cumulative entry (the row's residual
// is still the pre-entry value). Applying it would discard broker evidence or
// invent holdings; refusing it as an error loses the exit forever. The receipt
// is RETAINED as PENDING and retried once the row catches up — never dropped.

package store

import (
	"errors"
	"fmt"
	"math"
	"strings"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// NT8ExitReceipt preserves the complete exit evidence, including when the entry
// row has not arrived yet. Receipt identity is supplied by the wire adapter.
type NT8ExitReceipt struct {
	ID           string `gorm:"primaryKey"`
	Account      string `gorm:"index:idx_nt8_exit_pending,priority:1"`
	Symbol       string
	Side         string
	SignalID     string
	TraderID     string
	ExchangeID   string
	ExchangeType string
	Reason       string
	Quantity     float64
	Price        float64
	PointValue   float64
	Fee          float64
	ExitMs       int64
	ReceivedMs   int64
	PositionID   int64
	Applied      bool `gorm:"index:idx_nt8_exit_pending,priority:2"`
	// Cause (P1-B, audit 2026-12-07) is the STORED close cause when the wire
	// adapter knows more than the broker's word — today only
	// CloseReasonBotExit, for an exit the bot itself sent. "" = the broker's
	// word decides (ExitCauseFromBroker(Reason)). Not persisted and not part
	// of the receipt identity: a parked receipt retried later falls back to
	// the broker's word, never to a guess.
	Cause string `gorm:"-"`
}

// storedCause is the close_reason this receipt stamps on a closing row.
func (in NT8ExitReceipt) storedCause() string {
	if c := strings.TrimSpace(in.Cause); c != "" {
		return c
	}
	return ExitCauseFromBroker(in.Reason)
}

func (NT8ExitReceipt) TableName() string { return "nt8_exit_receipts" }

type NT8ExitResult struct {
	Applied, Pending, Closed bool
	Position                 TraderPosition
	Quantity, RealizedPnL    float64
}

// pendingPersistBusyTimeoutMs is the busy wait for the receipt-persist small
// write: the full live busy_timeout, independent of the retry-loop test seam.
const pendingPersistBusyTimeoutMs = 5000

// ApplyNT8Exit atomically records one actual execution, reduces its exact owned
// row and records the fill. It never turns missing/excess quantity into a
// close: when the row is incomplete (residual below the exit quantity) the
// receipt is retained as PENDING and retried later.
func (s *PositionStore) ApplyNT8Exit(in NT8ExitReceipt) (out NT8ExitResult, err error) {
	finitePositive := func(v float64) bool { return v > 0 && !math.IsNaN(v) && !math.IsInf(v, 0) }
	if in.ID == "" || in.Account == "" || in.Symbol == "" || in.SignalID == "" || (in.Side != "LONG" && in.Side != "SHORT") ||
		!finitePositive(in.Quantity) || math.Trunc(in.Quantity) != in.Quantity || !finitePositive(in.Price) || !finitePositive(in.PointValue) || in.ExitMs <= 0 || math.IsNaN(in.Fee) || math.IsInf(in.Fee, 0) || in.Fee < 0 {
		return out, fmt.Errorf("invalid NT8 exit evidence: identity, account, side, integral quantity, price, point value and time required")
	}
	// W117 a3 — the transaction takes SQLite's write lock UP FRONT (BEGIN
	// IMMEDIATE on a dedicated connection). A deferred tx reads first and
	// BUSYs at the read→write upgrade when another connection holds the lock
	// (busy_timeout cannot help there), which lost a live close (row 618,
	// 2026-09-25 08:55 CT). On other backends this is the plain GORM tx.
	err = s.immediateOrPlainTx(func(tx *gorm.DB) error {
		receipt := in
		var existing NT8ExitReceipt
		e := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ?", in.ID).First(&existing).Error
		if e == nil {
			if existing.Account != in.Account || existing.Symbol != in.Symbol || existing.Side != in.Side || existing.SignalID != in.SignalID || existing.Quantity != in.Quantity || existing.Price != in.Price || existing.Fee != in.Fee || existing.TraderID != in.TraderID || existing.PointValue != in.PointValue || existing.ExchangeID != in.ExchangeID || existing.ExchangeType != in.ExchangeType || existing.Reason != in.Reason {
				return fmt.Errorf("conflicting payload for NT8 exit receipt %s", in.ID)
			}
			if existing.Applied {
				return nil
			}
			receipt = existing
		} else if !errors.Is(e, gorm.ErrRecordNotFound) {
			return e
		} else if e = tx.Create(&receipt).Error; e != nil {
			return e
		}
		in = receipt // retries retain the original evidence timestamp
		q := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("account = ? AND symbol = ? AND UPPER(side) = ? AND status = ?", in.Account, in.Symbol, in.Side, "OPEN")
		if in.TraderID != "" {
			q = q.Where("trader_id = ?", in.TraderID)
		}
		var rows []TraderPosition
		if e = q.Limit(2).Find(&rows).Error; e != nil {
			return e
		}
		if len(rows) == 0 {
			out.Pending = true
			return nil
		}
		if len(rows) != 1 {
			return fmt.Errorf("ambiguous NT8 exit ownership for account %s %s %s", in.Account, in.Symbol, in.Side)
		}
		row := rows[0]
		exactBracketEntry := (strings.EqualFold(in.Reason, "sl") || strings.EqualFold(in.Reason, "tp")) && row.EntryOrderID != "" && row.EntryOrderID == in.SignalID
		if row.EntryTime > receipt.ExitMs && !exactBracketEntry {
			out.Pending = true
			return nil
		} // never consume against a later position
		if (strings.EqualFold(in.Reason, "sl") || strings.EqualFold(in.Reason, "tp")) && row.EntryOrderID != "" && row.EntryOrderID != in.SignalID {
			return fmt.Errorf("NT8 exit entry lineage mismatch")
		}
		if !finitePositive(row.Quantity) || math.Trunc(row.Quantity) != row.Quantity || !finitePositive(row.EntryPrice) {
			return fmt.Errorf("NT8 exit quantity %.0f exceeds or cannot resolve owned residual %.8g", in.Quantity, row.Quantity)
		}
		if in.Quantity > row.Quantity {
			// A valid completed exit may beat later cumulative entry updates.
			// Retain the original receipt for retry; never invent extra holdings
			// or discard broker evidence because the current row is incomplete.
			out.Pending = true
			return nil
		}
		entryQty := row.EntryQuantity
		if entryQty <= 0 {
			entryQty = row.Quantity
		} // established legacy row size, not a fabricated wire quantity
		if !finitePositive(entryQty) || math.Trunc(entryQty) != entryQty || entryQty < row.Quantity {
			return fmt.Errorf("invalid NT8 entry/residual quantity")
		}
		closedBefore := entryQty - row.Quantity
		avgExit := (row.ExitPrice*closedBefore + in.Price*in.Quantity) / (closedBefore + in.Quantity)
		pnl := (in.Price - row.EntryPrice) * in.Quantity * in.PointValue
		if in.Side == "SHORT" {
			pnl = -pnl
		}
		residual := row.Quantity - in.Quantity // integer futures contracts; no fractional rounding
		totalPnL := row.RealizedPnL + pnl
		// P2-D (live audit 2026-12-07): the row's P&L is formed from the
		// RECEIPTS — the entry fill and every exit receipt of this row — not
		// from the per-leg sum, which trusts whatever entry the row held when
		// each leg landed (a reconcile rewrote it between legs on 17 rows).
		// When the receipts do not cover every exited contract the leg sum
		// stands and the note says so.
		receiptNote := "leg sum: not every exited contract has a receipt"
		if rt, note, ok := receiptTruthPnL(tx, row, in, closedBefore+in.Quantity, row.Quantity-in.Quantity == 0); ok {
			totalPnL, receiptNote = rt, note
		} else if note != "" {
			receiptNote = "leg sum: " + note
		}
		updates := map[string]any{"quantity": residual, "entry_quantity": entryQty, "exit_price": avgExit, "realized_pnl": totalPnL, "fee": row.Fee + in.Fee, "updated_at": in.ExitMs}
		closed := residual == 0
		if closed {
			// Existing history convention: CLOSED.Quantity is original size; OPEN.Quantity is residual.
			updates["quantity"] = entryQty
			updates["status"] = "CLOSED"
			updates["exit_order_id"] = in.SignalID
			updates["exit_time"] = in.ExitMs
			updates["close_reason"] = in.storedCause()
			updates["pnl_corrected"] = totalPnL
			updates["pnl_correction_note"] = "NT8 execution receipts: " + receiptNote
		} else {
			// m232: a PARTIAL leg exit keeps the row OPEN (residual qty) but the
			// realized leg P&L must be visible, not NULL. Stamp pnl_corrected with
			// the partial so the row is RESOLVED for the booked leg and the
			// dashboard/history can show it labelled "partial" (the full P&L is
			// corrected again on the final close). pnl_corrected on an OPEN row
			// means "the realized partial so far", never the open P&L.
			updates["pnl_corrected"] = totalPnL
			updates["pnl_correction_note"] = "partial: NT8 execution receipts — realized P&L so far (row OPEN, runner residual); " + receiptNote
		}
		res := tx.Model(&TraderPosition{}).Where("id = ? AND account = ? AND status = ? AND quantity = ? AND entry_quantity = ?", row.ID, in.Account, "OPEN", row.Quantity, row.EntryQuantity).Updates(updates)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected != 1 {
			return fmt.Errorf("NT8 position changed during exit application")
		}
		fillSide := "SELL"
		if in.Side == "SHORT" {
			fillSide = "BUY"
		}
		fill := TraderFill{TraderID: row.TraderID, ExchangeID: in.ExchangeID, ExchangeType: in.ExchangeType, ExchangeOrderID: in.SignalID, ExchangeTradeID: in.ID, Symbol: in.Symbol, Side: fillSide, Price: in.Price, Quantity: in.Quantity, QuoteQuantity: in.Price * in.Quantity, Commission: in.Fee, CommissionAsset: "USD", RealizedPnL: pnl, CreatedAt: in.ExitMs}
		if e = tx.Create(&fill).Error; e != nil {
			return e
		}
		if e = tx.Model(&NT8ExitReceipt{}).Where("id = ? AND applied = ?", in.ID, false).Updates(map[string]any{"applied": true, "position_id": row.ID}).Error; e != nil {
			return e
		}
		if e = tx.First(&row, row.ID).Error; e != nil {
			return e
		}
		out = NT8ExitResult{Applied: true, Closed: closed, Position: row, Quantity: in.Quantity, RealizedPnL: pnl}
		return nil
	})
	// Trade alerts (2026-11-28): announced only once the transaction COMMITTED
	// and the receipt was applied — a pending, refused, replayed or rolled-back
	// receipt is not a fill change of the row.
	if err == nil && out.Applied {
		kind, after := PositionReduced, out.Position.Quantity
		if out.Closed {
			kind, after = PositionClosed, 0
		}
		s.emit(PositionEvent{Kind: kind, PositionID: out.Position.ID, TraderID: out.Position.TraderID,
			Qty: out.Quantity, Price: in.Price, QtyAfter: after, LegPnL: pnlPtr(out.RealizedPnL),
			BrokerReason: in.Reason, Cause: strings.TrimSpace(in.Cause), Writer: "ApplyNT8Exit", AtMs: in.ExitMs,
			// the transaction above reduced / closed the row AND stamped
			// pnl_corrected on a close: nothing left to wait for.
			Settled: true})
	}
	return out, err
}

// receiptTruthPnL is the row's realized P&L formed from its RECEIPTS (P2-D,
// live audit 2026-12-07) — the same arithmetic as NinjaTrader's executions:
//
//	(Σ exit price × contracts − entry average × Σ contracts) × point value,
//	negated for a SHORT,
//
// over every APPLIED exit receipt of this row plus the one being applied now.
// The entry average is the entry FILL receipt: the armed ledger's cumulative
// fill (fill_price at fill_quantity — the broker's AverageFillPrice over the
// whole entry) when exactly one ledger row carries this row's entry signal and
// its fill covers the whole entry; otherwise the row's own entry average (an
// AI entry has no ledger row; the entry path stamps the broker's average and
// reconcile anchors it only before any exit).
//
// ok is false — the caller keeps the per-leg sum — when the receipts do not
// account for exactly `exited` contracts (a leg booked by a non-receipt path)
// or any receipt is not usable; note then says WHICH count disagreed (review
// 2026-12-08: the old note said "no receipt" when every contract had one).
//
// closing (review P2, 2026-12-08): on the receipt that closes the row, an entry
// that GREW after a partial exit (growMaterializedEntry resets entry_quantity
// to the residual, so `exited` undercounts) is still covered when Σ receipts
// equals the armed ledger's whole cumulative entry fill — then that fill's
// average is the cost basis of every exited contract. Rounded to the cent.
func receiptTruthPnL(tx *gorm.DB, row TraderPosition, in NT8ExitReceipt, exited float64, closing bool) (pnl float64, note string, ok bool) {
	var prior []NT8ExitReceipt
	if err := tx.Where("position_id = ? AND applied = ? AND id <> ?", row.ID, true, in.ID).Find(&prior).Error; err != nil {
		return 0, "", false
	}
	qty, notional := in.Quantity, in.Price*in.Quantity
	for _, r := range prior {
		if r.Quantity <= 0 || r.Price <= 0 || r.PointValue != in.PointValue {
			return 0, fmt.Sprintf("receipt %s is not usable (qty %.0f, price %.2f, point value %.2f vs %.2f)", r.ID, r.Quantity, r.Price, r.PointValue, in.PointValue), false
		}
		qty += r.Quantity
		notional += r.Price * r.Quantity
	}
	// The armed ledger's entry fill (one row carrying this entry's signal).
	var arm *ArmedOrderDB
	if row.EntryOrderID != "" && tx.Migrator().HasTable(&ArmedOrderDB{}) {
		var arms []ArmedOrderDB
		q := tx.Select("id", "fill_price", "fill_quantity").Where("signal_id = ?", row.EntryOrderID)
		if row.TraderID != "" {
			q = q.Where("trader_id = ?", row.TraderID)
		}
		if err := q.Limit(2).Find(&arms).Error; err == nil && len(arms) == 1 && arms[0].FillPrice > 0 {
			arm = &arms[0]
		}
	}
	entry, src := row.EntryPrice, "the row's entry average"
	switch {
	case qty == exited:
		entryQty := row.EntryQuantity
		if entryQty <= 0 {
			entryQty = row.Quantity
		}
		if arm != nil && float64(arm.FillQuantity) == entryQty {
			entry, src = arm.FillPrice, "the entry fill"
		}
	case closing && arm != nil && float64(arm.FillQuantity) == qty:
		entry, src = arm.FillPrice, "the whole entry fill (it grew after a partial exit)"
	default:
		why := fmt.Sprintf("receipts cover %.0f contracts, %.0f exited on this row", qty, exited)
		if arm != nil {
			why += fmt.Sprintf(", armed ledger fill_quantity %d", arm.FillQuantity)
		}
		return 0, why, false
	}
	if entry <= 0 || math.IsNaN(entry) || math.IsInf(entry, 0) {
		return 0, "", false
	}
	pnl = (notional - entry*qty) * in.PointValue
	if in.Side == "SHORT" {
		pnl = -pnl
	}
	pnl = math.Round(pnl*100) / 100
	note = fmt.Sprintf("(Σ exit receipts − %s %.4f) × %.0f contracts × futures point value", src, entry, qty)
	return pnl, note, true
}

// SavePendingExit persists the receipt row in its OWN small write — outside the
// multi-statement ApplyNT8Exit transaction — for the case where ApplyNT8Exit
// exhausted its bounded busy retries. RetryPendingNT8Exits later re-applies it.
// Idempotent: an existing receipt row (any state) is kept, never overwritten.
//
// W117 a3 — the write runs on a dedicated connection with the FULL busy wait
// (not the retry loop's budget): the park is the final net, so this single
// INSERT is allowed to block up to busy_timeout for the holder to release — a
// pooled connection would carry busy_timeout=0 (store/gorm.go's PRAGMA reaches
// only one of the four) and could lose the receipt to the SAME contention.
func (s *PositionStore) SavePendingExit(in NT8ExitReceipt) error {
	if in.ID == "" {
		return fmt.Errorf("NT8 exit receipt identity required")
	}
	return withImmediateWriteTxBusy(s.db, pendingPersistBusyTimeoutMs, func(tx *gorm.DB) error {
		return tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&in).Error
	})
}

func (s *PositionStore) PendingNT8Exits(account string) ([]NT8ExitReceipt, error) {
	rows := []NT8ExitReceipt{}
	if account == "" {
		return rows, nil
	}
	err := s.db.Where("account = ? AND applied = ?", account, false).Order("exit_ms ASC, id ASC").Find(&rows).Error
	return rows, err
}

// LatestNT8ExitReceiptMs restores the account snapshot fence after restart.
func (s *PositionStore) LatestNT8ExitReceiptMs(account string) (int64, error) {
	var latest int64
	err := s.db.Model(&NT8ExitReceipt{}).Where("account = ?", account).Select("COALESCE(MAX(received_ms), 0)").Scan(&latest).Error
	return latest, err
}

// AppliedExitReceiptCount is the number of APPLIED NT8 exit receipts attributed
// to a position row (P2-D review: exit evidence growMaterializedEntry cannot
// reset). A read error counts as 1 — the caller then does NOT overwrite the
// entry (fail closed).
func (s *PositionStore) AppliedExitReceiptCount(positionID int64) int64 {
	var n int64
	if positionID <= 0 {
		return 0
	}
	if !s.db.Migrator().HasTable(&NT8ExitReceipt{}) {
		return 0
	}
	if err := s.db.Model(&NT8ExitReceipt{}).Where("position_id = ? AND applied = ?", positionID, true).Count(&n).Error; err != nil {
		return 1
	}
	return n
}
