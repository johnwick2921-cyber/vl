package ninjatrader

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
	"vl/market"

	"vl/kernel"
	"vl/logger"
	ntwire "vl/provider/ninjatrader"
	"vl/safe"
	"vl/store"
	"vl/telemetry"
)

// WireBarPersistence (2026-08-26) — installs the closed-bar writer on the TCP
// BarCache, flushes the boot backfill (~33h in-memory history), and arms the
// nightly retention prune. Idempotent (sync.Once): every trader's Start calls
// it, only the first wires.
var wireBarPersistenceOnce sync.Once

// contractFor is the ONE place this file resolves a symbol's CURRENT contract.
// AUDIT-FIX R3 F1: it is no longer what a bar is stamped with — a bar carries
// its own frame's contract (ntwire.Bar.Contract, stamped at drain); this is
// the fallback for a bar that names none (an AddOn older than 2026-09-11) and
// the contract the rehydrate reads the store for.
//
// ROLL WAVE (2026-09-10). Source order, and the order is the point:
//  1. the AddOn's most recent `subscribed` ACK for the symbol (the hello
//     carries only build_id);
//  2. if no ACK has arrived THIS PROCESS yet (the first seconds after a boot),
//     the contract of the newest usable bar already in the store — the last
//     thing the broker told a previous process. Labelled as a fallback wherever
//     it is printed, never silently.
//  3. otherwise "" — and a writer given "" REFUSES (InsertBars), a reader given
//     "" reads nothing rather than everything. A24: no plausible value.
//
// Never a date rule. The AddOn's date rule is the defect that put two contracts
// on one tape; consulting a calendar here would rebuild it in Go.
func contractFor(bh *store.BarHistoryStore, server *ntwire.TCPServer, symbol string) (contract, source string) {
	if server != nil {
		if f, ok := server.CurrentContract(symbol); ok {
			return f.Contract, "subscribed@" + kernel.ClockCTSeconds(f.ReceivedAt)
		}
	}
	if bh != nil {
		if c, ok := bh.LatestContract(symbol); ok {
			return c, "store-fallback"
		}
	}
	return "", "none"
}

// barRowsForPersist is the persister's one mapping from a wire frame to store
// rows. It is a named function, not a loop inside the closure, so the stamp
// the callback writes can be pinned at the CALL SITE the worker actually
// invokes (A29: built is not wired). The frame's `historical` flag names the
// feed; a bar the ring has already labelled mixed (a boot minute across two
// scales) keeps that label whichever feed carried it. The 2h/4h 16:00-close
// stub is ALSO re-anchored at ring ingress (m169 DS-108 item 1); this call is
// idempotent and still corrects the historical raw-frame path, whose bars arrive
// close-stamped and bypass the ring on their way to the persister.
func barRowsForPersist(symbol, tf, contract string, historical bool, closed []ntwire.Bar) []store.BarHistoryDB {
	feedSrc := store.BarSourceLive
	if historical {
		feedSrc = store.BarSourceHistorical
	}
	rows := make([]store.BarHistoryDB, 0, len(closed))
	for _, b := range closed {
		// AUDIT-FIX R3 F1: a bar carries its FRAME's contract from the drain
		// (ntwire.Bar.Contract); `contract` is only the fallback for a bar that
		// names none (a caller outside the drain path).
		c := contract
		if bc := strings.TrimSpace(b.Contract); bc != "" {
			c = bc
		}
		bs := feedSrc
		if b.Source == ntwire.BarSourceMixed {
			bs = store.BarSourceMixed
		} else if !historical && !b.Final {
			// m416: the wall clock says closed, the AddOn never said final — the
			// last forming snapshot. Stored correctable, never as sacred live.
			bs = store.BarSourceLivePartial
		}
		rows = append(rows, store.BarHistoryDB{
			Symbol: symbol, TF: tf, OpenTimeMs: kernel.ReanchorCMEStub(tf, b.T),
			O: b.O, H: b.H, L: b.L, C: b.C, V: b.V,
			Convention: market.StampConvention(tf),
			Contract:   c,
			Source:     bs,
		})
	}
	return rows
}

// barsMissingContract reports whether any bar names no frame contract (an
// AddOn older than 2026-09-11, or a bar that never passed the drain).
func barsMissingContract(bars []ntwire.Bar) bool {
	for _, b := range bars {
		if strings.TrimSpace(b.Contract) == "" {
			return true
		}
	}
	return false
}

// persistReport carries the outcome of the persister's last call to a caller
// that must know whether the write landed (m426). A nil report is a no-op.
type persistReport struct {
	ok  bool
	why string
}

func (r *persistReport) set(ok bool, why string) {
	if r != nil {
		r.ok, r.why = ok, why
	}
}

// newBarPersister builds THE persister closure WireBarPersistence installs
// (GAP-BACKFILL 2026-10-14: lifted out of the sync.Once, unchanged except for
// the hole report after a live write, so a production-call-site test can drive
// this exact closure against its own wire and store). server() is the wire the
// closure reads verdicts and contracts from.
//
// m426: the optional rep receives the OUTCOME of the last call (the persister's
// signature is fixed by ntwire.SetBarPersister and returns nothing). Only the
// m424 break flusher passes one; the frame-ingest call site is unchanged.
func newBarPersister(bh *store.BarHistoryStore, server func() *ntwire.TCPServer, rep ...*persistReport) func(historical bool, symbol, tf string, bars []ntwire.Bar) {
	var out *persistReport
	if len(rep) > 0 {
		out = rep[0]
	}
	return func(historical bool, symbol, tf string, bars []ntwire.Bar) {
		out.set(false, "")
		srv := server()
		// BAR-SOURCE WAVE — a LIVE frame is the moment the ring has judged
		// the replay it holds; release or discard the held replay rows for
		// this key FIRST, before this frame's own closed bars (which may be
		// none: a bar_update for the current minute is not closed yet, and
		// the verdict must not wait for the next one).
		if !historical && srv != nil {
			checked, offScale := srv.BarCache().SeedVerdict(symbol, tf)
			barReplayHold.resolve(symbol, tf, checked, offScale, bh.InsertBars)
		}
		closed := ntwire.ClosedBarsOnly(bars, tf, time.Now().UnixMilli())
		if historical {
			// BAR-TRUTH 2026-08-28: replay frames arrive CLOSE-stamped -
			// apply the cache's open-stamp conversion (the 2499/2500 mismatch root cause).
			closed = ntwire.OpenStampBars(closed, tf)
		}
		if len(closed) == 0 {
			out.set(true, "")
			return
		}
		// AUDIT-FIX R3 F1 — every bar is stamped with the contract ITS FRAME
		// named (bar frames carry `contract`, VLBarsSubscriptionManager.cs; the
		// drain stamps it on each bar, ntwire.Bar.Contract). The contract
		// current NOW — at this flush, up to 300 ms and possibly a roll ACK
		// after the frame — is consulted only for a bar that names none (an
		// AddOn older than 2026-09-11), exactly as before.
		contract, src := "", "frame"
		if barsMissingContract(closed) {
			contract, src = contractFor(bh, srv, symbol)
			if contract == "" {
				logger.Warnf("bars: persist %s %s SKIPPED %d bar(s) — no contract has been named this process and the store holds none; a bar on an unknown price scale is not written (roll wave)", symbol, tf, len(closed))
				out.set(false, "no contract known")
				return
			}
		}
		if src == "store-fallback" {
			logger.Warnf("bars: persist %s %s stamping %d bar(s) as %s from the STORE FALLBACK — no subscription ACK yet this process", symbol, tf, len(closed), contract)
		}
		// BAR-SOURCE WAVE — the `historical` flag this callback has always
		// received is now RECORDED, not discarded. A bar the ring labelled
		// mixed (a boot minute across two scales) keeps that label.
		rows := barRowsForPersist(symbol, tf, contract, historical, closed)
		if historical {
			// AN UNVERIFIED REPLAY IS NOT THE RECORD. Held until the first
			// live bar lets the ring judge its scale; see replayHold.
			barReplayHold.add(symbol, tf, rows)
			out.set(true, "")
			return
		}
		if err := bh.InsertBars(rows); err != nil {
			logger.Warnf("bars: persist %s %s failed: %v (never blocks the loop)", symbol, tf, err)
			out.set(false, err.Error())
			return
		}
		out.set(true, "")
		// GAP-BACKFILL (2026-10-14) — a live 1m bar that lands after a run of
		// missing open minutes opens a HOLE, and the tracker re-requests NT8's
		// history for it on its own schedule (bar_holes.go).
		barHoles.Load().observeLive(symbol, tf, rows[len(rows)-1].Contract, rows)
		// m467: a live bar of a closed period the AddOn never finalised is
		// re-asked of NT8, so its final bar can replace the snapshot.
		noteLivePartials(barRepairs.Load(), rows)
	}
}

// WireBarPersistence attaches the store to the bar feed. st == nil → no-op.
func WireBarPersistence(st *store.Store) {
	if st == nil {
		return
	}
	wireBarPersistenceOnce.Do(func() {
		bh := st.BarHistory()
		// W-BARS-CONTRACT-KEY — the key migration's report is printed HERE,
		// where the owner reads boot lines; every figure on it is read back
		// from the table. A failed key migration is fail-open (the report's
		// Err) and the store keeps writing on the legacy key; only a failure
		// of the table setup itself disables persistence, as before.
		rep, err := bh.MigrateWithReport(time.Now())
		if err != nil {
			logger.Warnf("bars: migrate failed: %v (persistence disabled)", err)
			return
		}
		if rep.Err != nil {
			logger.Errorf("%s", rep.BootLine())
		} else {
			logger.Infof("%s", rep.BootLine())
		}
		serverFn := func() *ntwire.TCPServer { s, _ := getOrStartTCPServer(); return s }
		// GAP-BACKFILL (2026-10-14) — the bar-hole tracker: fed by the persister
		// below, scheduled by its own loop (started below, once the wire server
		// is BOUND — the ticker never touches the singleton accessor), read by
		// /api/health.
		holes := newBarHoleTracker(bh, barHolesServer.Load)
		barHoles.Store(holes)
		logger.Infof("%s", holes.bootLine())
		// m467 — the bar-repair driver: what lives below the hole threshold.
		repair := newBarRepairDriver(holes.wire, repairResolver(bh, func() *ntwire.BarCache {
			if s := barHolesServer.Load(); s != nil {
				return s.BarCache()
			}
			return nil
		}), holes.minGap)
		holes.repair = repair
		barRepairs.Store(repair)
		logger.Infof("%s", repair.bootLine())
		logger.Infof("%s", holes.auditBootLine())
		ntwire.SetBarPersister(newBarPersister(bh, serverFn))
		// Boot backfill + prune loop: the singleton server starts lazily on the
		// first trader load; poll for it briefly, then flush the cache. The
		// AddOn's bars_historical replay lands a few seconds after our restart,
		// so retry while the flush stays empty.
		safe.GoNet("nt8-bar-backfill", "", func() {
			for i := 0; i < 90; i++ {
				server, err := getOrStartTCPServer()
				if err == nil && server != nil && server.BarCache() != nil {
					// GAP-BACKFILL — bind the server the tracker sends on, ONCE,
					// then start its schedule. A 15 s ticker that re-read the
					// singleton turned the accessor's unsynchronized test seam
					// into a periodic data race (CI -race, api package).
					barHolesServer.Store(server)
					// release #55 (integrator): the data-truth checks (m446) read the
					// ring and the store, both reachable from here on.
					WireDataTruthChecks(bh, server)
					safe.GoNet("nt8-bar-holes", "", holes.run)
					// m467: repairs run on their own schedule, and every
					// cross_frame mismatch / ring partial replacement reaches them.
					wireCrossFrameRepair(repair, func(sym string) string {
						if f, ok := server.CurrentContract(sym); ok {
							return f.Contract
						}
						return ""
					})
					server.BarCache().OnPartialReplaced(func(sym, tf string, n int) {
						telemetry.IncRingPartialReplaced(n)
						logger.Infof("🧰 bar repair: a replay REPLACED %d never-finalised live %s %s ring bar(s) with NT8's closed bar (same price scale; final live bars are never replaced)", n, sym, tf)
					})
					safe.GoNet("nt8-bar-repair", "", repair.run)
					safe.GoNet("nt8-bar-gap-audit", "", holes.runAudit)
					// m424 — session-final bar flush + closed-market replay-hold settle.
					rep := &persistReport{}
					bf := newBreakFlusher(server.BarCache, newBarPersister(bh, serverFn, rep), bh, rep) // the same closure type a frame reaches
					safe.GoNet("nt8-bar-break-flush", "", bf.run)
					backfilled := backfillBars(bh, server)
					if backfilled == 0 {
						// Cache still empty (replay in flight) — retry a few
						// times; the live persister catches bars regardless.
						for r := 0; r < 20 && backfilled == 0; r++ {
							time.Sleep(15 * time.Second)
							backfilled = backfillBars(bh, server)
						}
					}
					// BARS HORIZON (2026-09-09) — the replay has landed, so the
					// EMPTY arm may speak, and the depth line can report what
					// the ring ACTUALLY holds rather than a cold cache.
					noteBarHorizonBackfillLanded()
					// D3 — REHYDRATE THE RING FROM THE STORE, alongside the
					// AddOn's seed. `now` is taken HERE, at the boot entry
					// point, and handed down (A28).
					//
					// ORDERING (fixed in review, 2026-09-09): this runs BEFORE
					// the afterBackfillHook, because that hook prints the
					// "📊 bars after backfill" line AND the BarResolver behind it
					// picks nt8 vs nt8_agg vs own1m from what the cache can
					// reach. Running the rehydrate afterwards left the
					// best-known boot line describing a ring the bot no longer
					// had — two lines about the same instant, and the older,
					// more-read one wrong.
					rehydrateRingFromStore(bh, server, time.Now()) // #55 m449: the BOOT entry; it also opens the data-truth seed edge
					// ROLL WAVE (D5) — when the AddOn names a NEW contract, the
					// server has already purged the ring; reseed it from the
					// store for the new contract only, and say so ONCE where
					// the owner will see it. Registered here so it runs with
					// the same store handle the boot rehydrate used.
					// BAR-SOURCE WAVE — when the first live bar shows the replay
					// on a different scale, the ring has dropped its historical
					// seed; refill it from the store, whose live rows the upsert
					// rule now protects, and say so ONCE where the owner sees it.
					// 101 D1'(2): a scale check that could not be made because its
					// only reference was not adjacent is SAID, once per reference,
					// with both ages (A9) — never silently skipped. The seed stays;
					// the check stays armed; the replay's rows stay held from the
					// store until an adjacent pair can judge them.
					ntwire.OnScaleCheckSkip(func(sk ntwire.ScaleCheckSkip) {
						logger.Warnf("🕳 scale check SKIPPED for %s %s at %s: the only reference bar is %s old (replay tail %s, live bar %s) — not adjacent, so a time gap is not judged as a scale gap; seed kept, check stays armed, replay rows held from the store (101 D1' 2026-09-16)",
							sk.Symbol, sk.Timeframe, kernel.ClockCTSeconds(sk.At), sk.ReferenceAge.Truncate(time.Minute),
							kernel.ClockCTSeconds(time.UnixMilli(sk.ReferenceT)), kernel.ClockCTSeconds(time.UnixMilli(sk.LiveT)))
					})
					ntwire.OnScaleMismatch(func(m ntwire.ScaleMismatch) {
						// 101 D1'(3), narrow form: COUNT the break (A11 reads it
						// onto the summary line) and SAY what the ring is now —
						// the store rehydrate below is 1m-only by the owner's
						// 2026-09-09 condition, so every other timeframe is
						// live-only until NT8's next full replay. That sentence
						// is the difference between a thin chart that is
						// explained and one that is a surprise.
						telemetry.IncScaleBreakDrop(m.HistoricalDropped)
						// (3a) [O "I want full data", 2026-09-16] — ask NT8 for the
						// window again. The AddOn rebuilds its BarsRequest on a repeat
						// subscribe; the reply is bars_historical with ≈bars_back per
						// tf, judged by the ring like any replay. Rate-limited per
						// symbol and refused while the feed is down; a refusal is
						// WARNed with its reason, never silent (A9).
						rerr := server.RequestHistoryReplayAt(m.Symbol, time.Now())
						if rerr != nil {
							if errors.Is(rerr, ntwire.ErrHistoryReplaySpent) {
								logger.Errorf("🚨 P0 — second scale break this boot — replay on another contract, restart the AddOn (%s %s: NT8 NOT re-asked; the ring keeps its live bars + the store refill below, entered replay-grade): %v", m.Symbol, m.Timeframe, rerr)
							} else {
								logger.Warnf("🧯 history replay NOT re-requested for %s after the %s scale break: %v", m.Symbol, m.Timeframe, rerr)
							}
						}
						rehydrateRingFromStoreWith(bh, server, time.Now(), true)
						srcCensus, _ := bh.SourceCensus(m.Symbol)
						refill := scaleBreakRefillTxt(m.Timeframe, rerr)
						events, bars := telemetry.ScaleBreakCounts()
						logger.Errorf("🚨 P0 — REPLAY AND LIVE ARE ON DIFFERENT PRICE SCALES for %s %s at %s: last replay close %.2f, first live close %.2f, delta %.2f pts (> %.2f%% of price). %d historical bars DROPPED from the ring; %s; the straddling bar is labelled mixed and no reader takes it. scale-break drops since boot: %d event(s), %d bar(s). bars by source now %v. (bar-source wave 2026-09-10; adjacency guard 101 2026-09-16)",
							m.Symbol, m.Timeframe, kernel.ClockCTSeconds(m.At), m.LastHistoricalC, m.FirstLiveC, m.DeltaPts, ntwire.ScaleMismatchPct*100, m.HistoricalDropped, refill, events, bars, srcCensus)
					})
					ntwire.OnContractRoll(func(symbol, from, to string, at time.Time) {
						safe.GoNet("nt8-contract-roll", "", func() {
							// Let the AddOn's post-subscribe replay land first —
							// the ring must not be cold when the reseed reads
							// AllPairs(), and the replay is the new contract's
							// own history.
							time.Sleep(5 * time.Second)
							rehydrateRingFromStoreWith(bh, server, time.Now(), true)
							census, _ := bh.ContractCensus(symbol)
							logger.Errorf("🚨 P0 — CONTRACT ROLLED %s → %s at %s: the ring was purged and reseeded from the store for %s only; bars by contract now %v. Levels seated on %s are on the retired scale and will re-seat on the next planner read. (roll wave 2026-09-10)",
								from, to, at.Format("2006-01-02 15:04:05 MST"), to, census, from)
						})
					})
					// R1 (2026-09-02) — the boot 📊 bars line ran before this
					// replay landed, so it reported own1m for every TF on a
					// cold cache. Now that the pantry is in, say what the
					// resolver can ACTUALLY reach.
					fireAfterBackfillHook()
					logger.Infof("%s", barHorizonBootLine(server.BarCache(), time.Now()))
					safe.GoNet("nt8-bar-prune", "", func() { pruneLoop(bh) })
					return
				}
				time.Sleep(time.Second)
			}
			// P23-6 (UI-GUIDE rescan): getOrStartTCPServer binds on its FIRST
			// call (sync.Once) and caches a bind failure for the life of the
			// process, so no later poll could succeed and no frame can reach
			// the persister — no hole can be detected either. Say that the
			// tracker is not running, loudly, instead of only "backfill".
			logger.Errorf("bars: TCP server never came up — boot backfill skipped, and the 🕳 bar-hole tracker is NOT running (no NT8 wire in this process: no bar reaches the store, no hole is detected or re-requested); /api/health bars_holes stays [] — a restart with the NT8 port free is the fix")
			telemetry.RecordError("", "bar_hole_tracker_not_running", "TCP server never came up within 90 polls (bind error cached for the process)", telemetry.CostNone)
		})
	})
}

// backfillBars flushes every closed bar the cache already holds (idempotent —
// INSERT OR IGNORE) and logs the spec boot line. Returns the flushed count so
// the caller can retry while the AddOn's bars_historical replay is still
// arriving (the cache is empty for the first seconds after a Go restart).
// The 2h/4h 16:00-close stub is also re-anchored at ring ingress; this call is
// idempotent, so a bar the ring already re-anchored is left as-is (m169 DS-108
// item 1).
func backfillBars(bh *store.BarHistoryStore, server *ntwire.TCPServer) int {
	now := time.Now().UnixMilli()
	total, held := 0, 0
	for _, pair := range server.BarCache().AllPairs() {
		closed := ntwire.ClosedBarsOnly(server.BarCache().Get(pair[0], pair[1]), pair[1], now)
		contract, src := contractFor(bh, server, pair[0])
		if contract == "" {
			logger.Warnf("bars: backfill %s %s SKIPPED %d bar(s) — no contract named yet (roll wave)", pair[0], pair[1], len(closed))
			continue
		}
		if src == "store-fallback" {
			logger.Warnf("bars: backfill %s %s stamping as %s from the STORE FALLBACK", pair[0], pair[1], contract)
		}
		rows := make([]store.BarHistoryDB, 0, len(closed))
		for _, b := range closed {
			// BAR-SOURCE WAVE — the ring stamped each bar at Seed/Upsert; the
			// backfill carries that through. A ring bar with no source is a
			// programming error and is refused by InsertBars rather than guessed.
			c := contract
			if bc := strings.TrimSpace(b.Contract); bc != "" {
				c = bc // AUDIT-FIX R3 F1: the bar's own frame contract
			}
			rows = append(rows, store.BarHistoryDB{Symbol: pair[0], TF: pair[1], OpenTimeMs: kernel.ReanchorCMEStub(pair[1], b.T),
				O: b.O, H: b.H, L: b.L, C: b.C, V: b.V, Convention: market.StampConvention(pair[1]),
				Contract: c, Source: b.Source})
		}
		// BAR-SOURCE WAVE — the boot ring is the AddOn's replay. It is HELD,
		// not written: the store learns it only after the first live bar has
		// let the ring judge its scale (replayHold). Bars the ring already
		// holds as live or mixed are written now.
		var write, hold []store.BarHistoryDB
		for _, r := range rows {
			if r.Source == store.BarSourceHistorical {
				hold = append(hold, r)
			} else {
				write = append(write, r)
			}
		}
		if len(hold) > 0 {
			barReplayHold.add(pair[0], pair[1], hold)
			held += len(hold)
		}
		if len(write) > 0 {
			if err := bh.InsertBars(write); err != nil {
				logger.Warnf("bars: backfill %s %s failed: %v", pair[0], pair[1], err)
				continue
			}
			total += len(write)
		}
	}
	pairs, _ := bh.SymbolTFCount()
	count, _ := bh.Count()
	logger.Infof("📦 bars: persisting %d symbol×tf retention=%dd rows=%d (backfilled %d live/mixed · %d replay row(s) HELD until the first live bar judges their scale)",
		pairs, store.BarRetentionDays(), count, total, held)
	// The caller retries while nothing landed; a held replay HAS landed.
	return total + held
}

// pruneLoop runs the retention prune + the NIGHTLY INTEGRITY CHECK (F5,
// 2026-08-27) at boot and then daily: duplicate natural-key groups must be 0
// and only tf='1m' may be stored (aggregates derive on read). WARN on drift.
func pruneLoop(bh *store.BarHistoryStore) {
	integrityCheck := func() {
		dups, tfs, total, err := bh.BarsIntegrity()
		if err != nil {
			logger.Warnf("bars: integrity check failed: %v", err)
			return
		}
		// W-BARS-CONTRACT-KEY — a minute held by two contracts is a roll
		// overlap, counted separately and READ; it is expected after a roll
		// and impossible on the legacy key.
		overlaps, oerr := bh.RollOverlaps()
		overlapTxt := "n/a"
		if oerr == nil {
			overlapTxt = fmt.Sprintf("%d", overlaps)
		}
		if dups > 0 {
			logger.Warnf("🚨 bars integrity DRIFT: dups=%d tfs=%v total=%d roll_overlaps=%s (expected dups=0) — replay/calibration readers must not trust stored aggregates", dups, tfs, total, overlapTxt)
			return
		}
		logger.Infof("✅ bars integrity OK: dups=0 tfs=%v total=%d roll_overlaps=%s (minutes held by two contracts; expected after a roll)", tfs, total, overlapTxt)
	}
	pruneOnce := func() {
		// BAR-SOURCE WAVE 2026-09-02 — retention is PER TF. The old single
		// cutoff was TF-blind and would have deleted the 383 weekly bars back
		// to 2019 on the first nightly prune after they were persisted.
		byTF, err := bh.PruneByTF(time.Now())
		if err != nil {
			logger.Warnf("bars: prune failed: %v", err)
			return
		}
		for tf, n := range byTF {
			logger.Infof("🧹 bars: pruned %d %s rows older than %dd (per-TF retention)", n, tf, store.RetentionDaysFor(tf))
		}
	}
	pruneOnce()
	integrityCheck()
	t := time.NewTicker(24 * time.Hour)
	defer t.Stop()
	for range t.C {
		pruneOnce()
		integrityCheck()
	}
}

// afterBackfillHook lets the trader layer print its post-backfill lines (the
// R1 "📊 bars after backfill", the 📈 regime input window, the 🧮 planner
// tape) without this package importing it.
//
// ORDER MUST NOT MATTER (2026-09-16 15:32 CT, boot of c6579347): the trader
// installs this hook at load; the backfill goroutine checked it at 15:32:03,
// found nil, and the trader installed it at 15:32:05 — three boot lines gone,
// silently. The earlier atomic.Value was a mailbox with no memory of the
// event. Now: whichever side arrives second fires the hook, exactly once, under
// one mutex — no window between "checked nil" and "installed".
var (
	afterBackfillMu     sync.Mutex
	afterBackfillFn     func()
	afterBackfillLanded bool
	afterBackfillFired  bool
)

// SetAfterBackfillHook installs the callback. If the backfill has ALREADY
// landed and nothing has fired yet, it fires now. Later registrations replace
// the callback but never re-fire it.
func SetAfterBackfillHook(fn func()) {
	afterBackfillMu.Lock()
	afterBackfillFn = fn
	run := fn != nil && afterBackfillLanded && !afterBackfillFired
	if run {
		afterBackfillFired = true
	}
	afterBackfillMu.Unlock()
	if run {
		fn()
	}
}

// fireAfterBackfillHook marks the event landed and fires the hook if one is
// installed and it has not fired yet.
func fireAfterBackfillHook() {
	afterBackfillMu.Lock()
	afterBackfillLanded = true
	fn := afterBackfillFn
	run := fn != nil && !afterBackfillFired
	if run {
		afterBackfillFired = true
	}
	afterBackfillMu.Unlock()
	if run {
		fn()
	}
}

func resetAfterBackfillHookForTest() {
	afterBackfillMu.Lock()
	afterBackfillFn, afterBackfillLanded, afterBackfillFired = nil, false, false
	afterBackfillMu.Unlock()
}

// ── D3 — THE RING REHYDRATES FROM THE STORE ON BOOT ─────────────────────────
// (owner-authorised expansion, wave BARS HORIZON 2026-09-09)
//
// A Go restart drops the ring to the AddOn's 2000-bar seed
// (defaultAutoBarsBack) while the persisted `bars` table holds 21 days
// (measured 2026-09-09: MNQ 1m 20,043 rows back to 2026-08-19 10:00 CT). The
// ring climbs back to 2500 across a session because SeedHistorical MERGES —
// and then the next restart shortens the horizon again. Nothing ever
// rehydrated it.
//
// This runs ALONGSIDE the AddOn's seed, immediately after the replay lands, and
// it deliberately touches nothing else: not the AddOn, not the subscription,
// not the backfill.
//
// EVERY CONSTRAINT IS ENFORCED BY RehydrateOlder, not here:
//   - it MERGES (mergeBarsByTime, the same discipline SeedHistorical uses);
//   - it never replaces a live bar with a stale one (older-only, existing wins);
//   - it is bounded by the ring's own maxBars;
//   - it is a NO-OP on a cold key, so a dead feed can never be made to look alive.
//
// EVERY SUBSCRIBED TIMEFRAME — OWNER RULING 2026-09-16, direct: "i want fuull
// data". It supersedes condition (a) below; conditions (b), (c) and (d) stand
// and are what keep the regime input where it was. The four guards are on
// pairsToRehydrate. What follows is the 09-09 ruling and its measurement,
// kept because they are the reason guard (ii) stamps every store row as
// replay-grade rather than trusting an aggregate as a live bar.
//
// 1m ONLY — OWNER CONDITION (a), RULING 2026-09-09 18:18 CT — SUPERSEDED.
//
//	"RULING on D3: the regime input MAY change. Rehydrating the ring from the
//	 store changes what RVBaseline is fed — and what it is fed today is 41
//	 hours labelled as 20 days. A regime value computed on a shorter window
//	 than its name is the defect; correcting the window is not a scope
//	 violation, it is the fix. A31 forbids changing the RULE, not correcting
//	 the INPUT the rule was promised."
//
// The first cut rehydrated EVERY (symbol, timeframe) pair the cache held. That
// deepened the 5m ring from the AddOn's ~2000-bar seed to the 2500 cap, and
// min5Long (auto_trader_planner.go) was the ONE production ring read above
// 2000 — so it moved a REGIME input using NT8's own 5m aggregates. MEASURED on
// the live store, MNQ, kernel.RVBaselineFrom5mDays(·, 20, 5):
//
//	stored 5m, newest 2000 rows → 0.876371 over 7 complete session-days
//	stored 5m, newest 2500 rows → 0.884746 over 9 complete session-days
//	1m tape 12000 → agg 5m 2400 → 0.893543 over 9 complete session-days
//
// The last two cover the SAME nine days and disagree by 0.9%: the stored 5m
// rows do not agree with their own 1m constituents (store/bar_history.go's
// migration once deleted every non-1m row for exactly that reason). So the
// rehydrate takes the 1m rows ONLY — the feed's own closed bars, the tape every
// other series is aggregated FROM — and the deeper regime window is served from
// that 1m tail instead (owner condition (b): ResolveRVBaselineTape,
// trader/regime_input_window.go). The non-1m rings keep exactly what the AddOn
// seeded, exactly as before the wave.
//
// THIS WAVE DOES MOVE COMPUTED VALUES, AND THE REPORT NAMES THEM. Claiming
// otherwise while the boot line shows a change is class 82. What moves:
// RVBaseline / RVBaselineDays (7 → 9 complete session-days), and — through the
// D2 1m store splice, not through this rehydrate — CompletedWeekCount (0 → 2)
// and WeeklyShadowRefs (1 → 3). The RULE (kernel.RVBaselineFrom5mDays) is
// byte-for-byte unchanged and pinned so by an E7 golden.
//
// m134 / m149 (2026-10-21) — the "non-1m rings keep exactly what the AddOn
// seeded" line above is now STALE for the epoch-aligned aggregate TFs
// (3m/5m/15m/30m/1h): those are REBUILT from the stored 1m tape by time-UNION
// (RehydrateUnion), so their OLDER end now comes from 1m aggregates, not from
// the AddOn seed or the store's native rows for that TF. That MOVES the same
// computed values the 09-09 measurement named — min5Long and RVBaseline are
// served from 1m-derived 5m now (condition (b) ResolveRVBaselineTape), so the
// measured 0.9% disagreement between stored-5m and 1m-agg-5m is the reason this
// is the CORRECT source, not a regression. Native rows still extend the older
// end beyond the 1m retention (m149 P2).
//
// A10: a failed store read WARNs and boot continues. Nothing here gates,
// refuses, blocks or blanks.
func rehydrateRingFromStore(bh *store.BarHistoryStore, server *ntwire.TCPServer, now time.Time) {
	rehydrateRingFromStoreWith(bh, server, now, false)
	// #55 m449: the boot seed step is done (the AddOn replay was waited for, the
	// ring rehydrated), however it ended - only NOW may the data-truth checks
	// judge the ring. A replay that never came is judged (loudly, after the
	// trader's boot grace) rather than waited on forever. The roll / scale-break
	// reseeds call rehydrateRingFromStoreWith directly and do not move this edge.
	MarkDataTruthSeeded()
}

// rehydrateRingFromStoreWith is the body; reseeded=true marks a roll-driven
// run so the boot line can distinguish "seeded at boot" from "reseeded on roll".
func rehydrateRingFromStoreWith(bh *store.BarHistoryStore, server *ntwire.TCPServer, now time.Time, reseeded bool) {
	if bh == nil || server == nil || server.BarCache() == nil {
		logger.Warnf("🧯 ring rehydrate SKIPPED: store=%v server=%v — the ring keeps whatever the AddOn seeded",
			bh != nil, server != nil)
		return
	}
	cache := server.BarCache()
	pairs := cache.AllPairs()
	if len(pairs) == 0 {
		logger.Warnf("🧯 ring rehydrate SKIPPED: the cache holds 0 symbol×tf pairs — a COLD ring is never filled from the store (the store deepens a live tape, it never substitutes for one)")
		return
	}
	selected := pairsToRehydrate(pairs)
	skipped := len(pairs) - len(selected)
	totalAdded, deepened, failed := 0, 0, 0
	rehydrateKept, rehydrateFiltered := 0, 0
	rehydrate1mMemo := map[string][]ntwire.Bar{}
	for _, pair := range selected {
		symbol, tf := pair[0], pair[1]
		before := cache.Count(symbol, tf)
		// ROLL WAVE — the store is read for the CURRENT contract only. This
		// unfiltered LastNBars is precisely how ~2,000 September bars were
		// spliced under December ones on the 4fc670aa boot: the ring's depth is
		// bounded by how much of THIS contract exists, which is the truth.
		contract, src := contractFor(bh, server, symbol)
		if contract == "" {
			failed++
			logger.Warnf("🧯 ring rehydrate %s %s SKIPPED: no contract named and none in the store — the ring keeps the AddOn seed (%d bars)", symbol, tf, before)
			continue
		}
		// m134 (a) — RESTART CHART HOLES: the epoch-aligned aggregate TFs
		// (3m/5m/15m/30m/1h) are REBUILT from the complete stored 1m tape by
		// time-UNION, so an INTERIOR hole left by a short NT8 replay tail is
		// filled — not just the older end RehydrateOlder reaches. The 2h/4h
		// session-anchored buckets and the 1m itself keep their own store rows.
		if tfMin := rehydrateTFMinutes(tf); tfMin > 0 {
			oneMin, err := rehydrate1mBarsFor(bh, symbol, contract, reseeded, &rehydrate1mMemo)
			if err != nil {
				// m149 P2: a failed 1m read does NOT skip the native rows —
				// the older end still comes from the store's own rows.
				logger.Warnf("🧯 ring rehydrate %s %s (from 1m) FAILED: %v — native rows still rehydrate the older end", symbol, tf, err)
			} else if len(oneMin) > 0 {
				bars := ntwire.Aggregate1mToTF(oneMin, tfMin, now.UnixMilli())
				if added := cache.RehydrateUnion(symbol, tf, bars); added > 0 {
					totalAdded += added
					deepened++
					// m327 (a): the aggregate tf was REBUILT from the STORE's 1m
					// tape — the 1m store has history the boot seed may have
					// missed (a restart hole healed after the seed). Announce the
					// refill so the mentor tick re-seeds its 1m-derived state
					// (EMA9/34, trigger lines) from the healed series.
					NoteHistoryRefill(symbol, "1m", added, fmt.Sprintf("ring rehydrate %s %s from 1m (+%d union)", symbol, tf, added))
					after := cache.Get(symbol, tf)
					h := kernel.HorizonOf(barsToKlines(after, tf), tf, cache.MaxBars(), now)
					logger.Infof("🧯 ring rehydrated %s %s FROM 1M [m134 2026-10-21]: nt8=%d 1m_bars=%d total=%d/%d (+%d union — interior holes filled, live bars win on overlap) · contract=%s (%s) · %s",
						symbol, tf, before, len(oneMin), len(after), cache.MaxBars(), added, contract, src, h.Line())
				}
			}
			// m149 P2: fall through — the native stored rows extend the OLDER
			// end beyond the 1m retention, and historical_import rows are not
			// bypassed. RehydrateOlder is strictly-older, so it never disturbs
			// what the 1m union just wrote.
		}
		rows, err := bh.LastNBarsOn(symbol, tf, contract, cache.MaxBars())
		// A9 — every bar the filter kept OUT is counted, per contract, so the
		// boot line can say how much of the store was NOT this instrument.
		if all, aerr := bh.LastNBars(symbol, tf, cache.MaxBars()); aerr == nil {
			rehydrateKept += len(rows)
			rehydrateFiltered += len(all) - len(rows)
			if len(all)-len(rows) > 0 {
				logger.Infof("🧯 ring rehydrate %s %s: %d of the newest %d stored bars are NOT on %s and were filtered out (retired contract or spans-roll; kept in the store as history)",
					symbol, tf, len(all)-len(rows), len(all), contract)
			}
		}
		if err != nil {
			failed++
			logger.Warnf("🧯 ring rehydrate %s %s FAILED: %v — boot continues on the AddOn seed alone (%d bars)", symbol, tf, err, before)
			continue
		}
		if len(rows) == 0 {
			continue
		}
		// the source breakdown the boot line names [O], then guards (i)+(iii)
		storeLive, storeHist := 0, 0
		for _, r := range rows {
			switch r.Source {
			case store.BarSourceHistorical:
				storeHist++
			case store.BarSourceHistoricalImport:
				// counted by the door below
			default:
				storeLive++
			}
		}
		rows, importExcluded := rehydrateRowsFor(rows, reseeded)
		// guard (ii)
		bars := rehydrateBarsFromRows(rows)
		// m395: the 1m ring itself must fill INTERIOR holes, not only extend
		// the older end. A short NT8 replay tail at boot leaves a hole (m395:
		// 10-22 00:11→07:50 CT, 458 min) that RehydrateOlder cannot reach — the
		// store is complete, so time-union heals it. The aggregate TFs already
		// rebuild from the 1m tape above (m134); the 1m was left on the
		// older-only path and kept the hole.
		var added int
		mode := "older"
		if tf == "1m" {
			added = cache.RehydrateUnion(symbol, tf, bars)
			mode = "union"
		} else {
			added = cache.RehydrateOlder(symbol, tf, bars)
		}
		if added == 0 {
			continue
		}
		totalAdded += added
		deepened++
		// m327 (a): the 1m ring deepened from the store — the store now holds
		// 1m history the boot seed may have missed (a restart hole healed after
		// the seed). Announce the refill so the mentor tick re-seeds its
		// history-derived state (EMA9/34, trigger lines) from the healed series.
		if tf == "1m" {
			NoteHistoryRefill(symbol, "1m", added, fmt.Sprintf("ring rehydrate %s 1m (+%d %s)", symbol, added, mode))
		}
		after := cache.Get(symbol, tf)
		h := kernel.HorizonOf(barsToKlines(after, tf), tf, cache.MaxBars(), now)
		// nt8=<what the ring held from NT8 before> store_live/store_hist=<what
		// the store offered by stamp> import=<rows the DOOR refused — guard
		// (iii), counted in rehydrateRowsFor; LastNBarsOn filters only
		// mixed+off-scale and hands imports to its callers> total=<t>/cap —
		// every number READ, the [O] naming the ruling.
		logger.Infof("🧯 ring rehydrated %s %s [O 2026-09-16]: nt8=%d store_live=%d store_hist=%d (post-drop excluded=%v) import=%d (refused at the door — guard iii) total=%d/%d (+%d %s, all entered as historical — guard ii) · contract=%s (%s) · %s",
			symbol, tf, before, storeLive, storeHist, reseeded, importExcluded, len(after), cache.MaxBars(), added, mode, contract, src, h.Line())
	}
	logger.Infof("🧯 ring rehydrate done [O \"i want fuull data\" 2026-09-16]: %d of %d symbol×tf pairs deepened, +%d bars total, %d read failure(s), %d pair(s) not selected · every rehydrated row enters as historical (replay-grade to this process); the regime baseline is served from the %s tail (condition (b)) · store retention %s=%dd (the ring is the cache; the store is the horizon)",
		deepened, len(pairs), totalAdded, failed, skipped, rehydrateTimeframe, rehydrateTimeframe, store.RetentionDaysFor(rehydrateTimeframe))
	// ROLL WAVE (D6) — the contract boot line, every field read. One per
	// primary symbol the ring holds.
	seen := map[string]bool{}
	for _, pair := range selected {
		if seen[pair[0]] {
			continue
		}
		seen[pair[0]] = true
		logger.Infof("%s", contractBootLineFor(bh, server, pair[0], rehydrateKept, rehydrateFiltered, reseeded))
		// CONTRACT ROLL (fix/contract-roll-1207): orders vs bars, read.
		logger.Infof("%s", orderContractBootLineFor(server, pair[0], time.Now()))
		// 101 E1 — what NT8 delivered at subscribe, per tf, READ from the
		// server's own frame records. One line that answers "did the history
		// arrive" without leaving Go (the 09-16 diagnosis needed the NT8 log).
		logger.Infof("%s", server.HistoryAtSubscribeLineFor(pair[0]))
		if sc, err := bh.SourceCensus(pair[0]); err == nil {
			logger.Infof("%s", SourceBootLine(pair[0], sc, cache.ScaleMismatches(), ntwire.ScaleMismatchPct, barReplayHold.line(pair[0])))
		}
	}
}

// rehydrateTimeframe was the 1m-only selection of owner condition (a),
// 2026-09-09. It remains the name of the FEED-OWN timeframe (the tape every
// other series is aggregated from, the one the regime baseline is served
// from under condition (b)); it is no longer the selection.
const rehydrateTimeframe = "1m"

// rehydrate1mMax is how many stored 1m bars the 1m-rebuild reads: enough to
// cover the deepest rebuilt TF (1h → 2500×60 minutes) — the store's ~21-day
// retention (~30k minutes) is the real bound, so this is effectively "all of
// it for the current contract".
const rehydrate1mMax = 2500 * 60

// rehydrateTFMinutes maps an EPOCH-ALIGNED aggregate timeframe to its minute
// span for the 1m rebuild (m134). 1m and the session-anchored buckets
// (2h/4h/6h/8h/12h/1d/3d/1w) return 0 and keep the older-only store path —
// their anchor is not a whole-epoch multiple (4h is 17:00 CT) so they cannot
// be rebuilt by plain epoch division.
func rehydrateTFMinutes(tf string) int {
	switch tf {
	case "3m":
		return 3
	case "5m":
		return 5
	case "15m":
		return 15
	case "30m":
		return 30
	case "1h":
		return 60
	}
	return 0
}

// rehydrate1mBarsFor reads the complete stored 1m tape for one symbol once per
// pass and caches it in memo (the same 1m tape rebuilds every aggregate TF).
// Guards (i) and (iii) are applied exactly as on the older-only path; every
// row enters stamped historical (guard ii) via rehydrateBarsFromRows.
func rehydrate1mBarsFor(bh *store.BarHistoryStore, symbol, contract string, reseeded bool, memo *map[string][]ntwire.Bar) ([]ntwire.Bar, error) {
	if cached, ok := (*memo)[symbol]; ok {
		return cached, nil
	}
	rows, err := bh.LastNBarsOn(symbol, "1m", contract, rehydrate1mMax)
	if err != nil {
		return nil, err
	}
	rows, _ = rehydrateRowsFor(rows, reseeded)
	bars := rehydrateBarsFromRows(rows)
	(*memo)[symbol] = bars
	return bars, nil
}

// pairsToRehydrate is THE selection, extracted so a pin drives IT rather than a
// copy of it (class 86).
//
// OWNER RULING 2026-09-16, direct, verbatim: "i want fuull data". It
// SUPERSEDES condition (a) of 2026-09-09 ("the boot rehydrate touches 1m
// ONLY"): every subscribed timeframe is rehydrated from the store's
// current-contract rows — at boot after NT8's replay lands, and after a
// confirmed scale-break drop — under four guards enforced below and pinned:
//
//	(i)   post-drop, `historical` rows are the rejected seed's kin: excluded
//	(ii)  RING-SIDE: every store row enters the ring as historical — a store
//	      row is replay-grade to this process whatever its stamp says
//	      (vl-93's census: migration-stamped 09-26 `live`, catch-up-stamped
//	      12-26 `live`; age distinguishes neither)
//	(iii) historical_import rows never reach a planner ring (LastNBarsOn's own
//	      filter — measured, E4)
//	(iv)  deficit-only, NT8's replay wins, cap 2500 (RehydrateOlder's contract)
//
// The regime input is protected by condition (b), not by this selection:
// TestRegimeLabelUnchanged pins that the baseline did not move.
func pairsToRehydrate(pairs [][2]string) [][2]string {
	out := make([][2]string, 0, len(pairs))
	out = append(out, pairs...)
	return out
}

// rehydrateRowsFor applies guard (i): after a confirmed drop (reseeded=true)
// rows stamped `historical` are excluded — they are the rejected seed's kin;
// on the boot path they were verified in a prior boot and are kept.
func rehydrateRowsFor(rows []store.BarHistoryDB, reseeded bool) (kept []store.BarHistoryDB, importExcluded int) {
	out := make([]store.BarHistoryDB, 0, len(rows))
	for _, r := range rows {
		// guard (iii): an import never enters the ring, on either path. The
		// reader (LastNBarsOn) filters mixed+off-scale ONLY and hands imports
		// to every caller; this door is the only line that keeps them out of
		// the ring, and the boot line prints THIS count (vl-93 objection 1).
		if r.Source == store.BarSourceHistoricalImport {
			importExcluded++
			continue
		}
		// guard (i): after a confirmed drop, store-backed replay rows are
		// what the drop just judged — only live rows refill
		if reseeded && r.Source == store.BarSourceHistorical {
			continue
		}
		out = append(out, r)
	}
	return out, importExcluded
}

// rehydrateBarsFromRows applies guard (ii): EVERY row enters the ring stamped
// historical. The scale check, the merge and the persister then treat it as
// the replay it is to this process — never as a sacred live bar.
//
// Final is left false on rehydrated bars (it predates the m134 wave): the
// AddOn's Final proof is a LIVE-boundary fact this process has not witnessed
// for a stored row, so a rehydrated bar is "unproven closed", never "closed".
func rehydrateBarsFromRows(rows []store.BarHistoryDB) []ntwire.Bar {
	bars := make([]ntwire.Bar, 0, len(rows))
	for _, r := range rows {
		bars = append(bars, ntwire.Bar{T: r.OpenTimeMs, O: r.O, H: r.H, L: r.L, C: r.C, V: r.V, Source: ntwire.BarSourceHistorical, Contract: r.Contract}) // R3 F1: the row's own contract
	}
	return bars
}

// scaleBreakRefillTxt is the P0 line's account of what the ring holds for the
// broken timeframe after the drop, and whether NT8 was asked again. Under [O]
// "i want fuull data" (2026-09-16) EVERY timeframe refills from the store's
// live rows (3b, entered replay-grade — guard ii); the 1m-only "LIVE-ONLY
// UNTIL NT8's NEXT FULL REPLAY" literal of the 09-09 condition is retired
// here with it. The re-ask (3a) is once per boot; a refusal names its reason.
func scaleBreakRefillTxt(tf string, reask error) string {
	refill := tf + " ring = live bars + the store's live rows (entered replay-grade)"
	switch {
	case reask == nil:
		return refill + "; NT8 re-asked for its full replay (1/1 this boot)"
	case errors.Is(reask, ntwire.ErrHistoryReplaySpent):
		return refill + "; NT8 NOT re-asked — second break this boot, restart the AddOn"
	default:
		return refill + "; NT8 NOT re-asked (" + reask.Error() + ")"
	}
}
