package ninjatrader

import (
	"path/filepath"
	"testing"
	"time"

	ntwire "vl/provider/ninjatrader"
	"vl/store"
)

// ── AUDIT-FIX ROUND 3 — F1 (P2, roll boundary): THE STORE ────────────────────
//
// contractFor() stamped a persisted row with the contract CURRENT at FLUSH time
// (the persist worker batches on a 300 ms ticker), not with the frame's own
// contract. A December bar drained before the March ACK and flushed after it was
// written as a MARCH live row, and that live row then blocked the true March
// historical row for the same minute (the upsert never lets historical replace
// live). The persister below is THE closure WireBarPersistence installs
// (newBarPersister), fed by the production drain (applyBarIngest) on a server
// that observed 12-26 -> 03-27.
func TestR3F1PersistStampsTheFramesOwnContractAcrossTheRoll(t *testing.T) {
	t.Setenv("BARS_KEY_BACKUP_DIR", t.TempDir())
	st, err := store.New(filepath.Join(t.TempDir(), "roll-r3.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	bh := st.BarHistory()
	if err := bh.Migrate(); err != nil {
		t.Fatal(err)
	}
	srv := ntwire.NewTCPServer(nil)
	persist := newBarPersister(bh, func() *ntwire.TCPServer { return srv })
	now := time.Now()
	base := now.Truncate(time.Minute).Add(-20 * time.Minute)
	var dec []ntwire.Bar
	for i := 0; i < 3; i++ {
		ms := base.Add(time.Duration(i) * time.Minute).UnixMilli()
		dec = append(dec, ntwire.Bar{T: ms, O: 29000, H: 29001, L: 28999, C: 29000, V: 1, Final: true})
	}
	srv.ObserveContractForTest("MNQ", "MNQ 12-26", now.Add(-time.Hour))
	// December frames drained while December is current ...
	srv.EnqueueBarUpdateForTest("MNQ", "1m", "MNQ 12-26", dec)
	srv.DrainBarIngestForTest()
	tail := ntwire.ClosedCacheTail(srv.BarCache().Get, "MNQ", "1m", now.UnixMilli(), 8)
	if len(tail) != 3 {
		t.Fatalf("fixture: the ring tail must hold the 3 closed December bars, got %d", len(tail))
	}
	// ... the March ACK lands before the persist worker's flush ...
	srv.ObserveContractForTest("MNQ", "MNQ 03-27", now)
	// ... and the worker flushes the December tail.
	persist(false, "MNQ", "1m", tail)

	mar, err := bh.LastNBarsOn("MNQ", "1m", "MNQ 03-27", 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range mar {
		if r.C == 29000 {
			t.Fatalf("F1: a December bar (C=29000 @%d) was stored as MARCH — stamped at flush time, not with its frame's contract", r.OpenTimeMs)
		}
	}
	decRows, _ := bh.LastNBarsOn("MNQ", "1m", "MNQ 12-26", 100)
	if len(decRows) != 3 {
		t.Fatalf("the 3 December bars belong to December in the store, got %d", len(decRows))
	}
	// The true March replay row for the same minute lands and is what a March
	// reader sees (before the fix the mislabelled live row blocked it).
	marBar := []ntwire.Bar{{T: base.UnixMilli(), O: 29290, H: 29291, L: 29289, C: 29290, V: 1}}
	if err := bh.InsertBars(barRowsForPersist("MNQ", "1m", "MNQ 03-27", true, marBar)); err != nil {
		t.Fatal(err)
	}
	mar, _ = bh.LastNBarsOn("MNQ", "1m", "MNQ 03-27", 100)
	found := false
	for _, r := range mar {
		if r.OpenTimeMs == base.UnixMilli() {
			found = true
			if r.C != 29290 {
				t.Fatalf("F1: March's own row at %d reads C=%.2f — the mislabelled December live row blocked it", r.OpenTimeMs, r.C)
			}
		}
	}
	if !found {
		t.Fatal("the March replay row must land")
	}
}
