#!/usr/bin/env bash
#
# P2-D (live audit 2026-12-07) backfill — corrects the 17 trader_positions rows
# whose entry price reconcile overwrote after a partial exit, and their leg
# fills, to NinjaTrader's own figures (deploy/p2d-entry-truth-backfill.sql).
#
# NEVER runs a write without BOTH --apply and --owner-ok. With neither it is a
# read-only preview (the SELECT in deploy/p2d-entry-truth-select.sql).
#
#   deploy/p2d-entry-truth-backfill.sh [--db PATH]                       # preview, read-only
#   deploy/p2d-entry-truth-backfill.sh --apply --owner-ok [--db PATH]    # back up, then write
#
# Before the write: an online backup (sqlite3 .backup) into
# ~/nofx-backups/p2d-entry-truth-1207/ (VL_P2D_BACKUP_DIR overrides), checked
# with integrity_check and a row count, never overwriting an earlier one.
# The write is one transaction, WHERE-scoped, idempotent (see the .sql header).
#
# rc 0 = corrected (or previewed) · rc 4 = nothing to do (already corrected) ·
# rc 2 = refused: --apply without --owner-ok · rc 1 = a step failed (the
# transaction rolled back; the backup is kept).
set -euo pipefail
set -o noclobber

DEFAULT_DB="$HOME/vl/data/data.db"
DB="${VL_DB:-$DEFAULT_DB}"
APPLY=0
OWNER_OK=0
while [[ $# -gt 0 ]]; do
  case "$1" in
    --apply) APPLY=1 ;;
    --owner-ok) OWNER_OK=1 ;;
    --db) DB="$2"; shift ;;
    *) echo "p2d-backfill: unknown arg $1" >&2; exit 1 ;;
  esac
  shift
done
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SELECT_SQL="$HERE/p2d-entry-truth-select.sql"
FIX_SQL="$HERE/p2d-entry-truth-backfill.sql"
[[ -f "$DB" ]] || { echo "p2d-backfill: DB not found at $DB" >&2; exit 1; }
[[ -f "$SELECT_SQL" && -f "$FIX_SQL" ]] || { echo "p2d-backfill: SQL files missing next to the script" >&2; exit 1; }
command -v sqlite3 >/dev/null || { echo "p2d-backfill: sqlite3 CLI required" >&2; exit 1; }

ro() { sqlite3 -readonly -header -column "file:$DB?mode=ro" "$@"; }

pending() {
  # rows the backfill WILL change — the EXACT candidate set of the .sql (its
  # `cand` CTE: the 17 ids, CLOSED, the pre-fix note, receipts covering the
  # whole entry, ONE ledger row whose fill covers it, one point value, off by
  # >= $0.005). Review P3 (2026-12-08): a looser count here took a new backup
  # on every run and ended rc 1 for a row the .sql never touches.
  sqlite3 -readonly "file:$DB?mode=ro" "
    WITH ex AS (SELECT position_id AS pid, SUM(quantity) AS q, SUM(price * quantity) AS pq,
                       MAX(point_value) AS pv, MIN(point_value) AS pv_min
                FROM nt8_exit_receipts WHERE applied = 1 AND position_id > 0 GROUP BY position_id),
         arm AS (SELECT signal_id, trader_id, MAX(fill_price) AS fill_price, MAX(fill_quantity) AS fill_quantity, COUNT(*) AS n
                 FROM armed_orders WHERE signal_id <> '' GROUP BY signal_id, trader_id)
    SELECT COUNT(*) FROM trader_positions p JOIN ex ON ex.pid = p.id
      JOIN arm a ON a.signal_id = p.entry_order_id AND a.trader_id = p.trader_id
    WHERE p.id IN (1922,1923,1928,1929,1992,1993,1994,2004,2005,2012,2013,2024,2025,2030,2031,2038,2039)
      AND p.status = 'CLOSED' AND p.pnl_correction_note LIKE 'NT8 execution receipts: sum(price delta%'
      AND ex.q = p.entry_quantity
      AND a.n = 1 AND a.fill_quantity = p.entry_quantity AND a.fill_price > 0
      AND ex.pv = ex.pv_min
      AND ABS(p.pnl_corrected - ROUND(CASE WHEN p.side = 'LONG' THEN (ex.pq - a.fill_price*ex.q)*ex.pv ELSE (a.fill_price*ex.q - ex.pq)*ex.pv END, 2)) >= 0.005;"
}

echo "p2d-backfill: database $DB — the 17 rows as they stand (read-only):"
ro < "$SELECT_SQL"
N="$(pending)"
echo "p2d-backfill: rows the backfill would correct: $N"

if [[ $APPLY -ne 1 ]]; then
  echo "p2d-backfill: PREVIEW only — nothing written. To correct: --apply --owner-ok (backs up first)."
  exit 0
fi
if [[ $OWNER_OK -ne 1 ]]; then
  echo "p2d-backfill: REFUSED — --apply needs --owner-ok (the owner's explicit OK for this database write)" >&2
  exit 2
fi
if [[ "$N" == "0" ]]; then
  echo "p2d-backfill: nothing to do — every row is already corrected (or not eligible); no backup taken, nothing written"
  exit 4
fi

# Backup first (guarded write). Online, consistent; never over an earlier one.
BKDIR="${VL_P2D_BACKUP_DIR:-$HOME/nofx-backups/p2d-entry-truth-1207}"
mkdir -p "$BKDIR"
BK="$BKDIR/data-before-p2d-backfill-$(date +%Y%m%d-%H%M%S).db"
[[ ! -e "$BK" ]] || { echo "p2d-backfill: $BK already exists — refusing to overwrite a backup" >&2; exit 1; }
sqlite3 "file:$DB?mode=ro" ".backup '$BK'"
CHK="$(sqlite3 -readonly "$BK" 'PRAGMA integrity_check;')"
LIVE_N="$(sqlite3 -readonly "file:$DB?mode=ro" 'SELECT COUNT(*) FROM trader_positions;')"
BK_N="$(sqlite3 -readonly "$BK" 'SELECT COUNT(*) FROM trader_positions;')"
if [[ "$CHK" != "ok" || "$LIVE_N" != "$BK_N" ]]; then
  echo "p2d-backfill: backup verification FAILED (integrity=$CHK, positions $BK_N vs $LIVE_N) — nothing written; backup kept at $BK" >&2
  exit 1
fi
echo "p2d-backfill: backup $BK (integrity ok, trader_positions rows=$BK_N)"

if ! sqlite3 -bail -cmd ".timeout 10000" "$DB" < "$FIX_SQL"; then
  echo "p2d-backfill: the backfill transaction FAILED and rolled back — nothing written; backup at $BK" >&2
  exit 1
fi

echo "p2d-backfill: after the backfill (read-only):"
ro < "$SELECT_SQL"
LEFT="$(pending)"
if [[ "$LEFT" != "0" ]]; then
  echo "p2d-backfill: $LEFT row(s) still differ after the backfill — investigate; restore from $BK if needed (deploy/RESTORE.md)" >&2
  exit 1
fi
echo "p2d-backfill: DONE — $N row(s) corrected to NT8's figures; backup $BK"
