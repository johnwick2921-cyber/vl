package deploy

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"vl/store"
)

// P2-D review P3 (2026-12-08): pending() counted fewer conditions than the
// .sql's own candidate set, so a row it counted but the .sql would never touch
// took a NEW backup on every run and ended rc 1 ("still differ … investigate").
// Here both named rows carry TWO ledger rows for their entry signal (the .sql
// requires exactly one): nothing is eligible → rc 4, no backup, nothing written.
// RED before: rc 1 with a backup taken.
func TestP2DBackfillCountsExactlyTheSQLsCandidates(t *testing.T) {
	if _, err := exec.LookPath("sqlite3"); err != nil {
		t.Skip("sqlite3 not installed")
	}
	dir := t.TempDir()
	db := filepath.Join(dir, "data.db")
	bk := filepath.Join(dir, "backups")
	rows := p2dRows()
	p2dBuildFixture(t, db, rows)
	st, err := store.New(db)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows[:2] {
		dup := &store.ArmedOrderDB{TraderID: "t-" + r.account, PlanID: "mentor:dup-" + r.sig, Scenario: "isb-dup", Version: 1,
			State: store.StateArmed, Side: "short", EntryPx: 26807.5, StopPx: 26824, TargetPx: 26790.5}
		if err := st.ArmedOrders().UpsertArm(dup); err != nil {
			t.Fatal(err)
		}
		if err := st.ArmedOrders().BeginPlacement(dup.ID, r.sig); err != nil {
			t.Fatal(err)
		}
		if err := st.ArmedOrders().SetFillPrice(dup.ID, 26807.65); err != nil {
			t.Fatal(err)
		}
	}
	_ = st.Close()
	before, _ := p2dRead(t, db)
	out, rc := p2dRun(t, db, bk)
	if rc != 0 || !strings.Contains(out, "rows the backfill would correct: 0") {
		t.Fatalf("preview must count the .sql's candidates exactly (0 here), rc=%d:\n%s", rc, out)
	}
	out, rc = p2dRun(t, db, bk, "--apply", "--owner-ok")
	if rc != 4 {
		t.Fatalf("nothing eligible must be rc 4, got %d:\n%s", rc, out)
	}
	if _, err := os.Stat(bk); !os.IsNotExist(err) {
		t.Fatalf("nothing eligible: no backup may be taken (err=%v)", err)
	}
	if after, _ := p2dRead(t, db); after[1923] != before[1923] {
		t.Fatal("nothing eligible, yet row 1923 changed")
	}
}
