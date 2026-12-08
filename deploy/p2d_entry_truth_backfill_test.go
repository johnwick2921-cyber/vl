package deploy

// P2-D (live audit 2026-12-07) — contract tests for the owner-gated backfill
// deploy/p2d-entry-truth-backfill.sh (+ its .sql and the read-only SELECT).
//
// The fixture is built with the PRODUCTION store calls (store.New,
// CreateOpenPosition, the armed ledger's fill stamps, ApplyNT8Exit for both
// legs, UpdateEntryPrice between them = what reconcile did live), then the two
// columns the pre-fix binary wrote differently are put back exactly as the live
// rows carry them (realized_pnl / pnl_corrected = the leg sum, the old note, the
// leg-2 fill booked against the FIFO average). The script runs against that
// scratch database with a scratch HOME; the live data.db is never named.
//
// Pins: preview writes nothing; --apply without --owner-ok refuses (rc 2) and
// writes nothing; --apply --owner-ok backs up first, corrects rows 1922/1923 to
// NT8's +233.00 (entry 26807.65, leg-2 fill +130.10) and touches nothing else
// (row 2050 whose entry was uniform; a mismatching row outside the 17 ids); a
// second run is a no-op (rc 4) and takes no second backup.

import (
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"vl/store"
)

const p2dScript = "p2d-entry-truth-backfill.sh"

type p2dFixtureRow struct {
	id       int64
	account  string
	sig      string
	entries  [][2]float64 // qty, px (the AddOn's fills, in order)
	legs     [][2]float64 // qty, px (the exit receipts, in order)
	fifoAvg  float64      // NT8's average of what was left after leg 1 (0 = no overwrite)
	wantPnL  float64      // NinjaTrader's executions
	wantFill float64      // the corrected leg-2 fill
}

func p2dBuildFixture(t *testing.T, db string, rows []p2dFixtureRow) {
	t.Helper()
	st, err := store.New(db)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	base := time.Now().Add(-2 * time.Hour).UnixMilli()
	for i, r := range rows {
		var qty, notional float64
		for _, e := range r.entries {
			qty += e[0]
			notional += e[0] * e[1]
		}
		vwap := notional / qty
		arm := &store.ArmedOrderDB{TraderID: "t-" + r.account, PlanID: "mentor:" + r.sig, Scenario: "isb", Version: 1,
			State: store.StateArmed, Side: "short", EntryPx: r.entries[0][1], StopPx: r.entries[0][1] + 20, TargetPx: r.entries[0][1] - 20}
		if err := st.ArmedOrders().UpsertArm(arm); err != nil {
			t.Fatal(err)
		}
		if err := st.ArmedOrders().BeginPlacement(arm.ID, r.sig); err != nil {
			t.Fatal(err)
		}
		_ = st.ArmedOrders().SetFillQuantity(arm.ID, int(qty))
		_ = st.ArmedOrders().SetFillPrice(arm.ID, vwap)
		at := base + int64(i)*600_000
		row := &store.TraderPosition{ID: r.id, TraderID: "t-" + r.account, ExchangeType: "ninjatrader",
			ExchangePositionID: "armed_" + r.sig, Symbol: "MNQ", Side: "SHORT", Quantity: qty, EntryQuantity: qty,
			EntryPrice: vwap, EntryTime: at, EntryOrderID: r.sig, Leverage: 1, Status: "OPEN", Source: "armed_entry",
			Account: r.account, CreatedAt: at, UpdatedAt: at}
		if err := st.Position().CreateOpenPosition(row); err != nil {
			t.Fatal(err)
		}
		legSum := 0.0
		for j, l := range r.legs {
			if j == 1 && r.fifoAvg > 0 {
				if err := st.Position().UpdateEntryPrice(r.id, r.fifoAvg); err != nil {
					t.Fatal(err)
				}
			}
			entry := vwap
			if j == 1 && r.fifoAvg > 0 {
				entry = r.fifoAvg
			}
			id := r.sig + "-leg" + string(rune('1'+j))
			if _, err := st.Position().ApplyNT8Exit(store.NT8ExitReceipt{ID: id, Account: r.account, Symbol: "MNQ", Side: "SHORT",
				SignalID: r.sig, TraderID: "t-" + r.account, ExchangeType: "ninjatrader", Reason: "tp", Quantity: l[0], Price: l[1],
				PointValue: 2, ExitMs: at + int64(j+1)*60_000, ReceivedMs: at + int64(j+1)*60_000}); err != nil {
				t.Fatal(err)
			}
			leg := (entry - l[1]) * l[0] * 2
			legSum += leg
			// the pre-fix binary booked each leg against the entry the row held
			if err := st.GormDB().Model(&store.TraderFill{}).Where("exchange_trade_id = ?", id).Update("realized_pnl", leg).Error; err != nil {
				t.Fatal(err)
			}
		}
		if err := st.GormDB().Model(&store.TraderPosition{}).Where("id = ?", r.id).Updates(map[string]any{
			"realized_pnl": legSum, "pnl_corrected": legSum,
			"pnl_correction_note": "NT8 execution receipts: sum(price delta × actual contracts × futures point value)"}).Error; err != nil {
			t.Fatal(err)
		}
	}
}

func p2dRows() []p2dFixtureRow {
	in := [][2]float64{{1, 26807.5}, {1, 26807.5}, {3, 26807.75}}
	out := [][2]float64{{3, 26790.5}, {2, 26775.125}}
	return []p2dFixtureRow{
		{id: 1922, account: "SimAccount12", sig: "7bb3aa5e", entries: in, legs: out, fifoAvg: 26807.75, wantPnL: 233.00, wantFill: 130.10},
		{id: 1923, account: "Sim101", sig: "fc736fc4", entries: in, legs: out, fifoAvg: 26807.75, wantPnL: 233.00, wantFill: 130.10},
		// 2050: uniform entry (4@26653.5 + 1@26653.5) — NT8's average never moved; not affected.
		{id: 2050, account: "SimAccount12", sig: "a7ba4927", entries: [][2]float64{{4, 26653.5}, {1, 26653.5}},
			legs: [][2]float64{{3, 26640}, {2, 26637.95}}, wantPnL: (26653.5*5 - (26640*3 + 26637.95*2)) * 2},
		// 3001: the same overwrite but NOT one of the 17 — the backfill is scoped by id and must not touch it.
		{id: 3001, account: "Sim101", sig: "outside", entries: in, legs: out, fifoAvg: 26807.75, wantPnL: 233.40},
	}
}

type p2dRow struct {
	entry, realized, corrected float64
	note                       string
}

func p2dRead(t *testing.T, db string) (map[int64]p2dRow, map[string]float64) {
	t.Helper()
	st, err := store.New(db)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	var ps []store.TraderPosition
	if err := st.GormDB().Find(&ps).Error; err != nil {
		t.Fatal(err)
	}
	rows := map[int64]p2dRow{}
	for _, p := range ps {
		c, _ := p.CorrectedPnL()
		rows[p.ID] = p2dRow{p.EntryPrice, p.RealizedPnL, c, p.PnlCorrectionNote}
	}
	var fs []store.TraderFill
	if err := st.GormDB().Find(&fs).Error; err != nil {
		t.Fatal(err)
	}
	fills := map[string]float64{}
	for _, f := range fs {
		fills[f.ExchangeTradeID] = f.RealizedPnL
	}
	return rows, fills
}

func p2dRun(t *testing.T, db, bk string, args ...string) (string, int) {
	t.Helper()
	cmd := exec.Command("bash", append([]string{p2dScript, "--db", db}, args...)...)
	cmd.Env = append(os.Environ(), "HOME="+t.TempDir(), "VL_P2D_BACKUP_DIR="+bk, "VL_DB=")
	out, err := cmd.CombinedOutput()
	rc := 0
	if ee, ok := err.(*exec.ExitError); ok {
		rc = ee.ExitCode()
	} else if err != nil {
		t.Fatalf("run %s: %v", p2dScript, err)
	}
	return string(out), rc
}

func near(a, b float64) bool { return math.Abs(a-b) < 0.005 }

func TestP2DBackfillIsOwnerGatedBacksUpAndCorrectsOnlyTheNamedRows(t *testing.T) {
	if _, err := exec.LookPath("sqlite3"); err != nil {
		t.Skip("sqlite3 not installed")
	}
	dir := t.TempDir()
	db := filepath.Join(dir, "data.db")
	bk := filepath.Join(dir, "backups")
	p2dBuildFixture(t, db, p2dRows())
	before, beforeFills := p2dRead(t, db)
	if !near(before[1923].corrected, 233.40) || !near(before[1923].entry, 26807.75) {
		t.Fatalf("fixture must carry the live pre-fix state (1923 +233.40 at 26807.75), got %+v", before[1923])
	}

	// 1. preview: read-only.
	out, rc := p2dRun(t, db, bk)
	if rc != 0 || !strings.Contains(out, "rows the backfill would correct: 2") || !strings.Contains(out, "PREVIEW only") {
		t.Fatalf("preview rc=%d:\n%s", rc, out)
	}
	if !strings.Contains(out, "233.0") {
		t.Fatalf("the preview must show the correct figure 233.0 for 1922/1923:\n%s", out)
	}
	if now, _ := p2dRead(t, db); now[1923] != before[1923] {
		t.Fatalf("preview wrote: %+v → %+v", before[1923], now[1923])
	}

	// 2. --apply without --owner-ok: refused, nothing written, no backup.
	if out, rc = p2dRun(t, db, bk, "--apply"); rc != 2 {
		t.Fatalf("--apply without --owner-ok must refuse rc 2, got %d:\n%s", rc, out)
	}
	if _, err := os.Stat(bk); !os.IsNotExist(err) {
		t.Fatalf("a refused run must not even create the backup dir (err=%v)", err)
	}
	if now, _ := p2dRead(t, db); now[1923] != before[1923] {
		t.Fatal("a refused run wrote")
	}

	// 3. the owner's OK: backup, then the correction.
	out, rc = p2dRun(t, db, bk, "--apply", "--owner-ok")
	if rc != 0 {
		t.Fatalf("apply rc=%d:\n%s", rc, out)
	}
	t.Logf("apply output:\n%s", out)
	bks, _ := filepath.Glob(filepath.Join(bk, "data-before-p2d-backfill-*.db"))
	if len(bks) != 1 {
		t.Fatalf("want exactly one backup, got %v\n%s", bks, out)
	}
	if !strings.Contains(out, "trader_positions changed=2") || !strings.Contains(out, "trader_fills changed=2") {
		t.Fatalf("want 2 positions and 2 leg fills changed:\n%s", out)
	}
	after, afterFills := p2dRead(t, db)
	for _, r := range p2dRows()[:2] {
		got := after[r.id]
		if !near(got.corrected, r.wantPnL) || !near(got.realized, r.wantPnL) || math.Abs(got.entry-26807.65) > 1e-9 {
			t.Fatalf("row %d after the backfill %+v, want entry 26807.65 and P&L %+.2f", r.id, got, r.wantPnL)
		}
		if !strings.Contains(got.note, "backfilled P2-D 2026-12-07 (was +233.40 at entry 26807.7500)") {
			t.Fatalf("row %d note must keep the prior values: %q", r.id, got.note)
		}
		if f := afterFills[r.sig+"-leg2"]; !near(f, r.wantFill) {
			t.Fatalf("row %d leg-2 fill %+.2f, want %+.2f", r.id, f, r.wantFill)
		}
		if f := afterFills[r.sig+"-leg1"]; f != beforeFills[r.sig+"-leg1"] {
			t.Fatalf("row %d leg-1 fill was right and must not move: %v → %v", r.id, beforeFills[r.sig+"-leg1"], f)
		}
	}
	for _, id := range []int64{2050, 3001} {
		if after[id] != before[id] {
			t.Fatalf("row %d is not one of the corrected rows and changed: %+v → %+v", id, before[id], after[id])
		}
	}
	if afterFills["outside-leg2"] != beforeFills["outside-leg2"] {
		t.Fatal("the fill of a row outside the 17 ids changed")
	}

	// 4. idempotent: nothing to do, no second backup.
	if out, rc = p2dRun(t, db, bk, "--apply", "--owner-ok"); rc != 4 {
		t.Fatalf("a second run must be a no-op rc 4, got %d:\n%s", rc, out)
	}
	if bks2, _ := filepath.Glob(filepath.Join(bk, "*.db")); len(bks2) != 1 {
		t.Fatalf("a no-op run must not take another backup: %v", bks2)
	}
}

// The SELECT the owner runs is read-only by construction: it holds no write
// statement at all, and it runs against a read-only URI.
func TestP2DSelectIsReadOnly(t *testing.T) {
	b, err := os.ReadFile("p2d-entry-truth-select.sql")
	if err != nil {
		t.Fatal(err)
	}
	var body []string
	for _, l := range strings.Split(string(b), "\n") {
		if !strings.HasPrefix(strings.TrimSpace(l), "--") {
			body = append(body, l)
		}
	}
	up := strings.ToUpper(strings.Join(body, "\n"))
	for _, w := range []string{"UPDATE ", "INSERT ", "DELETE ", "DROP ", "REPLACE ", "ALTER ", "CREATE ", "ATTACH ", "PRAGMA "} {
		if strings.Contains(up, w) {
			t.Fatalf("the owner's SELECT contains %q — it must be read-only", strings.TrimSpace(w))
		}
	}
	fix, err := os.ReadFile("p2d-entry-truth-backfill.sql")
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range []string{"DELETE", "DROP", "TRUNCATE"} {
		if strings.Contains(strings.ToUpper(string(fix)), w+" ") {
			t.Fatalf("the backfill must never %s", w)
		}
	}
}
