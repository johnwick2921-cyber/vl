-- P2-D (live audit 2026-12-07) — the 17 rows whose entry price reconcile
-- overwrote after a partial exit, with the values NinjaTrader's executions give.
--
-- READ-ONLY. It writes nothing. Run it against the live database read-only:
--
--   sqlite3 -readonly -header -column \
--     'file:/home/hoang/vl/data/data.db?mode=ro' < deploy/p2d-entry-truth-select.sql
--
-- How the correct figure is formed (the same arithmetic as NT8's Executions and
-- as store.receiptTruthPnL since the fix):
--   entry_fill   = armed_orders.fill_price — the broker's AverageFillPrice over
--                  the WHOLE entry (fill_quantity = entry_quantity), the entry
--                  receipt. trader_positions.entry_price on these rows holds NT8's
--                  FIFO average of the contracts left after the first leg.
--   exits        = every APPLIED nt8_exit_receipts row of the position.
--   pnl_receipts = (Σ exit price × qty − entry_fill × Σ qty) × point value,
--                  negated for SHORT; rounded to the cent.
--
-- Checked 2026-12-07 against NinjaTrader.sqlite Executions for all 17 rows
-- (e.g. 1923: in 1@26807.50 1@26807.50 3@26807.75, out 3@26790.50 1@26775.00
-- 1@26775.25 → +233.00; DB +233.40).
--
-- Columns: ok_to_fix = 1 when the receipts cover every contract, the ledger
-- fill covers the whole entry and exactly one ledger row carries the signal —
-- the same conditions deploy/p2d-entry-truth-backfill.sql requires.

WITH ex AS (
  SELECT position_id AS pid, SUM(quantity) AS q, SUM(price * quantity) AS pq,
         MAX(point_value) AS pv, MIN(point_value) AS pv_min, COUNT(*) AS legs
  FROM nt8_exit_receipts
  WHERE applied = 1 AND position_id > 0
  GROUP BY position_id
),
arm AS (
  SELECT signal_id, trader_id, MAX(fill_price) AS fill_price, MAX(fill_quantity) AS fill_quantity, COUNT(*) AS n
  FROM armed_orders
  WHERE signal_id <> ''
  GROUP BY signal_id, trader_id
),
fix AS (
  SELECT p.id, p.trader_id, p.account, p.side, p.entry_quantity, p.status,
         p.entry_price, a.fill_price AS entry_fill, ex.q AS exit_qty, ex.legs,
         p.realized_pnl, p.pnl_corrected, p.pnl_correction_note,
         ROUND(CASE WHEN p.side = 'LONG' THEN (ex.pq - a.fill_price * ex.q) * ex.pv
                    ELSE (a.fill_price * ex.q - ex.pq) * ex.pv END, 2) AS pnl_receipts,
         (p.status = 'CLOSED' AND ex.q = p.entry_quantity AND a.n = 1 AND a.fill_quantity = p.entry_quantity
          AND a.fill_price > 0 AND ex.pv = ex.pv_min) AS ok_to_fix
  FROM trader_positions p
  JOIN ex ON ex.pid = p.id
  LEFT JOIN arm a ON a.signal_id = p.entry_order_id AND a.trader_id = p.trader_id
  WHERE p.id IN (1922, 1923, 1928, 1929, 1992, 1993, 1994, 2004, 2005, 2012, 2013, 2024, 2025, 2030, 2031, 2038, 2039)
)
SELECT id, account, side, entry_quantity AS qty,
       ROUND(entry_price, 4) AS entry_now, ROUND(entry_fill, 4) AS entry_correct,
       exit_qty, legs,
       ROUND(realized_pnl, 2) AS realized_now, ROUND(pnl_corrected, 2) AS corrected_now,
       pnl_receipts AS corrected_correct,
       ROUND(pnl_corrected - pnl_receipts, 2) AS overstated_by,
       ok_to_fix
FROM fix
ORDER BY id;

-- Per account: what the 17 rows add to each trader's booked total today, and
-- what they should add.
WITH ex AS (
  SELECT position_id AS pid, SUM(quantity) AS q, SUM(price * quantity) AS pq, MAX(point_value) AS pv
  FROM nt8_exit_receipts WHERE applied = 1 AND position_id > 0 GROUP BY position_id
),
arm AS (
  SELECT signal_id, trader_id, MAX(fill_price) AS fill_price FROM armed_orders WHERE signal_id <> '' GROUP BY signal_id, trader_id
)
SELECT p.account, COUNT(*) AS rows_affected,
       ROUND(SUM(p.pnl_corrected), 2) AS booked_now,
       ROUND(SUM(ROUND(CASE WHEN p.side = 'LONG' THEN (ex.pq - a.fill_price * ex.q) * ex.pv
                            ELSE (a.fill_price * ex.q - ex.pq) * ex.pv END, 2)), 2) AS booked_correct
FROM trader_positions p
JOIN ex ON ex.pid = p.id
JOIN arm a ON a.signal_id = p.entry_order_id AND a.trader_id = p.trader_id
WHERE p.id IN (1922, 1923, 1928, 1929, 1992, 1993, 1994, 2004, 2005, 2012, 2013, 2024, 2025, 2030, 2031, 2038, 2039)
GROUP BY p.account
ORDER BY p.account;
