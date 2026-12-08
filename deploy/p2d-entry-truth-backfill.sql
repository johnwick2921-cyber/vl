-- P2-D (live audit 2026-12-07) BACKFILL — corrects the 17 rows whose entry
-- price reconcile overwrote after a partial exit (and the leg fills booked
-- against that overwritten entry).
--
-- DO NOT RUN BY HAND. Run ONLY through deploy/p2d-entry-truth-backfill.sh,
-- with the owner's OK: the script backs the database up first, verifies the
-- backup, runs this file, and re-reads the rows.
--
-- WHERE-scoped and idempotent:
--   * only the 17 named ids;
--   * only CLOSED rows still carrying the PRE-FIX note ("NT8 execution
--     receipts: sum(price delta …") — a row this file corrected carries the new
--     note and is never touched again;
--   * only rows whose exit receipts cover every contract, whose ledger fill
--     covers the whole entry from exactly one ledger row, with one point value;
--   * only rows whose booked figure differs from the receipts by ≥ $0.005.
-- Nothing is deleted. The prior entry and P&L are kept in the new note.

BEGIN IMMEDIATE;

CREATE TEMP TABLE p2d_fix AS
WITH ex AS (
  SELECT position_id AS pid, SUM(quantity) AS q, SUM(price * quantity) AS pq,
         MAX(point_value) AS pv, MIN(point_value) AS pv_min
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
cand AS (
  SELECT p.id, p.side, a.fill_price AS entry_fill, ex.q,
         ROUND(CASE WHEN p.side = 'LONG' THEN (ex.pq - a.fill_price * ex.q) * ex.pv
                    ELSE (a.fill_price * ex.q - ex.pq) * ex.pv END, 2) AS pnl_receipts,
         p.pnl_corrected AS old_corrected, p.entry_price AS old_entry
  FROM trader_positions p
  JOIN ex ON ex.pid = p.id
  JOIN arm a ON a.signal_id = p.entry_order_id AND a.trader_id = p.trader_id
  WHERE p.id IN (1922, 1923, 1928, 1929, 1992, 1993, 1994, 2004, 2005, 2012, 2013, 2024, 2025, 2030, 2031, 2038, 2039)
    AND p.status = 'CLOSED'
    AND p.pnl_correction_note LIKE 'NT8 execution receipts: sum(price delta%'
    AND ex.q = p.entry_quantity
    AND a.n = 1 AND a.fill_quantity = p.entry_quantity AND a.fill_price > 0
    AND ex.pv = ex.pv_min
)
SELECT * FROM cand WHERE ABS(old_corrected - pnl_receipts) >= 0.005;

-- The leg fills: each exit receipt's fill re-booked against the entry fill.
UPDATE trader_fills
SET realized_pnl = v.leg
FROM (
  SELECT r.id AS rid,
         (CASE WHEN f.side = 'LONG' THEN r.price - f.entry_fill ELSE f.entry_fill - r.price END)
           * r.quantity * r.point_value AS leg
  FROM nt8_exit_receipts r
  JOIN p2d_fix f ON f.id = r.position_id
  WHERE r.applied = 1
) AS v
WHERE trader_fills.exchange_trade_id = v.rid
  AND ABS(trader_fills.realized_pnl - v.leg) >= 0.005;
SELECT 'p2d-backfill: trader_fills changed=' || changes();

UPDATE trader_positions
SET entry_price = f.entry_fill,
    realized_pnl = f.pnl_receipts,
    pnl_corrected = f.pnl_receipts,
    pnl_correction_note = printf('NT8 execution receipts: (Σ exit receipts − the entry fill %.4f) × %d contracts × futures point value — backfilled P2-D 2026-12-07 (was %+.2f at entry %.4f)',
                                 f.entry_fill, CAST(f.q AS INTEGER), f.old_corrected, f.old_entry),
    updated_at = CAST(strftime('%s', 'now') AS INTEGER) * 1000
FROM p2d_fix f
WHERE trader_positions.id = f.id;
SELECT 'p2d-backfill: trader_positions changed=' || changes();

COMMIT;
