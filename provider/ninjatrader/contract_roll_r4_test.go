package ninjatrader

import (
	"runtime"
	"sync"
	"testing"
	"time"
)

// ── AUDIT-FIX ROUND 4 — G3 (P3): A NEW CONTRACT'S FRAME BEFORE ITS ACK ────────
//
// The AddOn sent the `subscribed` ACK after ALL its Subscribe calls, while NT8
// runs the historical callbacks on its own threads — so the March replay could
// reach the wire BEFORE the March ACK. The reader enqueued it, the drain judged
// it against the contract still current (December) and DROPPED it (R3 F1), and
// the ACK then purged the ring: the new contract's replay was lost. Now the
// AddOn sends each symbol's ACK before its Subscribe/Request calls (harness K9)
// and Go drops only a frame on a RETIRED contract (one an ACK named before);
// a frame naming a contract no ACK has named yet is HELD and applied right after
// the purge when its ACK lands.

func r4SetPersistCapture(t *testing.T) (get func() []Bar, flushFn func()) {
	t.Helper()
	syncPersistWorker(t)
	var mu sync.Mutex
	var got []Bar
	marker := make(chan struct{}, 64)
	SetBarPersister(func(_ bool, sym, _ string, bars []Bar) {
		if sym == "R4SYNC" {
			marker <- struct{}{}
			return
		}
		if sym != "MNQ" {
			return
		}
		mu.Lock()
		got = append(got, bars...)
		mu.Unlock()
	})
	t.Cleanup(func() { SetBarPersister(nil) })
	return func() []Bar {
			mu.Lock()
			defer mu.Unlock()
			return append([]Bar(nil), got...)
		}, func() {
			select {
			case barPersistCh <- persistMsg{symbol: "R4SYNC", tf: "1m"}:
			case <-time.After(10 * time.Second):
				t.Fatal("persist queue full")
			}
			select {
			case <-marker:
			case <-time.After(10 * time.Second):
				t.Fatal("persist worker never reached the sync marker")
			}
		}
}

func TestR4G3NewContractReplayQueuedBeforeItsACKReachesTheRingAfterTheACK(t *testing.T) {
	persisted, flush := r4SetPersistCapture(t)
	s := rollServer(t)
	now := time.Now()
	base := now.Truncate(time.Minute).Add(-40 * time.Minute)
	s.observeContract("MNQ", "MNQ 12-26", now.Add(-time.Hour))
	s.EnqueueBarUpdateForTest("MNQ", "1m", "MNQ 12-26", r3Bars(base, 5, 29000))
	s.DrainBarIngestForTest()
	// The March replay is read off the wire BEFORE the March ACK, and the drain
	// reaches it while December is still current.
	s.EnqueueBarHistoricalForTest("MNQ", "1m", "MNQ 03-27", r3Bars(base.Add(5*time.Minute), 9, 29290))
	// ... behind a December frame that was also still queued.
	s.EnqueueBarUpdateForTest("MNQ", "1m", "MNQ 12-26", r3Bars(base.Add(14*time.Minute), 1, 29000))
	s.DrainBarIngestForTest()
	// The ACK naming March lands on the reader goroutine.
	s.observeContract("MNQ", "MNQ 03-27", now)
	got := s.barCache.Get("MNQ", "1m")
	if n := ringHasPrice(got, 29290); n != 9 {
		t.Fatalf("G3: the March replay queued before the March ACK must reach the ring after the ACK: %d of 9 March bars in the ring", n)
	}
	if n := ringHasPrice(got, 29000); n != 0 {
		t.Fatalf("G3: no December bar survives the roll: %d", n)
	}
	for _, b := range got {
		if b.Contract != "MNQ 03-27" {
			t.Fatalf("every ring bar carries its frame's own contract: %q at %d", b.Contract, b.T)
		}
	}
	// A frame on the RETIRED contract after the ACK is still dropped (R3 F1).
	dropped0 := StaleContractFramesDropped()
	s.EnqueueBarUpdateForTest("MNQ", "1m", "MNQ 12-26", r3Bars(base.Add(20*time.Minute), 1, 29000))
	s.DrainBarIngestForTest()
	if StaleContractFramesDropped() != dropped0+1 || ringHasPrice(s.barCache.Get("MNQ", "1m"), 29000) != 0 {
		t.Fatalf("a frame on the retired contract is dropped at drain")
	}
	flush()
	for _, b := range persisted() {
		if (b.C == 29290 && b.Contract != "MNQ 03-27") || (b.C == 29000 && b.Contract != "MNQ 12-26") {
			t.Fatalf("G3: a persisted bar carries another frame's contract: C=%.2f contract=%q", b.C, b.Contract)
		}
	}
	var march int
	for _, b := range persisted() {
		if b.C == 29290 {
			march++
		}
	}
	if march != 9 {
		t.Fatalf("G3: the held March replay is persisted when its ACK lands (9 closed bars), got %d", march)
	}
}

// After a Go reconnect the subscription reads "pending" until the AddOn's ACK:
// a new-contract frame in that window is held too (it used to be applied to the
// ring and then purged by the ACK it preceded).
func TestR4G3NewContractFrameInThePendingWindowIsHeldNotPurged(t *testing.T) {
	s := rollServer(t)
	now := time.Now()
	base := now.Truncate(time.Minute).Add(-30 * time.Minute)
	s.observeContract("MNQ", "MNQ 12-26", now.Add(-time.Hour))
	s.setSubState("MNQ", "pending", "", "") // bars_subscribe sent on the reconnect
	s.EnqueueBarHistoricalForTest("MNQ", "1m", "MNQ 03-27", r3Bars(base, 6, 29290))
	// A contract no ACK ever names is held and dropped at the next roll.
	s.EnqueueBarUpdateForTest("MNQ", "1m", "MNQ 06-27", r3Bars(base.Add(10*time.Minute), 1, 29500))
	s.DrainBarIngestForTest()
	s.observeContract("MNQ", "MNQ 03-27", now)
	got := s.barCache.Get("MNQ", "1m")
	if ringHasPrice(got, 29290) != 6 || ringHasPrice(got, 29500) != 0 {
		t.Fatalf("G3: pending window: march=%d (want 6) june=%d (want 0)", ringHasPrice(got, 29290), ringHasPrice(got, 29500))
	}
}

// ── AUDIT-FIX ROUND 4 — G4 (P3): ringRollMu UNDER CONCURRENCY ────────────────
//
// R3 F1's ringRollMu orders a roll against the drain, and no test exercised it
// concurrently (reviewer mutant O2 — observeContract without the lock — survived).
// Here the roll ACK (observeContract 12-26 -> 03-27, the reader goroutine) and the
// drain body (applyBarIngest of December AND March frames) run concurrently, many
// times. Whatever the interleaving: the purged ring holds no December bar, every
// March bar reaches it, and every persisted bar carries its own frame's contract.
func TestR4G4RollAndDrainConcurrentlyKeepTheRingOnOneContract(t *testing.T) {
	persisted, flush := r4SetPersistCapture(t)
	const iters, frames = 1500, 40
	base := time.Now().Truncate(time.Minute).Add(-6 * time.Hour)
	for it := 0; it < iters; it++ {
		s := rollServer(t)
		s.observeContract("MNQ", "MNQ 12-26", base)
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { // the drain goroutine
			defer wg.Done()
			<-start
			for i := 0; i < frames; i++ {
				s.applyBarIngest(barIngestMsg{symbol: "MNQ", timeframe: "1m", contract: "MNQ 12-26",
					bars: r3Bars(base.Add(time.Duration(i)*time.Minute), 1, 29000)})
				s.applyBarIngest(barIngestMsg{symbol: "MNQ", timeframe: "1m", contract: "MNQ 03-27",
					bars: r3Bars(base.Add(time.Duration(frames+i)*time.Minute), 1, 29290)})
				if i%4 == it%4 {
					runtime.Gosched()
				}
			}
		}()
		go func() { // the reader goroutine: the March ACK
			defer wg.Done()
			<-start
			for i := 0; i < it%7; i++ {
				runtime.Gosched()
			}
			s.observeContract("MNQ", "MNQ 03-27", base.Add(time.Hour))
		}()
		close(start)
		wg.Wait()
		got := s.barCache.Get("MNQ", "1m")
		if n := ringHasPrice(got, 29000); n != 0 {
			t.Fatalf("G4 iter %d: %d December bar(s) in the ring after the roll purged it", it, n)
		}
		if n := ringHasPrice(got, 29290); n != frames {
			t.Fatalf("G4 iter %d: %d of %d March bars reached the ring (a March frame applied before the purge was purged, or held and never applied)", it, n, frames)
		}
		for _, b := range got {
			if b.Contract != "MNQ 03-27" {
				t.Fatalf("G4 iter %d: ring bar on %q", it, b.Contract)
			}
		}
	}
	flush()
	for _, b := range persisted() {
		if (b.C == 29290 && b.Contract != "MNQ 03-27") || (b.C == 29000 && b.Contract != "MNQ 12-26") {
			t.Fatalf("G4: a persisted bar carries another frame's contract: C=%.2f contract=%q", b.C, b.Contract)
		}
	}
}
