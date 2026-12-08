package ninjatrader

import (
	"testing"
	"time"
)

// ── AUDIT-FIX ROUND 3 — F1 (P2, roll boundary): THE RING ─────────────────────
//
// The `subscribed` ACK that names the new contract is handled on the READER
// goroutine (observeContract purges the ring there), while bar frames read
// BEFORE it sit in the ingest channel and are applied later by the drain
// goroutine. Before the fix the drain never compared a frame's own contract
// with the current one, so December frames queued ahead of the March ACK were
// upserted into the freshly purged ring as live bars — and mergeSeedKeepingFinal
// then kept them over March's own replay (a live bar wins a same-time collision).
// 2026-09-14 10:26-10:33 CT showed exactly this: 8 September bars under December.
//
// Reviewer's reproduction: ObserveContract 12-26 -> 03-27, then the December
// frames. Everything here is the production enqueue (reader side) and the
// production applyBarIngest (the drain goroutine's body).

func r3Bars(start time.Time, n int, px float64) []Bar {
	var out []Bar
	for i := 0; i < n; i++ {
		ms := start.Add(time.Duration(i) * time.Minute).UnixMilli()
		out = append(out, Bar{T: ms, O: px, H: px + 1, L: px - 1, C: px, V: 1, Final: true})
	}
	return out
}

func ringHasPrice(bars []Bar, px float64) int {
	n := 0
	for _, b := range bars {
		if b.C == px {
			n++
		}
	}
	return n
}

func TestR3F1QueuedOldContractFramesNeverReachTheRingAfterTheRollACK(t *testing.T) {
	s := rollServer(t)
	now := time.Now()
	base := now.Truncate(time.Minute).Add(-20 * time.Minute)
	s.observeContract("MNQ", "MNQ 12-26", now.Add(-time.Hour))
	// Read off the wire BEFORE the roll ACK: December bar_update frames, queued.
	s.EnqueueBarUpdateForTest("MNQ", "1m", "MNQ 12-26", r3Bars(base, 8, 29000))
	// An older AddOn's frame names no contract — the contract is re-read at
	// enqueue (the reader goroutine, in wire order): December.
	s.EnqueueBarUpdateForTest("MNQ", "1m", "", r3Bars(base.Add(8*time.Minute), 1, 29000))
	// The ACK naming March: the ring is purged on the reader goroutine.
	s.observeContract("MNQ", "MNQ 03-27", now)
	// The drain goroutine catches up.
	s.DrainBarIngestForTest()
	if n := ringHasPrice(s.barCache.Get("MNQ", "1m"), 29000); n != 0 {
		t.Fatalf("F1: %d December bar(s) queued before the March ACK reached the purged ring as live bars", n)
	}
	// March's own replay then seeds the ring — every offered March bar lands.
	s.EnqueueBarHistoricalForTest("MNQ", "1m", "MNQ 03-27", r3Bars(base, 9, 29290))
	s.DrainBarIngestForTest()
	got := s.barCache.Get("MNQ", "1m")
	if ringHasPrice(got, 29290) != 9 || ringHasPrice(got, 29000) != 0 {
		t.Fatalf("after the roll the ring must hold March's replay only; march=%d december=%d", ringHasPrice(got, 29290), ringHasPrice(got, 29000))
	}
	for _, b := range got {
		if b.Contract != "MNQ 03-27" {
			t.Fatalf("every ring entry carries its frame's own contract; got %q on %d", b.Contract, b.T)
		}
	}
}

// Defence in depth at the ring: a bar stamped with a RETIRED contract never
// survives a same-time collision with the current contract's replay, live or not.
func TestR3F1RingMergeNeverKeepsARetiredContractsBar(t *testing.T) {
	ex := []Bar{{T: 60_000, C: 29000, Source: BarSourceLive, Final: true, Contract: "MNQ 12-26"}}
	in := []Bar{{T: 60_000, C: 29290, Source: BarSourceHistorical, Contract: "MNQ 03-27"}}
	out, _ := mergeSeedKeepingFinal(ex, in)
	if len(out) != 1 || out[0].C != 29290 || out[0].Contract != "MNQ 03-27" {
		t.Fatalf("a December live bar must not win over March's replay of the same minute: %+v", out)
	}
	// Same contract: the minute as it traded still wins (unchanged rule).
	ex[0].Contract = "MNQ 03-27"
	out, _ = mergeSeedKeepingFinal(ex, in)
	if len(out) != 1 || out[0].C != 29000 {
		t.Fatalf("same contract: the live bar stays: %+v", out)
	}
}
