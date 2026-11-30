package store

import (
	"path/filepath"
	"testing"

	"gorm.io/gorm"

	"vl/store/sqlitedriver"
)

// The real-account row: the typed name must equal the account, a clear is an
// UPDATE (never a delete), and only confirmed/exits_only rows are active.
func TestRealAccountAuthConfirmRequiresExactTypedName(t *testing.T) {
	st, err := New(filepath.Join(t.TempDir(), "ra.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ra := st.RealAccountAuth()

	if err := ra.Confirm("t1", "LTE05060792090002", "lte05060792090002"); err == nil {
		t.Fatal("a typed name that differs in case must be refused")
	}
	if err := ra.Confirm("t1", "LTE05060792090002", "LTE0506079209000"); err == nil {
		t.Fatal("a typed name missing a character must be refused")
	}
	if r, _ := ra.Get("t1"); r != nil {
		t.Fatalf("a refused confirm must write nothing, got %+v", r)
	}
	if err := ra.Confirm("t1", "LTE05060792090002", "LTE05060792090002"); err != nil {
		t.Fatalf("exact typed name: %v", err)
	}
	r, err := ra.Get("t1")
	if err != nil || r == nil || r.State != RealAccountConfirmed || r.Account != "LTE05060792090002" || r.TypedName != "LTE05060792090002" || r.ConfirmedAtMs == 0 {
		t.Fatalf("confirmed row = %+v err=%v", r, err)
	}
	rows, _ := ra.ActiveRows()
	if len(rows) != 1 {
		t.Fatalf("active rows = %d, want 1", len(rows))
	}
	if err := ra.SetState("t1", RealAccountExitsOnly); err != nil {
		t.Fatal(err)
	}
	r, _ = ra.Get("t1")
	if r.State != RealAccountExitsOnly {
		t.Fatalf("state = %q, want exits_only", r.State)
	}
	if rows, _ := ra.ActiveRows(); len(rows) != 1 {
		t.Fatalf("exits_only is still active (exits keep working), got %d rows", len(rows))
	}
	if err := ra.SetState("t1", RealAccountDone); err != nil {
		t.Fatal(err)
	}
	r, _ = ra.Get("t1")
	if r == nil || r.State != RealAccountDone {
		t.Fatalf("done must keep the row (no delete), got %+v", r)
	}
	if rows, _ := ra.ActiveRows(); len(rows) != 0 {
		t.Fatalf("done is not active, got %d rows", len(rows))
	}
	if err := ra.SetState("t1", RealAccountConfirmed); err == nil {
		t.Fatal("SetState must never re-confirm: only a typed Confirm can")
	}
}

// An OLDER binary never names real_account_auth. Proxy: a gorm handle that
// migrates only an older table set opens a DB that already has the new table
// (written by this binary) without error, and the new table's rows survive a
// second boot of this binary (idempotent CREATE IF NOT EXISTS).
func TestRealAccountAuthTableIsAdditiveForOlderBinary(t *testing.T) {
	path := filepath.Join(t.TempDir(), "older.db")
	st, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.RealAccountAuth().Confirm("t1", "LTE1", "LTE1"); err != nil {
		t.Fatal(err)
	}
	if err := st.TradeAlertSettings().Set("t1", false); err != nil {
		t.Fatal(err)
	}
	_ = st.Close()

	// "older binary": migrates the tables it knows (trade_alert_settings and the
	// trader table) and nothing else.
	old, err := gorm.Open(sqlitedriver.GormDialector(path), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := old.AutoMigrate(&TradeAlertSetting{}); err != nil {
		t.Fatalf("older table set on a DB holding real_account_auth: %v", err)
	}
	var on TradeAlertSetting
	if err := old.Where("trader_id = ?", "t1").First(&on).Error; err != nil || on.Enabled {
		t.Fatalf("older table row must be untouched, got %+v err=%v", on, err)
	}
	if sqlDB, err := old.DB(); err == nil {
		_ = sqlDB.Close()
	}

	st2, err := New(path)
	if err != nil {
		t.Fatalf("second boot of this binary: %v", err)
	}
	t.Cleanup(func() { _ = st2.Close() })
	r, err := st2.RealAccountAuth().Get("t1")
	if err != nil || r == nil || r.State != RealAccountConfirmed {
		t.Fatalf("row must survive a reboot, got %+v err=%v", r, err)
	}
}
