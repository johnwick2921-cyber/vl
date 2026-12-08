package trader

import (
	"context"
	"encoding/json"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"vl/market"
	ntwire "vl/provider/ninjatrader"
	"vl/store"
	nttrader "vl/trader/ninjatrader"
)

// ── P1-B (live audit 2026-12-07): A FINISHED TRADE'S EXIT PLAN FLATTENED THE
// NEXT TRADE ────────────────────────────────────────────────────────────────
//
// Sun 12-06, trader hoang (Sim101), v2026.12.05.1 = 6b1979a20:
//   19:44:24  BOX short 3 @ 26830.75 fills (signal ab0a0471…, row 2656, split
//             leg 1 = 2 / runner = 1, stop 26851.00, target 26810.50).
//   19:45:03  both legs stop out @ 26851.00 (position_close sl leg 1 qty 2,
//             sl leg 2 qty 1) — row 1899 CLOSED.
//   19:46:20  PLH short 1 @ 26816.00 fills (signal 16a2f7d8…, row 2658, stop
//             26861.00, target 26625.75) — row 1901 OPEN.
//   19:47:00  the dead BOX plan reads the side "short qty 1 ≤ runner 1" and
//             latches the NEW lot as its runner: "Scaled latched [I7]".
//   19:52:00  "stop move ab0a0471… leg 2 → 26829.75 is through the market
//             (price 26829.75) — closing the leg at market" = a Flatten of the
//             whole side: row 1901 closed @ 26833.00, −$34, booked 'manual'.
// The same stale-plan shape acted on a live trade 4 more times (12-07 06:27,
// 06:29, 07:46, 17:33).
//
// Every test here drives PRODUCTION call sites on a REAL loopback bridge
// (TCPServer + TCPTrader + the fake AddOn reading the frames off the socket):
// mentorExitDrive (the once-per-closed-candle drive), dispatchPositionLegClosed
// (the hook close-sync fires on the broker's position_close), the fill-time
// registration registerMentorLivePos, and — for the label — the ordered
// execution worker installNTOrderedExecutions → recordCloseOrdered →
// store.ApplyNT8Exit.

const (
	p1bBoxSig   = "ab0a0471-8430-4ef8-9841-91982a5c1955"
	p1bBoxEntry = 26830.75
	p1bBoxStop  = 26851.00
	p1bBoxTgt   = 26810.50
	p1bPLHSig   = "16a2f7d8-c533-490f-a2bb-c32217f051b1"
	p1bPLHEntry = 26816.00
	p1bPLHStop  = 26861.00
	p1bPLHTgt   = 26625.75
)

type p1bBridge struct {
	t      *testing.T
	at     *AutoTrader
	st     *store.Store
	s      *ntwire.TCPServer
	nt     *nttrader.TCPTrader
	conn   net.Conn
	mu     sync.Mutex
	moves  []ntwire.MoveStopPayload
	mods   []ntwire.ModifyBracketPayload
	closes []ntwire.ClosePositionPayload
	price  float64
}

// p1bFixture: the r22 bridge plus close_position capture, a pinned latest
// price (the wrong-side guard's seam) and the live default knobs (#71 =
// mentor_trail_mode candle, BE-before-partial ON).
func p1bFixture(t *testing.T) *p1bBridge {
	t.Helper()
	// be_offset_ticks 4 = the October default the live box ran (12-06 19:52:
	// BOX entry 26830.75 → break-even 26829.75).
	beTicks := 4
	at, st := resetTrader(t, store.StrategyConfig{RiskControl: store.RiskControlConfig{MentorMode: true,
		MentorTuning: &store.MentorTuning{BEOffsetTicks: &beTicks}}})
	withMaintenanceDir(t)
	s := ntwire.NewTCPServer(nil)
	s.SetAddrForTest("127.0.0.1:0")
	s.SetAccountsList([]ntwire.AccountInfo{{Name: "Sim101", IsSim: true}}, "Sim101")
	ctx, cancel := context.WithCancel(context.Background())
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Stop(); cancel() })
	conn, err := net.Dial("tcp", s.ListenAddrForTest().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	waitAddonRegistered(t, s)
	b := &p1bBridge{t: t, at: at, st: st, s: s, conn: conn}
	go func() {
		for {
			env, err := ntwire.ReadFrame(conn)
			if err != nil {
				return
			}
			b.mu.Lock()
			switch env.Type {
			case ntwire.FrameMoveStop:
				var p ntwire.MoveStopPayload
				if json.Unmarshal(env.Payload, &p) == nil {
					b.moves = append(b.moves, p)
				}
			case ntwire.FrameModifyBracket:
				var p ntwire.ModifyBracketPayload
				if json.Unmarshal(env.Payload, &p) == nil {
					b.mods = append(b.mods, p)
				}
			case ntwire.FrameClosePosition:
				var p ntwire.ClosePositionPayload
				if json.Unmarshal(env.Payload, &p) == nil {
					b.closes = append(b.closes, p)
				}
			}
			b.mu.Unlock()
		}
	}()
	b.nt = nttrader.NewTCPTrader(s, "MNQ", "Sim101")
	at.trader = b.nt
	at.config.NinjaTraderSymbol = "MNQ"
	at.resetMentorCountersForTest()
	oldPrice := mentorLatestPriceSeam
	mentorLatestPriceSeam = func(*AutoTrader) (float64, bool) {
		b.mu.Lock()
		defer b.mu.Unlock()
		return b.price, b.price > 0
	}
	t.Cleanup(func() { mentorLatestPriceSeam = oldPrice })
	registerPostExitDispatch(at)
	t.Cleanup(func() { unregisterPostExitDispatch(at) })
	return b
}

func (b *p1bBridge) setPrice(px float64) { b.mu.Lock(); b.price = px; b.mu.Unlock() }

func (b *p1bBridge) positions(side string, qty int, px float64) {
	if qty <= 0 {
		b.s.SeedPositionsForTest("Sim101", []ntwire.OpenPosition{})
		return
	}
	b.s.SeedPositionsForTest("Sim101", []ntwire.OpenPosition{{Symbol: "MNQ", Side: side, Quantity: qty, AvgPrice: px}})
}

// book puts the broker's order book, received 10 s from now: past every
// plan's registration + the own-orders grace, and newer than any send + 2 s.
func (b *p1bBridge) book(orders ...ntwire.NT8Order) {
	b.s.OrderSnapshots().PutAt(ntwire.OrderSnapshotPayload{Account: "Sim101", Orders: orders}, time.Now().Add(10*time.Second))
}

func (b *p1bBridge) registerSplit(sig, side, cond string, n, leg1 int, entry, stop, leg1TP, target float64) {
	b.t.Helper()
	prev := mentorSentSplit
	mentorSentSplit = func(at *AutoTrader, s string) (nttrader.SentSplit, bool) {
		if s == sig {
			return nttrader.SentSplit{Leg1Qty: leg1, Leg1TP: leg1TP}, true
		}
		return prev(at, s)
	}
	b.t.Cleanup(func() { mentorSentSplit = prev })
	b.register(sig, side, cond, n, entry, stop, target)
	if lp := b.at.mentorLivePos[sig]; lp == nil || lp.Legs[1].Wire != 2 {
		b.t.Fatalf("fixture: the split plan %s did not register (%+v)", sig, lp)
	}
}

// register is the PRODUCTION full-fill registration (registerMentorLivePos).
func (b *p1bBridge) register(sig, side, cond string, n int, entry, stop, target float64) {
	b.t.Helper()
	row := store.ArmedOrderDB{TraderID: b.at.id, PlanID: "mentor", Scenario: "p1b-" + sig[:8], Side: side,
		EntryPx: entry, StopPx: stop, TargetPx: target, Condition: cond, State: store.StateFilled,
		SignalID: sig, Origin: store.ArmOriginMentor, Contracts: store.IntPtr(n), FillQuantity: n, FillPrice: entry}
	b.at.registerMentorLivePos(row, ntwire.OrderUpdatePayload{SignalID: sig, State: "filled", Quantity: n, FillPrice: entry, Account: "Sim101"})
	if b.at.mentorLivePos[sig] == nil {
		b.t.Fatalf("fixture: plan %s did not register", sig)
	}
}

// receipt delivers one broker position_close through the hook close-sync
// fires (dispatchPositionLegClosed → mentorMarkLeg1Scaled).
func (b *p1bBridge) receipt(sig, side, reason string, leg, qty int, px float64, at time.Time) {
	dispatchPositionLegClosed(b.at.id, ntwire.PositionClosePayload{SignalID: sig, Symbol: "MNQ", PositionSide: side,
		ExitPrice: px, Quantity: qty, ExitReason: reason, ExitTime: at.UTC().Format(time.RFC3339), Leg: leg, Account: "Sim101"})
}

func (b *p1bBridge) candle(openAt time.Time, o, h, l, c float64) {
	ms := openAt.UnixMilli()
	b.at.mentorExitDrive([]market.Kline{{OpenTime: ms, CloseTime: ms + 59_999, Open: o, High: h, Low: l, Close: c, Final: true}})
}

// frames waits a short settle and returns every captured frame.
func (b *p1bBridge) frames() ([]ntwire.MoveStopPayload, []ntwire.ModifyBracketPayload, []ntwire.ClosePositionPayload) {
	time.Sleep(200 * time.Millisecond)
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]ntwire.MoveStopPayload(nil), b.moves...),
		append([]ntwire.ModifyBracketPayload(nil), b.mods...),
		append([]ntwire.ClosePositionPayload(nil), b.closes...)
}

func (b *p1bBridge) live(sig string) bool {
	b.at.mentorExitMu.Lock()
	defer b.at.mentorExitMu.Unlock()
	_, ok := b.at.mentorLivePos[sig]
	return ok
}

func (b *p1bBridge) scaled(sig string) bool {
	b.at.mentorExitMu.Lock()
	defer b.at.mentorExitMu.Unlock()
	lp := b.at.mentorLivePos[sig]
	return lp != nil && lp.Pos.Scaled
}

func p1bStop(name string, px float64, qty int) ntwire.NT8Order {
	return ntwire.NT8Order{Name: name, State: "Accepted", Type: "stop", StopPrice: px, Quantity: qty, Symbol: "MNQ"}
}

func p1bTP(name string, px float64, qty int) ntwire.NT8Order {
	return ntwire.NT8Order{Name: name, State: "Working", Type: "limit", LimitPrice: px, Quantity: qty, Symbol: "MNQ"}
}

// p1bMinute is 12-06's 19:44 candle shape on today's clock (the drive judges
// book freshness on the mentor clock, so the replay runs at wall time).
func p1bMinute(i int) time.Time {
	return time.Now().Add(-20 * time.Minute).Truncate(time.Minute).Add(time.Duration(i) * time.Minute)
}

// p1bReplay1945 replays 12-06 19:44 → 19:52 for trader hoang. withReceipts
// delivers the 19:45:03 stop-out receipts (the normal path); without them the
// own-orders gate is the only defence (a parked / pending receipt — close-sync
// fires the hook only for an APPLIED receipt).
func p1bReplay1945(t *testing.T, withReceipts bool) *p1bBridge {
	b := p1bFixture(t)
	// 19:44:24 — BOX short 3 fills, split 2 + 1, its bracket stands.
	b.positions("short", 3, p1bBoxEntry)
	b.registerSplit(p1bBoxSig, "short", "BOX", 3, 2, p1bBoxEntry, p1bBoxStop, p1bBoxTgt, p1bBoxTgt)
	b.book(p1bStop(p1bBoxSig+"-sl", p1bBoxStop, 2), p1bStop(p1bBoxSig+"-sl2", p1bBoxStop, 1),
		p1bTP(p1bBoxSig+"-tp", p1bBoxTgt, 2), p1bTP(p1bBoxSig+"-tp2", p1bBoxTgt, 1))
	b.setPrice(26835.00)
	b.candle(p1bMinute(0), 26840.00, 26842.00, 26830.00, 26835.00) // 19:44 closes

	// 19:45:03 — both legs stop out at 26851.00; the account is flat.
	if withReceipts {
		b.receipt(p1bBoxSig, "short", "sl", 1, 2, p1bBoxStop, p1bMinute(1).Add(3*time.Second))
		b.receipt(p1bBoxSig, "short", "sl", 2, 1, p1bBoxStop, p1bMinute(1).Add(3*time.Second))
	}
	b.positions("short", 0, 0)
	b.book()
	b.setPrice(26846.00)
	b.candle(p1bMinute(1), 26835.00, 26852.50, 26833.00, 26846.00) // 19:45 closes (drive at 19:46:00)

	// 19:46:20 — the NEW PLH short 1 fills: its own single bracket stands.
	b.positions("short", 1, p1bPLHEntry)
	b.register(p1bPLHSig, "short", "PLH", 1, p1bPLHEntry, p1bPLHStop, p1bPLHTgt)
	b.book(p1bStop(p1bPLHSig+"-sl", p1bPLHStop, 1), p1bTP(p1bPLHSig+"-tp", p1bPLHTgt, 1))
	b.setPrice(26830.75)
	b.candle(p1bMinute(2), 26846.00, 26847.00, 26815.00, 26830.75) // 19:46 closes (19:47:00: the I7 latch)
	b.setPrice(26831.50)
	b.candle(p1bMinute(3), 26830.75, 26835.00, 26825.00, 26831.50)
	b.setPrice(26832.00)
	b.candle(p1bMinute(4), 26831.50, 26838.00, 26827.00, 26832.00)
	b.setPrice(26830.50)
	b.candle(p1bMinute(5), 26832.00, 26836.00, 26826.50, 26830.50)
	b.setPrice(26831.00)
	b.candle(p1bMinute(6), 26830.50, 26834.00, 26826.00, 26831.00)
	// 19:51 closes past the BOX break-even; the latest price 26829.75 is back
	// AT it (19:52:00 "price 26829.75").
	b.setPrice(26829.75)
	b.candle(p1bMinute(7), 26831.00, 26833.00, 26826.00, 26829.25)
	return b
}

// p1bAssertNewLotUntouched: no frame the dead BOX plan could have sent, no I7
// latch, the new PLH plan still driven by itself.
func p1bAssertNewLotUntouched(t *testing.T, b *p1bBridge) {
	t.Helper()
	moves, mods, closes := b.frames()
	if len(closes) != 0 {
		t.Fatalf("P1-B: the dead BOX plan closed the account's NEW position at market (12-06 19:52, rows 1900/1901 −$34): %+v", closes)
	}
	for _, m := range moves {
		if m.SignalID == p1bBoxSig {
			t.Fatalf("P1-B: a move_stop went out for the finished BOX plan: %+v", moves)
		}
	}
	for _, m := range mods {
		if m.SignalID == p1bBoxSig {
			t.Fatalf("P1-B: a modify_bracket went out for the finished BOX plan: %+v", mods)
		}
	}
	if n := b.at.mentorCountSnapshot()["leg1_at_target"]; n != 0 {
		t.Fatalf("P1-B: the dead plan latched the new lot as its runner (\"Scaled latched [I7]\", 19:47): leg1_at_target=%d", n)
	}
	if b.live(p1bBoxSig) {
		t.Fatal("P1-B: the finished BOX plan is still in the exit drive")
	}
	if !b.live(p1bPLHSig) {
		t.Fatal("the new PLH position's own plan must stay in the drive")
	}
}

// TestP1BStopOutThenSameSideReentryReceiptsFinishThePlan — the 19:45/19:46
// shape with the stop-out receipts delivered: the plan FINISHES on its own
// final receipt (keyed by its signal id), so nothing of it is left to adopt
// the 19:46:20 lot. MUTANT: drop the receipt finish → the plan lingers →
// latch + flatten → RED.
func TestP1BStopOutThenSameSideReentryReceiptsFinishThePlan(t *testing.T) {
	b := p1bReplay1945(t, true)
	p1bAssertNewLotUntouched(t, b)
	c := b.at.mentorCountSnapshot()
	if c["exit_drive_final_receipt_finished"] != 1 {
		t.Fatalf("the BOX plan must finish on its own final receipt exactly once, got %d", c["exit_drive_final_receipt_finished"])
	}
	if c["exit_drive_finished_plan_dropped"] != 1 {
		t.Fatalf("the finished plan must leave the drive on the first fresh book without its orders, got %d", c["exit_drive_finished_plan_dropped"])
	}
}

// TestP1BStopOutThenSameSideReentryReceiptsLostOwnOrdersGate — the same
// replay with the receipts LOST (parked / pending): the own-orders gate sees a
// fresh book holding none of ab0a0471's orders while the side is open (the
// new lot), so the plan acts on NOTHING and is dropped on the second read.
// MUTANT: drop the gate → I7 latch at 19:47 + the 19:52 flatten → RED.
func TestP1BStopOutThenSameSideReentryReceiptsLostOwnOrdersGate(t *testing.T) {
	b := p1bReplay1945(t, false)
	p1bAssertNewLotUntouched(t, b)
	c := b.at.mentorCountSnapshot()
	if c["exit_drive_plan_orphan_dropped"] != 1 {
		t.Fatalf("the orphaned BOX plan must be dropped once, got %d", c["exit_drive_plan_orphan_dropped"])
	}
	if c["stop_move_skipped_no_broker_stop"] != 0 {
		t.Fatalf("the orphaned plan must not even ATTEMPT a stop move: %d", c["stop_move_skipped_no_broker_stop"])
	}
}

// TestP1BLeg1ReceiptAloneDoesNotFinishThePlan — leg 1's TP receipt is a
// partial: the runner is still the plan's, so the plan stays and is Scaled;
// the runner's own receipt then FINISHES it. MUTANT: finish on ANY receipt →
// the runner loses its BE/trail → RED.
func TestP1BLeg1ReceiptAloneDoesNotFinishThePlan(t *testing.T) {
	b := p1bFixture(t)
	b.positions("short", 3, p1bBoxEntry)
	b.registerSplit(p1bBoxSig, "short", "BOX", 3, 2, p1bBoxEntry, p1bBoxStop, p1bBoxTgt, p1bBoxTgt)
	finished := func() bool {
		b.at.mentorExitMu.Lock()
		defer b.at.mentorExitMu.Unlock()
		lp := b.at.mentorLivePos[p1bBoxSig]
		return lp != nil && lp.Finished
	}
	b.receipt(p1bBoxSig, "short", "tp", 1, 2, p1bBoxTgt, time.Now())
	if !b.live(p1bBoxSig) || !b.scaled(p1bBoxSig) || finished() {
		t.Fatal("a leg-1 TP receipt must Scale the plan and keep the runner driven (not finished)")
	}
	// A receipt for ANOTHER signal never touches this plan.
	b.receipt(p1bPLHSig, "short", "sl", 0, 1, p1bPLHStop, time.Now())
	if finished() {
		t.Fatal("another signal's receipt must never finish this plan")
	}
	b.receipt(p1bBoxSig, "short", "sl", 2, 1, p1bBoxEntry, time.Now())
	if !finished() {
		t.Fatal("the runner's own receipt is the plan's FINAL receipt — the plan must finish")
	}
}

// p1bThroughMarketSetup: plan A (split 2 + 1, short) has banked leg 1 at NT8
// (receipt), its runner's own stop stands; ANOTHER short position (B, 1 lot,
// its own bracket) is open on the same side. The candle closes past A's
// break-even but the latest price is back AT it — the runner's BE is through
// the market.
func p1bThroughMarketSetup(t *testing.T, runnerTP bool) (*p1bBridge, float64) {
	b := p1bFixture(t)
	b.positions("short", 4, p1bBoxEntry)
	b.registerSplit(p1bBoxSig, "short", "BOX", 3, 2, p1bBoxEntry, p1bBoxStop, p1bBoxTgt, 26790.00)
	b.register(p1bPLHSig, "short", "PLH", 1, p1bPLHEntry, p1bPLHStop, p1bPLHTgt)
	b.receipt(p1bBoxSig, "short", "tp", 1, 2, p1bBoxTgt, p1bMinute(0).Add(-30*time.Second))
	b.positions("short", 2, p1bBoxEntry)
	orders := []ntwire.NT8Order{p1bStop(p1bBoxSig+"-sl2", p1bBoxStop, 1),
		p1bStop(p1bPLHSig+"-sl", p1bPLHStop, 1), p1bTP(p1bPLHSig+"-tp", p1bPLHTgt, 1)}
	if runnerTP {
		orders = append(orders, p1bTP(p1bBoxSig+"-tp2", 26790.00, 1))
	}
	b.book(orders...)
	be := b.at.mentorBEStop("short", p1bBoxEntry, 0.25)
	b.setPrice(be) // AT the break-even: a buy stop there is through the market
	b.candle(p1bMinute(0), 26831.00, 26833.00, 26826.00, be-1.0)
	return b, be
}

// TestP1BThroughMarketExitsOnlyTheLegsOwnSize — the through-the-market BE
// exits ONLY the runner's own contract, by re-pricing its OWN TP through the
// market on the leg-scoped modify_bracket frame — never a close_position
// (= Account.Flatten of the whole side, which took position B with it).
// MUTANT: restore the side close → a close_position frame → RED.
func TestP1BThroughMarketExitsOnlyTheLegsOwnSize(t *testing.T) {
	b, be := p1bThroughMarketSetup(t, true)
	moves, mods, closes := b.frames()
	if len(closes) != 0 {
		t.Fatalf("P1-B: a through-the-market BE must never flatten the side (B is open on it): %+v", closes)
	}
	if len(moves) != 0 {
		t.Fatalf("a stop through the market must never be sent as a move_stop: %+v", moves)
	}
	if len(mods) != 1 || mods[0].SignalID != p1bBoxSig || mods[0].Leg != 2 || mods[0].NewTakeProfit <= be || mods[0].NewStopLoss != 0 {
		t.Fatalf("want ONE leg-scoped modify_bracket of A's runner TP (leg 2) through the market (> %.2f for a short); got %+v", be, mods)
	}
	if n := b.at.mentorCountSnapshot()["through_market_leg_tp_exit"]; n != 1 {
		t.Fatalf("through_market_leg_tp_exit = %d, want 1", n)
	}
	// The next candle never re-sends it (the leg is marked exited).
	b.candle(p1bMinute(1), be-1.0, be+0.5, be-3.0, be-2.0)
	if _, mods, _ := b.frames(); len(mods) != 1 {
		t.Fatalf("the leg exit must be sent ONCE, got %+v", mods)
	}
}

// TestP1BThroughMarketNoOwnTPNoSideClose — no own TP to re-price and the side
// holds MORE than this leg (B is on it): nothing is sent, the leg keeps its
// broker stop. MUTANT: allow the side close on any qty → RED.
func TestP1BThroughMarketNoOwnTPNoSideClose(t *testing.T) {
	b, _ := p1bThroughMarketSetup(t, false)
	moves, mods, closes := b.frames()
	if len(closes) != 0 || len(mods) != 0 || len(moves) != 0 {
		t.Fatalf("no exit can be confined to the leg — NOTHING may be sent; moves=%+v mods=%+v closes=%+v", moves, mods, closes)
	}
	if n := b.at.mentorCountSnapshot()["through_market_close_refused_not_leg_scoped"]; n != 1 {
		t.Fatalf("through_market_close_refused_not_leg_scoped = %d, want 1", n)
	}
}

// TestP1BThroughMarketStaleBookSendsNothing — the plan's own stop cannot be
// verified (no fresh book): no move AND no close. Before P1-B the wrong-side
// close ran BEFORE the broker judge. MUTANT: judge after the wrong-side check
// → a close_position → RED.
func TestP1BThroughMarketStaleBookSendsNothing(t *testing.T) {
	b := p1bFixture(t)
	b.positions("short", 1, p1bPLHEntry)
	b.register(p1bPLHSig, "short", "PLH", 1, p1bPLHEntry, p1bPLHStop, p1bPLHTgt)
	// A book received LONG ago: stale.
	b.s.OrderSnapshots().PutAt(ntwire.OrderSnapshotPayload{Account: "Sim101", Orders: []ntwire.NT8Order{
		p1bStop(p1bPLHSig+"-sl", p1bPLHStop, 1), p1bTP(p1bPLHSig+"-tp", p1bPLHTgt, 1)}}, time.Now().Add(-10*time.Minute))
	b.setPrice(p1bPLHEntry)
	leg := &mentorLeg{SignalID: p1bPLHSig, Qty: 1, Stop: p1bPLHStop, Final: true}
	err := b.at.mentorMoveLegStop(b.nt, "short", leg, p1bPLHEntry-0.25)
	if err == nil || strings.Contains(err.Error(), "through the market") {
		t.Fatalf("an unverifiable own stop must refuse, never exit: %v", err)
	}
	if _, _, closes := b.frames(); len(closes) != 0 {
		t.Fatalf("P1-B: no close without the plan's own stop verified: %+v", closes)
	}
}

// p1bOtherShape is one of the four other 12-06/12-07 occurrences: an old plan
// (its legs closed at NT8, receipts not applied) and the NEW same-side
// position that kept the side open.
type p1bOtherShape struct {
	name                               string
	oldSig, oldCond                    string
	oldN, oldLeg1                      int
	oldEntry, oldStop, oldL1TP, oldTgt float64
	oldScaled, oldBE                   bool
	oldRunnerStop                      float64
	newSig, newCond                    string
	newN, newLeg1                      int
	newEntry, newStop, newL1TP, newTgt float64
	newLeg1Banked                      bool // the new position's leg 1 already filled (07:46 "qty 1 ≤ runner 2")
	sideQty                            int
	candles                            [][4]float64
}

// TestP1BOtherLiveOccurrences replays the four other live occurrences (12-07
// 06:27 + 06:29, 07:46, 17:33, trader hoang). Each time the old plan "acted"
// on a live trade — a trail / BE attempt for a gone leg, or the I7 latch on
// the new position's quantity; no order went out only because of where price
// was. After P1-B the old plan takes NO action and leaves the drive.
func TestP1BOtherLiveOccurrences(t *testing.T) {
	shapes := []p1bOtherShape{
		{
			// 06:27:59 / 06:29:00 "stop move 68af84e8… leg 2 → 26713.00 / 26705.50
			// NOT sent — the broker book has no live stop" while ISB c2c184f9
			// short 3 @ 26693.25 (filled 06:27:26) held the side.
			name: "0627_0629_trail_after_close", oldSig: "68af84e8-f17d-4331-804c-6a40066b58b6", oldCond: "ISB",
			oldN: 3, oldLeg1: 2, oldEntry: 26723.00, oldStop: 26744.50, oldL1TP: 26701.50, oldTgt: 26680.00,
			oldScaled: true, oldBE: true, oldRunnerStop: 26722.00,
			newSig: "c2c184f9-9b11-432a-9bf8-552d8dce6826", newCond: "ISB", newN: 3, newLeg1: 2,
			newEntry: 26693.25, newStop: 26713.75, newL1TP: 26672.75, newTgt: 26652.25, sideQty: 3,
			candles: [][4]float64{{26700.00, 26712.75, 26690.00, 26702.00}, {26702.00, 26705.25, 26688.00, 26690.00}},
		},
		{
			// 07:46:00 "leg 1 gone on the broker snapshot (qty 1 ≤ runner 2) —
			// Scaled latched [I7]" for PLH 4577c361 (short 5 @ 26616.00, gone)
			// while ISB 97fb0c00's runner (1 lot) held the side.
			name: "0746_i7_latch_on_another_runner", oldSig: "4577c361-c536-41a7-a47d-542fd0f4c100", oldCond: "PLH",
			oldN: 5, oldLeg1: 3, oldEntry: 26616.00, oldStop: 26632.00, oldL1TP: 26600.00, oldTgt: 26584.00,
			newSig: "97fb0c00-f720-45c6-91e0-640e76999802", newCond: "ISB", newN: 3, newLeg1: 2,
			newEntry: 26614.25, newStop: 26636.50, newL1TP: 26592.00, newTgt: 26569.75, newLeg1Banked: true, sideQty: 1,
			candles: [][4]float64{{26612.00, 26615.00, 26605.00, 26608.00}, {26608.00, 26611.00, 26600.00, 26603.00}},
		},
		{
			// 17:33:59 "stop move a2b52ef4… leg 2 → 26501.75 NOT sent" while ISB
			// b50796d2 short 5 @ 26491.20 (filled 17:33:41) held the side.
			name: "1733_trail_after_close", oldSig: "a2b52ef4-51be-4852-a5c5-77e61d81d0ea", oldCond: "PLH",
			oldN: 5, oldLeg1: 3, oldEntry: 26503.00, oldStop: 26516.00, oldL1TP: 26490.00, oldTgt: 26477.00,
			oldScaled: true, oldBE: true, oldRunnerStop: 26502.00,
			newSig: "b50796d2-40d0-4c6d-b0d5-eb6ebe183af6", newCond: "ISB", newN: 5, newLeg1: 3,
			newEntry: 26491.20, newStop: 26505.00, newL1TP: 26477.00, newTgt: 26463.00, sideQty: 5,
			candles: [][4]float64{{26495.00, 26501.50, 26484.00, 26486.00}, {26486.00, 26492.00, 26480.00, 26482.00}},
		},
	}
	for _, sh := range shapes {
		sh := sh
		t.Run(sh.name, func(t *testing.T) {
			b := p1bFixture(t)
			b.positions("short", sh.oldN, sh.oldEntry)
			b.registerSplit(sh.oldSig, "short", sh.oldCond, sh.oldN, sh.oldLeg1, sh.oldEntry, sh.oldStop, sh.oldL1TP, sh.oldTgt)
			if sh.oldScaled || sh.oldBE {
				b.at.mentorExitMu.Lock()
				lp := b.at.mentorLivePos[sh.oldSig]
				lp.Pos.Scaled, lp.Pos.Leg1ExitedAtMs = sh.oldScaled, time.Now().Add(-10*time.Minute).UnixMilli()
				lp.Pos.ArmedBE = sh.oldBE
				if sh.oldRunnerStop > 0 {
					lp.Legs[1].Stop, lp.Pos.Stop = sh.oldRunnerStop, sh.oldRunnerStop
				}
				b.at.mentorExitMu.Unlock()
			}
			// The old plan's legs closed at NT8; its receipts never applied.
			b.register(sh.newSig, "short", sh.newCond, sh.newN, sh.newEntry, sh.newStop, sh.newTgt)
			_ = sh.newL1TP
			b.positions("short", sh.sideQty, sh.newEntry)
			newOrders := []ntwire.NT8Order{p1bStop(sh.newSig+"-sl", sh.newStop, sh.sideQty), p1bTP(sh.newSig+"-tp", sh.newTgt, sh.sideQty)}
			b.book(newOrders...)
			for i, c := range sh.candles {
				b.setPrice(c[3])
				b.candle(p1bMinute(i), c[0], c[1], c[2], c[3])
			}
			moves, mods, closes := b.frames()
			for _, m := range moves {
				if m.SignalID == sh.oldSig {
					t.Fatalf("the old plan sent a move_stop: %+v", moves)
				}
			}
			for _, m := range mods {
				if m.SignalID == sh.oldSig {
					t.Fatalf("the old plan sent a modify_bracket: %+v", mods)
				}
			}
			if len(closes) != 0 {
				t.Fatalf("no close may go out: %+v", closes)
			}
			c := b.at.mentorCountSnapshot()
			if c["stop_move_skipped_no_broker_stop"] != 0 {
				t.Fatalf("P1-B: the old plan still ACTED on the live trade (a stop move for a gone leg, %d)", c["stop_move_skipped_no_broker_stop"])
			}
			if c["leg1_at_target"] != 0 {
				t.Fatalf("P1-B: the old plan latched another position's quantity as its runner (I7), leg1_at_target=%d", c["leg1_at_target"])
			}
			if b.live(sh.oldSig) {
				t.Fatal("P1-B: the old plan must leave the drive (two fresh books without its own orders)")
			}
			if !b.live(sh.newSig) {
				t.Fatal("the live position's own plan must stay")
			}
		})
	}
}

// ── the bot's own close-at-market exits are labelled bot_exit, not manual ──

// p1bLabelFixture: the bridge plus the PRODUCTION ordered execution worker
// (recordCloseOrdered → store.ApplyNT8Exit) and ONE open row for the plan.
func p1bLabelFixture(t *testing.T, sig string, qty int, entry float64) (*p1bBridge, int64) {
	b := p1bFixture(t)
	if err := ntwire.WriteFrame(b.conn, ntwire.FrameHello, ntwire.HelloPayload{ProtocolVersion: ntwire.ProtocolVersion, Source: "vltrader-addon"}); err != nil {
		t.Fatal(err)
	}
	if err := b.at.installNTOrderedExecutions(b.nt); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		b.at.orderedExecMu.Lock()
		if b.at.orderedExecUnreg != nil {
			b.at.orderedExecUnreg()
		}
		b.at.orderedExecMu.Unlock()
	})
	nowMs := time.Now().UTC().UnixMilli()
	row := &store.TraderPosition{TraderID: b.at.id, ExchangeID: b.at.exchangeID, ExchangeType: "ninjatrader",
		ExchangePositionID: "p1b", Symbol: "MNQ", Side: "SHORT", Quantity: float64(qty), EntryQuantity: float64(qty),
		EntryPrice: entry, EntryTime: nowMs - 600_000, EntryOrderID: sig, Leverage: 1, Status: "OPEN",
		Source: "armed_entry", Account: "Sim101", CreatedAt: nowMs - 600_000, UpdatedAt: nowMs - 600_000}
	if err := b.st.Position().CreateOpenPosition(row); err != nil {
		t.Fatal(err)
	}
	return b, row.ID
}

func (b *p1bBridge) addonClose(p ntwire.PositionClosePayload) {
	b.t.Helper()
	if err := ntwire.WriteFrame(b.conn, ntwire.FramePositionClose, p); err != nil {
		b.t.Fatal(err)
	}
}

func (b *p1bBridge) closeReason(id int64) string {
	b.t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		var row store.TraderPosition
		if err := b.st.GormDB().First(&row, id).Error; err == nil && row.Status == "CLOSED" {
			return row.CloseReason
		}
		time.Sleep(10 * time.Millisecond)
	}
	b.t.Fatalf("row %d never closed", id)
	return ""
}

// TestP1BBotSideCloseIsBookedBotExit — the side close the drive is still
// allowed to send (no own TP, the side holds exactly this leg) comes back as
// NT8's Flatten receipt ("Close", reason manual). It is the bot's own exit and
// is stored as bot_exit (rows 1900/1901 read 'manual / flatten'). MUTANT: drop
// the close wire's NoteBotSideClose → 'manual' → RED.
func TestP1BBotSideCloseIsBookedBotExit(t *testing.T) {
	b, id := p1bLabelFixture(t, p1bPLHSig, 1, p1bPLHEntry)
	b.positions("short", 1, p1bPLHEntry)
	b.register(p1bPLHSig, "short", "PLH", 1, p1bPLHEntry, p1bPLHStop, p1bPLHTgt)
	b.book(p1bStop(p1bPLHSig+"-sl", p1bPLHStop, 1)) // its own stop only — no TP to re-price
	b.setPrice(p1bPLHEntry)
	leg := &mentorLeg{SignalID: p1bPLHSig, Qty: 1, Stop: p1bPLHStop, Final: true}
	if err := b.at.mentorMoveLegStop(b.nt, "short", leg, p1bPLHEntry-0.25); err == nil || !strings.Contains(err.Error(), "through the market") {
		t.Fatalf("want the through-the-market exit, got %v", err)
	}
	if _, _, closes := b.frames(); len(closes) != 1 {
		t.Fatalf("the side IS this leg: one close_position expected, got %+v", closes)
	}
	b.addonClose(ntwire.PositionClosePayload{SignalID: "Close", Symbol: "MNQ", PositionSide: "short", ExitPrice: 26833.00,
		Quantity: 1, ExitReason: "manual", ExitTime: time.Now().UTC().Format(time.RFC3339), Account: "Sim101"})
	if got := b.closeReason(id); got != store.CloseReasonBotExit {
		t.Fatalf("P1-B: the bot's own close at market was booked %q, want %q", got, store.CloseReasonBotExit)
	}
}

// TestP1BBotLegTPExitIsBookedBotExit — the leg-scoped exit (its own TP
// re-priced through the market) comes back as a "tp" receipt for that leg; it
// is the bot's own exit, stored bot_exit, not 'target'. A human Flatten later
// on the same account stays 'manual' (control).
func TestP1BBotLegTPExitIsBookedBotExit(t *testing.T) {
	b, id := p1bLabelFixture(t, p1bPLHSig, 1, p1bPLHEntry)
	// The side holds MORE than this leg (another lot on it): the TP re-price is
	// the leg-scoped exit (side == leg takes the side close first, review P2-1).
	b.positions("short", 2, p1bPLHEntry)
	b.register(p1bPLHSig, "short", "PLH", 1, p1bPLHEntry, p1bPLHStop, p1bPLHTgt)
	b.book(p1bStop(p1bPLHSig+"-sl", p1bPLHStop, 1), p1bTP(p1bPLHSig+"-tp", p1bPLHTgt, 1))
	b.setPrice(p1bPLHEntry)
	leg := &mentorLeg{SignalID: p1bPLHSig, Qty: 1, Stop: p1bPLHStop, Final: true}
	_ = b.at.mentorMoveLegStop(b.nt, "short", leg, p1bPLHEntry-0.25)
	if _, mods, closes := b.frames(); len(mods) != 1 || len(closes) != 0 {
		t.Fatalf("want the leg's own TP re-priced (one modify_bracket, no close): mods=%+v closes=%+v", mods, closes)
	}
	b.addonClose(ntwire.PositionClosePayload{SignalID: p1bPLHSig, Symbol: "MNQ", PositionSide: "short", ExitPrice: 26816.50,
		Quantity: 1, ExitReason: "tp", ExitTime: time.Now().UTC().Format(time.RFC3339), Account: "Sim101"})
	if got := b.closeReason(id); got != store.CloseReasonBotExit {
		t.Fatalf("P1-B: the bot's own leg exit was booked %q, want %q", got, store.CloseReasonBotExit)
	}

	// Control: a human Flatten with no bot send stays 'manual'.
	nowMs := time.Now().UTC().UnixMilli()
	row2 := &store.TraderPosition{TraderID: b.at.id, ExchangeID: b.at.exchangeID, ExchangeType: "ninjatrader",
		ExchangePositionID: "p1b-2", Symbol: "MNQ", Side: "SHORT", Quantity: 1, EntryQuantity: 1,
		EntryPrice: 26800, EntryTime: nowMs - 300_000, EntryOrderID: "human-sig", Leverage: 1, Status: "OPEN",
		Source: "armed_entry", Account: "Sim101", CreatedAt: nowMs - 300_000, UpdatedAt: nowMs - 300_000}
	if err := b.st.Position().CreateOpenPosition(row2); err != nil {
		t.Fatal(err)
	}
	b.addonClose(ntwire.PositionClosePayload{SignalID: "Close", Symbol: "MNQ", PositionSide: "short", ExitPrice: 26801.00,
		Quantity: 1, ExitReason: "manual", ExitTime: time.Now().UTC().Format(time.RFC3339), Account: "Sim101"})
	if got := b.closeReason(row2.ID); got != store.CloseReasonManual {
		t.Fatalf("a human flatten must stay %q, got %q", store.CloseReasonManual, got)
	}
}
