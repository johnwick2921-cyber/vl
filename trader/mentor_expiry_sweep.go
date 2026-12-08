package trader

import (
	"fmt"
	"strings"
	"time"

	"vl/store"
	ntTrader "vl/trader/ninjatrader"
)

// ── P2-C (live audit 2026-12-07) — EXPIRED ONE-CANDLE ENTRIES FILLED LATE ────
//
// WHAT HAPPENED. armed_orders 2741/2742 (PLH short, 5 MNQ each, two traders)
// were authored at 00:04:00 CT with expiry 06:04:59.999 UTC — the close of the
// next 1m candle. No cancel was ever sent and both filled at 06:05:21 UTC, 21 s
// after the setup was dead. 2785/2786 filled 2.1 s after their expiry. 18 of
// 200 expiry cancels went out 19-61 s late.
//
// WHY. Two holes, one behind the other:
//
//  1. The expiry was read on the WALL CLOCK. The evaluator ticks the candle
//     whose close IS the expiry the moment NT8's FINAL frame lands, and the
//     placement pass right behind it asks "now >= expiry_ms?" — but the FINAL
//     can land up to ~0.1 s before the candle's close on this PC's clock
//     (measured: arrival − close from −81 ms to +675 ms over 408 "mentor eval
//     latency" lines, vl_2026-12-06.log; the 01:59:59 stamp of the 12-07 tick
//     only LOOKS 1 s early because the log truncates to whole seconds; 382
//     backward clock steps on /api/health are context). now < expiry by tens
//     of ms, so the pass kept the order.
//  2. Nothing came back for it. The 5 s cadence (mentorPlacementDue) wakes
//     only for an UNPLACED arm; a WORKING one waited for the next FINAL bar
//     (60 s) or the 2-minute scan. Hence 19-61 s.
//
// THE FIX — one expiry clock, and a sweep that reads it:
//
//   - armExpiryClockMs: the later of the wall clock and the close of the
//     newest 1m bar the mentor evaluator has ticked (mentorBarClockMs). The
//     expiry IS a bar close, so once that bar has been ticked the order is
//     expired whatever this box's clock says. The bar half is written AFTER
//     the tick's keep/cancel dispatch, so an ISB the evaluator keeps (ExtendArm
//     moves expiry_ms first) is never cancelled by its own bar (the release #22
//     P1-1 ordering, unchanged). A bar close more than mentorBarClockMaxLead
//     ahead of the wall clock is not trusted (a mis-stamped bar must not expire
//     every order at once).
//   - mentorExpirySweepPass, on the event loop every mentorExpirySweepCadence
//     (1 s): a WORKING (placed) mentor entry past its expiry is cancelled even
//     when no pass would otherwise run. Its clock is the bar clock or the wall
//     clock minus mentorExpiryWallGrace (2 s): when the candle's FINAL frame is
//     late the evaluator still gets the first word on a keep (P1-1), and the
//     order is cancelled ~2-3 s after its expiry instead of waiting a minute.
//
// WHAT IT NEVER DOES. It cancels the ENTRY only — the cancel goes through
// cancelSafetyFor (the book must show the entry itself resting; children
// without an entry is a FILLED arm and is refused, 2026-09-06 23:37:02) and
// the AddOn's cancel_order touches the entry and never a bracket leg (D1
// 2026-09-07). A FILL RACING THE CANCEL WINS: the sweep drains queued
// order_updates under armedPassMu BEFORE it reads the ledger, so a fill that
// already arrived makes the row filled and it is never cancelled; a fill that
// lands after the cancel went out finds the row cancel_pending (non-terminal)
// and the fill path books it filled, materializes the position and registers
// the exit drive, and the bracket NT8 attached on that fill stands.

// mentorExpiryWallGrace is how long past an expiry the 1 s sweep waits for the
// candle's FINAL frame before it cancels on the wall clock alone (the bar
// clock cancels at once). 99.8 % of the live ticks on 12-06/07 landed inside
// the closing second (1509 at :00, 6 at :59, 22 at :01, 2 later).
const mentorExpiryWallGrace = 2 * time.Second

// mentorBarClockMaxLead bounds how far ahead of the wall clock a ticked bar's
// close may be and still count as the expiry clock. Review P3 (2026-12-08): it
// was a minute, which did NOT catch the one failure it exists for — a bar clock
// ONE bar ahead (a forming bar treated as closed) leads by ~59.98 s at
// production timing and expired every one-candle arm the tick authored. The
// measured live lead is ≤ 81 ms (408 eval-latency lines, 12-06/07); 5 s is
// ~60x that and still an order of magnitude under one bar.
const mentorBarClockMaxLead = 5 * time.Second

// mentorExpirySweepCadence is the event loop's expiry-sweep tick (a package var
// so the event-loop pin can shorten it; production leaves it at 1 s).
var mentorExpirySweepCadence = time.Second

// noteMentorBarClock advances the bar half of the expiry clock (monotonic).
func (at *AutoTrader) noteMentorBarClock(closeInstantMs int64) {
	for {
		cur := at.mentorBarClockMs.Load()
		if closeInstantMs <= cur {
			return
		}
		if at.mentorBarClockMs.CompareAndSwap(cur, closeInstantMs) {
			return
		}
	}
}

// mentorBarClockAt returns the bar clock when it may be read against the wall
// clock nowMs, else 0 (never ticked, or a close too far in the future).
func (at *AutoTrader) mentorBarClockAt(nowMs int64) int64 {
	b := at.mentorBarClockMs.Load()
	if b <= 0 || b-nowMs > mentorBarClockMaxLead.Milliseconds() {
		return 0
	}
	return b
}

// armExpiryClockMs is the EXPIRY CLOCK the armed pass compares expiry_ms with:
// the later of the wall clock and the newest ticked bar's close.
func (at *AutoTrader) armExpiryClockMs(now time.Time) int64 {
	n := now.UnixMilli()
	if b := at.mentorBarClockAt(n); b > n {
		return b
	}
	return n
}

// mentorSweepClockMs is the 1 s sweep's clock: the bar clock, or the wall clock
// held back by mentorExpiryWallGrace, whichever is later.
func (at *AutoTrader) mentorSweepClockMs(now time.Time) int64 {
	n := now.UnixMilli()
	c := n - mentorExpiryWallGrace.Milliseconds()
	if b := at.mentorBarClockAt(n); b > c {
		return b
	}
	return c
}

// mentorWorkingExpiryDue reports whether the sweep owns this row at clockMs: a
// mentor-origin row that REACHED THE BROKER (signal id) and is due — unfilled
// and live (armExpired), or part-filled with a remainder to cancel. An
// unplaced arm is the placement pass's (it never fills, it is retired there).
func mentorWorkingExpiryDue(r store.ArmedOrderDB, clockMs int64) bool {
	if !isMentorArmOrigin(r) || strings.TrimSpace(r.SignalID) == "" {
		return false
	}
	if r.ExpiryMs > 0 && clockMs >= r.ExpiryMs && r.State == store.StateWorking && r.FillQuantity > 0 {
		return mentorRemainderToCancel(r) > 0
	}
	return armExpired(r, clockMs)
}

// mentorExpirySweepPass is the event loop's wall-clock entry (clock-seams.list).
func (at *AutoTrader) mentorExpirySweepPass() bool {
	return at.mentorExpirySweepPassAt(mentorClockNow())
}

// mentorExpirySweepPassAt cancels every WORKING mentor entry past its expiry on
// the sweep clock. Cheap when nothing is due (one ledger read, no lock); when
// something is, it takes armedPassMu (one armed pass at a time), drains the
// queued order_updates FIRST (the fill-wins race) and re-reads the ledger.
// Returns whether it cancelled anything.
func (at *AutoTrader) mentorExpirySweepPassAt(now time.Time) bool {
	if at == nil || at.store == nil || at.exchange != "ninjatrader" || !at.mentorEnabled() {
		return false
	}
	ledger := at.store.ArmedOrders()
	if ledger == nil {
		return false
	}
	clock := at.mentorSweepClockMs(now)
	if !mentorAnyWorkingExpiryDue(ledger, at.id, clock) {
		return false
	}
	nt := at.armedTrader()
	if nt == nil {
		return false
	}
	// Review P3 (2026-12-08): NEVER wait. (1) An evaluator tick in flight (the
	// 2-minute scan goroutine's mentorEvalOnce) may be about to KEEP this row
	// (ExtendArm writes the ledger outside armedPassMu) — the keep gets the
	// first word (release #22 P1-1). (2) This runs on the event-loop goroutine:
	// blocking behind another armed pass (an EOD synchronous cancel holds
	// armedPassMu up to ~4 s) would delay the FINAL kick and the exit drive.
	// Either way the sweep is skipped, counted, and retried on the next 1 s tick.
	// Lock order matches the evaluator's (mentorEvalMu, then armedPassMu).
	if !at.mentorEvalMu.TryLock() {
		at.mentorCount("expiry_sweep_skipped_busy")
		return false
	}
	defer at.mentorEvalMu.Unlock()
	if !at.armedPassMu.TryLock() {
		at.mentorCount("expiry_sweep_skipped_busy")
		return false
	}
	defer at.armedPassMu.Unlock()
	defer armedPassEntered(at.id)()
	// THE RACE, FILL FIRST: a fill already queued is applied before the ledger
	// is read, so a filled entry is never sent a cancel.
	at.consumeArmedOrderUpdates(nt, ledger)
	rows, err := ledger.ListNonTerminal(at.id)
	if err != nil {
		return false
	}
	n := 0
	for _, r := range rows {
		if r.TraderID != at.id || !mentorWorkingExpiryDue(r, clock) {
			continue
		}
		if at.applyArmExpiryAt(ledger, nt, r, now, clock, "1s sweep") {
			n++
		}
	}
	return n > 0
}

// mentorAnyWorkingExpiryDue is the sweep's lock-free pre-check.
func mentorAnyWorkingExpiryDue(ledger *store.ArmedOrderStore, traderID string, clockMs int64) bool {
	rows, err := ledger.ListNonTerminal(traderID)
	if err != nil {
		return false
	}
	for _, r := range rows {
		if r.TraderID == traderID && mentorWorkingExpiryDue(r, clockMs) {
			return true
		}
	}
	return false
}

// noteArmExpiryCancel logs one expiry cancel with its lateness on the wall
// clock (negative = the bar clock was ahead of this box's clock) and counts it
// for a mentor row — the live measure of P2-C.
func (at *AutoTrader) noteArmExpiryCancel(r store.ArmedOrderDB, now time.Time, expiryNowMs int64, where string) {
	clock := "wall"
	if expiryNowMs > now.UnixMilli() {
		clock = "bar close"
	}
	at.logInfof("⏳ armed %s row %d expiry cancel (%s, %s clock): %+dms after expiry_ms on the wall clock",
		r.Scenario, r.ID, where, clock, now.UnixMilli()-r.ExpiryMs)
	if isMentorArmOrigin(r) {
		at.mentorCount("expiry_cancel_" + strings.ReplaceAll(where, " ", "_"))
	}
}

// applyArmExpiryAt is the per-order expiry, shared by the armed pass and the
// 1 s sweep. expiryNowMs is the EXPIRY CLOCK (armExpiryClockMs or
// mentorSweepClockMs) — every expiry comparison reads it; now stays the wall
// clock for the broker book and the ledger stamps. Returns true when the row
// was an expiry case (the caller moves on).
func (at *AutoTrader) applyArmExpiryAt(ledger *store.ArmedOrderStore, nt *ntTrader.TCPTrader, r store.ArmedOrderDB, now time.Time, expiryNowMs int64, where string) bool {
	// N12 (REVIEW-309 r2, PR B 2026-10-03) — per-order EXPIRY, not a
	// blanket timer. The evaluator's intent stores expiry_ms when it
	// places a stop-limit (DS-102): a level touch or a single ISB expires
	// at the close of the next 1m candle, ISB stacking is extended by the
	// evaluator while the candles stay inside, the swing runs its own 5m
	// rule. The pass cancels an unfilled order at now >= expiry_ms through
	// the existing settlement path; no expiry stored → this code never
	// sweeps it (additive, OFF by absence).
	//
	// N3 P1 (2026-10-04): a working order with a PARTIAL fill cancels the
	// REMAINDER at expiry (never "keep forever") — the filled part keeps
	// its bracket; only the unfilled contracts are cancelled.
	if r.ExpiryMs > 0 && expiryNowMs >= r.ExpiryMs &&
		r.State == store.StateWorking && r.FillQuantity > 0 {
		if remain := mentorRemainderToCancel(r); remain > 0 {
			total := *r.Contracts
			if strings.TrimSpace(r.SignalID) != "" {
				if v := at.cancelSafetyFor(r, now); !v.Allow {
					at.logWarnf("🛟 armed remainder cancel REFUSED: %s %s signal=%s — %s", r.Session, r.Scenario, shortID(r.SignalID), v.Why)
				} else if cerr := nt.CancelOrder(r.SignalID); cerr != nil {
					at.logWarnf("✕ armed remainder cancel SEND failed: %s %s: %v", r.Session, r.Scenario, cerr)
				}
			}
			at.armLifecycleWrite("request_cancel(remainder)", r,
				ledger.RequestCancel(r.ID, fmt.Sprintf("stop-limit expiry: remainder cancelled %d of %d", remain, total), now.UnixMilli()))
			at.logInfof("⏳ armed %s row %d partial fill at expiry — remainder cancelled %d of %d (the filled part keeps its bracket)",
				r.Scenario, r.ID, remain, total)
			// B1 (L2): a PART fill whose remainder is cancelled at expiry must
			// still be handed to the mentor exit drive (BE / 1:1 / trail) — the
			// filled quantity is the FINAL position, register it now. G1/G2 was
			// already fed at first fill via mentorEnqueueFill, so no re-enqueue.
			// Defensive fold (CTO 2026-10-05): register ONLY when the signal is
			// not already live — never reset an in-flight position's BE/1:1/
			// trail state. I4 shares this helper (the cancel-settled path).
			at.mentorRegisterPartialFillIfAbsent(r)
			at.noteArmExpiryCancel(r, now, expiryNowMs, where)
		}
		return true
	}
	if armExpired(r, expiryNowMs) {
		// REVIEW-313 F2: an expired row that was NEVER SENT (armed, no
		// signal id) ends terminal here. No regime can settle a
		// cancel_pending row with signal_id="" — the snapshot regime
		// answers "no signal id", no report can arrive, and the
		// re-request refuses the empty id — so it would otherwise WARN
		// and bump the unconfirmed counter every pass, forever. Kill the
		// authorization in the ledger, like cancelOtherArmsInPlan does.
		if store.IsUnplacedArm(r.State, r.SignalID) {
			at.armLifecycleWrite("set_state(expired)", r, ledger.SetState(r.ID, "expired", "stop-limit expiry elapsed — never placed"))
			return true
		}
		// REVIEW-313 F1: the cancel frame goes out on THIS pass (the
		// gate_changed shape), not on the settlement pass ~90s later. A
		// gap through the trigger with a resting stop-limit must not wait
		// for the re-request to cancel — a fill in that window lands at a
		// stale price, which is the exact N12 hazard the column closes.
		if strings.TrimSpace(r.SignalID) != "" {
			if v := at.cancelSafetyFor(r, now); !v.Allow {
				at.logWarnf("🛟 armed expiry cancel REFUSED: %s %s signal=%s — %s", r.Session, r.Scenario, shortID(r.SignalID), v.Why)
			} else if cerr := nt.CancelOrder(r.SignalID); cerr != nil {
				at.logWarnf("✕ armed expiry cancel SEND failed: %s %s: %v", r.Session, r.Scenario, cerr)
			}
		}
		at.armLifecycleWrite("request_cancel(expiry_elapsed)", r,
			ledger.RequestCancel(r.ID, "stop-limit expiry elapsed", now.UnixMilli()))
		at.noteArmExpiryCancel(r, now, expiryNowMs, where)
		return true
	}
	return false
}
