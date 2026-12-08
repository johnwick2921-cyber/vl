package trader

import (
	"strings"
	"testing"
	"time"

	"vl/kernel/mentor"
	"vl/market"
	ntwire "vl/provider/ninjatrader"
	"vl/store"
)

// ── P2-C (live audit 2026-12-07) — expired one-candle entries filled late ────
//
// armed_orders 2741/2742 expired 06:04:59.999 UTC, no cancel went out, and both
// filled 06:05:21 UTC; 2785/2786 filled 2.1 s after expiry; 18 of 200 expiry
// cancels went out 19-61 s late. The tick that closed the expiry candle ran
// with this box's clock still inside the closing second (wall < expiry_ms),
// and nothing but the next FINAL bar or the 2-minute scan came back for a
// WORKING row. Every pin here drives a PRODUCTION entry: mentorEvalOnce (the
// tick + its placement pass), the event loop (startArmedEventLoop → its 1 s
// expiry sweep), and the order_update consumer the passes drain.

// expiryRig is a mentor-mode loopback with one mentor entry PLACED at the
// broker (place_pending → working by receipt) and resting in a fresh NT8 book.
type expiryRig struct {
	at     *AutoTrader
	st     *store.Store
	ledger *store.ArmedOrderStore
	frames chan ntwire.FrameType
	row    store.ArmedOrderDB
	now    time.Time // the placement instant (10:30 CT, RTH)
}

func newExpiryRig(t *testing.T, scenario string) *expiryRig {
	t.Helper()
	t.Setenv("MENTOR_PLACE", "on")
	t.Setenv("MENTOR_STOP_LIMIT", "on")
	at, st, ledger, frames := mentorB3Rig(t)
	// The order_update subscription is cached per trader id process-wide; every
	// fixture trader is "trader-1", so a previous test's stream (on a dead
	// server) must not be the one this rig drains.
	armedSubs.Delete(at.id)
	t.Cleanup(func() { armedSubs.Delete(at.id) })
	mentorWireSeams(t, at, ledger)
	now := b3Clock(10, 30)
	oldNow := getMentorNowSource()
	t.Cleanup(func() { setMentorNowSource(oldNow) })
	setMentorNowSource(func() time.Time { return now })
	seedMentorArmedRow(t, at, ledger, scenario, now.UnixMilli()+60_000)
	at.maybeManageArmedOrdersAtOpts(nil, now, armedPassOpts{})
	if !sawMentorFrame(t, frames, ntwire.FrameSignal, time.Second) {
		t.Fatal("fixture: the mentor arm never reached the wire")
	}
	row := readArmRow(t, ledger, scenario)
	if row.SignalID == "" {
		t.Fatalf("fixture: the mentor arm was not placed (state=%q reason=%q)", row.State, row.StateReason)
	}
	if err := ledger.ApplyPlacementReceipt(at.id, row.SignalID, store.StateWorking, "test order_update"); err != nil {
		t.Fatal(err)
	}
	return &expiryRig{at: at, st: st, ledger: ledger, frames: frames, row: readArmRow(t, ledger, scenario), now: now}
}

// setClock pins the mentor clock (the wall clock every mentor entry reads).
func (r *expiryRig) setClock(at time.Time) {
	setMentorNowSource(func() time.Time { return at })
}

// book publishes a fresh NT8 order book at `at`: the entry resting, and/or its
// bracket children (a FILLED entry's protection).
func (r *expiryRig) book(at time.Time, entryResting, children bool) {
	sig := r.row.SignalID
	orders := []ntwire.NT8Order{}
	if entryResting {
		orders = append(orders, ntwire.NT8Order{Name: sig, State: "Working", Type: "stop_limit", Quantity: 1})
	}
	if children {
		orders = append(orders,
			ntwire.NT8Order{Name: sig + "-sl", State: "Accepted", Type: "stop", Quantity: 1},
			ntwire.NT8Order{Name: sig + "-tp", State: "Working", Type: "limit", Quantity: 1})
	}
	r.at.armedTrader().GetServer().OrderSnapshots().PutAt(ntwire.OrderSnapshotPayload{Account: "Sim101", Orders: orders}, at)
}

func (r *expiryRig) setExpiry(t *testing.T, ms int64) {
	t.Helper()
	if err := r.ledger.SetArmExpiry(r.row.ID, ms); err != nil {
		t.Fatal(err)
	}
	r.row = readArmRow(t, r.ledger, r.row.Scenario)
}

func (r *expiryRig) drainFrames() {
	for {
		select {
		case <-r.frames:
		default:
			return
		}
	}
}

func (r *expiryRig) fresh(t *testing.T) store.ArmedOrderDB {
	t.Helper()
	return readArmRow(t, r.ledger, r.row.Scenario)
}

// closingBars are the two final 1m bars whose second closes AT expiry: the
// candle the arm was authored on, then the one-candle expiry candle.
func closingBars(expiryCloseMs int64) []market.Kline {
	b1Open := expiryCloseMs - 59_999
	return []market.Kline{
		{OpenTime: b1Open - 60_000, CloseTime: b1Open - 1, Open: 29599, High: 29600, Low: 29598, Close: 29599, Final: true},
		{OpenTime: b1Open, CloseTime: expiryCloseMs, Open: 29599, High: 29600, Low: 29598, Close: 29599, Final: true},
	}
}

// waitFrame waits for want, draining others, up to within.
func waitFrame(t *testing.T, frames chan ntwire.FrameType, want ntwire.FrameType, within time.Duration) bool {
	t.Helper()
	return sawMentorFrame(t, frames, want, within)
}

// (1) THE 2741/2742 SHAPE, at the production tick. The expiry candle's FINAL is
// ticked while this box's clock still reads 700 ms BEFORE the close (the clock
// lags NT8's). The order expired at that close — the tick's own placement pass
// must cancel it on the wire, not leave it for a minute.
func TestP2CExpiredEntryCancelledAtTheBarCloseWhenTheWallClockLags(t *testing.T) {
	r := newExpiryRig(t, "p2c-barclock")
	expiry := r.now.Add(2*time.Minute).UnixMilli() - 1 // xx:32:59.999, a 1m close
	r.setExpiry(t, expiry)
	wall := time.UnixMilli(expiry).Add(-700 * time.Millisecond)
	r.setClock(wall)
	r.book(wall, true, false)
	r.at.mentorEvalIntentsSeam = func([]market.Kline) []mentor.Intent { return nil }
	t.Cleanup(func() { r.at.mentorEvalIntentsSeam = nil })
	r.drainFrames()

	if !r.at.mentorEvalOnce(closingBars(expiry)) {
		t.Fatal("fixture: the tick did not run")
	}
	if !waitFrame(t, r.frames, ntwire.FrameCancelOrder, time.Second) {
		t.Fatalf("the expiry candle was ticked (close %d) but no cancel_order went out — the pass read the wall clock %d < expiry_ms %d (P2-C: rows 2741/2742 filled 21 s later)",
			expiry+1, wall.UnixMilli(), expiry)
	}
	got := r.fresh(t)
	if got.State != store.StateCancelPending || !strings.Contains(got.StateReason, "stop-limit expiry elapsed") {
		t.Fatalf("the lapsed entry must be cancel_pending with the expiry reason, got state=%q reason=%q", got.State, got.StateReason)
	}
}

// (1b) P1-1 STAYS: a KEEP decided on the expiry candle (ExtendArm — ISB
// stacking) lands before the bar clock is read, so the kept order is NOT
// cancelled by the very candle that kept it.
func TestP2CBarClockNeverCancelsAnArmTheTickKept(t *testing.T) {
	r := newExpiryRig(t, "p2c-keep")
	expiry := r.now.Add(2*time.Minute).UnixMilli() - 1
	r.setExpiry(t, expiry)
	wall := time.UnixMilli(expiry).Add(-700 * time.Millisecond)
	r.setClock(wall)
	r.book(wall, true, false)
	mentorRegisterLiveArmForTest("p2c-keep-arm", r.at.id, r.row.ID, "long", r.row.EntryPx)
	kept := expiry + 60_000
	r.at.mentorEvalIntentsSeam = func([]market.Kline) []mentor.Intent {
		return []mentor.Intent{{Action: mentor.ExtendArm, ArmID: "p2c-keep-arm", ExpiryMs: kept, Reason: "ISB candle 2 body inside I1"}}
	}
	t.Cleanup(func() { r.at.mentorEvalIntentsSeam = nil })
	r.drainFrames()

	r.at.mentorEvalOnce(closingBars(expiry))
	if waitFrame(t, r.frames, ntwire.FrameCancelOrder, 400*time.Millisecond) {
		t.Fatal("the evaluator KEPT the arm on its expiry candle — the bar clock must not cancel it (release #22 P1-1)")
	}
	got := r.fresh(t)
	if got.ExpiryMs != kept || got.State != store.StateWorking {
		t.Fatalf("the kept arm must stay working with the extended expiry, got state=%q expiry=%d (want %d)", got.State, got.ExpiryMs, kept)
	}
}

// (2) THE LATE-FINAL / NO-PASS SHAPE, on the real event loop. Nothing ticks
// (the expiry candle's FINAL never comes) and no unplaced arm wakes the 5 s
// cadence: the loop's own expiry sweep must cancel the working entry once the
// wall clock is past expiry + the grace, within a couple of seconds — not on
// the next FINAL bar or the 2-minute scan (the 19-61 s cancels).
func TestP2CEventLoopSweepCancelsAWorkingEntryPastExpiry(t *testing.T) {
	r := newExpiryRig(t, "p2c-sweep")
	expiry := r.now.Add(2*time.Minute).UnixMilli() - 1
	r.setExpiry(t, expiry)
	wall := time.UnixMilli(expiry).Add(2500 * time.Millisecond)
	r.setClock(wall)
	r.book(wall, true, false)
	r.drainFrames()

	r.at.startArmedEventLoop()
	t.Cleanup(r.at.stopArmedEventLoop)
	if !waitFrame(t, r.frames, ntwire.FrameCancelOrder, 4*time.Second) {
		t.Fatal("a WORKING mentor entry 2.5 s past its expiry got no cancel_order from the event loop within 4 s — it rests until the next FINAL bar or the 2-minute scan (P2-C)")
	}
	got := r.fresh(t)
	if got.State != store.StateCancelPending {
		t.Fatalf("the swept entry must be cancel_pending, got %q (%q)", got.State, got.StateReason)
	}
}

// (2b) THE GRACE: 1 s past expiry with no FINAL ticked, the evaluator has not
// had its word on the candle yet — the loop must not cancel (P1-1).
func TestP2CEventLoopSweepWaitsTheGraceForTheFinalBar(t *testing.T) {
	r := newExpiryRig(t, "p2c-grace")
	expiry := r.now.Add(2*time.Minute).UnixMilli() - 1
	r.setExpiry(t, expiry)
	wall := time.UnixMilli(expiry).Add(1000 * time.Millisecond)
	r.setClock(wall)
	r.book(wall, true, false)
	r.drainFrames()

	r.at.startArmedEventLoop()
	t.Cleanup(r.at.stopArmedEventLoop)
	if waitFrame(t, r.frames, ntwire.FrameCancelOrder, 2500*time.Millisecond) {
		t.Fatal("the sweep cancelled 1 s past expiry with no FINAL ticked — inside the grace the evaluator's keep must get the first word (P1-1)")
	}
	if got := r.fresh(t); got.State != store.StateWorking {
		t.Fatalf("inside the grace the entry stays working, got %q", got.State)
	}
}

// (3) THE RACE, FILL AFTER THE CANCEL: the sweep sends the cancel, and NT8's
// fill lands anyway. The fill wins — the row books FILLED, the position is
// materialized and handed to the exit drive — and no later pass sends another
// cancel under that signal (only the bracket remains, and it is never ours to
// cancel).
func TestP2CFillRacingTheExpiryCancelWins(t *testing.T) {
	r := newExpiryRig(t, "p2c-race")
	expiry := r.now.Add(2*time.Minute).UnixMilli() - 1
	r.setExpiry(t, expiry)
	wall := time.UnixMilli(expiry).Add(2500 * time.Millisecond)
	r.setClock(wall)
	r.book(wall, true, false)
	r.drainFrames()

	r.at.startArmedEventLoop()
	if !waitFrame(t, r.frames, ntwire.FrameCancelOrder, 4*time.Second) {
		r.at.stopArmedEventLoop()
		t.Fatal("fixture: the sweep never sent the expiry cancel")
	}
	r.at.stopArmedEventLoop()
	if got := r.fresh(t); got.State != store.StateCancelPending {
		t.Fatalf("fixture: want cancel_pending after the sweep, got %q", got.State)
	}

	// NT8 filled the entry before the cancel reached it: the fill frame, then a
	// book with only the bracket the AddOn attached on that fill.
	s := r.at.armedTrader().GetServer()
	s.FeedOrderUpdateForTest(ntwire.OrderUpdatePayload{SignalID: r.row.SignalID, OrderName: r.row.SignalID,
		State: "filled", FillPrice: 29600, Quantity: 1, Symbol: "MNQ", Account: "Sim101"})
	later := wall.Add(time.Second)
	r.setClock(later)
	r.book(later, false, true)
	r.drainFrames()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		r.at.maybeManageArmedOrdersAtOpts(nil, later, armedPassOpts{})
		if r.fresh(t).State == store.StateFilled {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	got := r.fresh(t)
	if got.State != store.StateFilled {
		t.Fatalf("a fill racing the expiry cancel must WIN: want filled, got %q (%q)", got.State, got.StateReason)
	}
	if !r.at.mentorLivePosExists(r.row.SignalID) {
		t.Fatal("the racing fill must be handed to the mentor exit drive (registerMentorLivePos)")
	}
	var open int64
	if err := r.st.GormDB().Model(&store.TraderPosition{}).Where("trader_id = ? AND status = ?", r.at.id, "OPEN").Count(&open).Error; err != nil {
		t.Fatal(err)
	}
	if open != 1 {
		t.Fatalf("the racing fill must materialize ONE open position, got %d", open)
	}
	// Later passes and sweeps: nothing more is cancelled under this signal.
	r.at.maybeManageArmedOrdersAtOpts(nil, later.Add(time.Second), armedPassOpts{})
	r.at.startArmedEventLoop()
	t.Cleanup(r.at.stopArmedEventLoop)
	if waitFrame(t, r.frames, ntwire.FrameCancelOrder, 1500*time.Millisecond) {
		t.Fatal("a cancel went out after the fill won — only the bracket rests under this signal and it is never an expiry's to cancel")
	}
}

// (4) THE RACE, FILL BEFORE THE SWEEP: the fill frame is already queued when
// the sweep wakes (NT8's book, 30 s snapshots, still shows the entry
// resting). The sweep drains the fill FIRST, so the filled entry is never sent
// a cancel and no expiry cancel is recorded for it.
func TestP2CSweepDrainsAQueuedFillBeforeCancelling(t *testing.T) {
	r := newExpiryRig(t, "p2c-fillfirst")
	expiry := r.now.Add(2*time.Minute).UnixMilli() - 1
	r.setExpiry(t, expiry)
	wall := time.UnixMilli(expiry).Add(2500 * time.Millisecond)
	r.setClock(wall)
	r.book(wall, true, false) // stale-shaped: the snapshot predates the fill
	s := r.at.armedTrader().GetServer()
	s.FeedOrderUpdateForTest(ntwire.OrderUpdatePayload{SignalID: r.row.SignalID, OrderName: r.row.SignalID,
		State: "filled", FillPrice: 29600, Quantity: 1, Symbol: "MNQ", Account: "Sim101"})
	time.Sleep(150 * time.Millisecond) // the router hands it to the trader's subscription
	r.drainFrames()

	r.at.startArmedEventLoop()
	t.Cleanup(r.at.stopArmedEventLoop)
	if waitFrame(t, r.frames, ntwire.FrameCancelOrder, 2500*time.Millisecond) {
		t.Fatal("the sweep sent a cancel for an entry whose fill was already queued — it must drain order_updates before it reads the ledger")
	}
	if got := r.fresh(t); got.State != store.StateFilled {
		t.Fatalf("the queued fill must be applied (filled), got %q (%q)", got.State, got.StateReason)
	}
	for k, v := range r.at.mentorCountSnapshot() {
		if strings.HasPrefix(k, "expiry_cancel") && v > 0 {
			t.Fatalf("no expiry cancel may be recorded for a filled entry, got %s=%d", k, v)
		}
	}
}

// (5) NEVER THE BRACKET: past expiry, the fill frame has not arrived yet but
// NT8's book already shows only the entry's children (it filled). The sweep's
// cancel is refused by the book — a cancel here would be the 2026-09-06
// 23:37:02 naked position.
func TestP2CSweepNeverCancelsWhenOnlyTheBracketRests(t *testing.T) {
	r := newExpiryRig(t, "p2c-bracket")
	expiry := r.now.Add(2*time.Minute).UnixMilli() - 1
	r.setExpiry(t, expiry)
	wall := time.UnixMilli(expiry).Add(2500 * time.Millisecond)
	r.setClock(wall)
	r.book(wall, false, true)
	r.drainFrames()

	r.at.startArmedEventLoop()
	t.Cleanup(r.at.stopArmedEventLoop)
	if waitFrame(t, r.frames, ntwire.FrameCancelOrder, 2500*time.Millisecond) {
		t.Fatal("the expiry sweep sent cancel_order while only the bracket children rest — that cancel can take the protection")
	}
}

// (6) THE PART-FILLED SHAPE (2741/2742 filled 3/5 first): a working entry with
// a partial fill past expiry gets its REMAINDER cancelled by the loop, and the
// filled part is handed to the exit drive.
func TestP2CEventLoopSweepCancelsTheRemainderOfAPartFill(t *testing.T) {
	r := newExpiryRig(t, "p2c-part")
	expiry := r.now.Add(2*time.Minute).UnixMilli() - 1
	r.setExpiry(t, expiry)
	// 3 of 5 filled (the received part-fill writes, as onArmedOrderUpdate does).
	if err := r.ledger.DB().Model(&store.ArmedOrderDB{}).Where("id = ?", r.row.ID).
		Update("contracts", 5).Error; err != nil {
		t.Fatal(err)
	}
	if err := r.ledger.SetFillQuantity(r.row.ID, 3); err != nil {
		t.Fatal(err)
	}
	r.row = r.fresh(t)
	wall := time.UnixMilli(expiry).Add(2500 * time.Millisecond)
	r.setClock(wall)
	r.book(wall, true, true)
	r.drainFrames()

	r.at.startArmedEventLoop()
	t.Cleanup(r.at.stopArmedEventLoop)
	if !waitFrame(t, r.frames, ntwire.FrameCancelOrder, 4*time.Second) {
		t.Fatal("a part-filled entry past expiry got no remainder cancel from the event loop (P2-C: 2741/2742 were 3/5 then 5/5)")
	}
	// The sweep SENDS the cancel and then records it (mentor_expiry_sweep.go);
	// the frame can be read here before the ledger write lands (seen once under
	// the full -race run, audit-fix round 3 gate). Wait for the record, bounded.
	got := r.fresh(t)
	for deadline := time.Now().Add(3 * time.Second); got.State != store.StateCancelPending && time.Now().Before(deadline); {
		time.Sleep(20 * time.Millisecond)
		got = r.fresh(t)
	}
	if got.State != store.StateCancelPending || !strings.Contains(got.StateReason, "remainder cancelled 2 of 5") {
		t.Fatalf("want the remainder cancel recorded, got state=%q reason=%q", got.State, got.StateReason)
	}
}

// ── the expiry clock itself ─────────────────────────────────────────────────

func TestP2CExpiryClockReadsTheLaterOfWallAndTickedBarClose(t *testing.T) {
	at := &AutoTrader{}
	wall := b3Clock(10, 30)
	if got := at.armExpiryClockMs(wall); got != wall.UnixMilli() {
		t.Fatalf("never ticked → the wall clock, got %d", got)
	}
	at.noteMentorBarClock(wall.UnixMilli() + 700)
	if got := at.armExpiryClockMs(wall); got != wall.UnixMilli()+700 {
		t.Fatalf("a ticked close 700 ms ahead of this box's clock IS the expiry clock, got %d", got)
	}
	at.noteMentorBarClock(wall.UnixMilli() - 60_000) // an older tick never moves it back
	if got := at.armExpiryClockMs(wall); got != wall.UnixMilli()+700 {
		t.Fatalf("the bar clock is monotonic, got %d", got)
	}
	if got := at.armExpiryClockMs(wall.Add(5 * time.Second)); got != wall.Add(5*time.Second).UnixMilli() {
		t.Fatalf("a wall clock past the bar close wins, got %d", got)
	}
	far := &AutoTrader{}
	far.noteMentorBarClock(wall.Add(mentorBarClockMaxLead + time.Second).UnixMilli())
	if got := far.armExpiryClockMs(wall); got != wall.UnixMilli() {
		t.Fatalf("a bar close more than %s ahead is not trusted (a mis-stamped bar must not expire every order), got %d", mentorBarClockMaxLead, got)
	}
	if got := far.mentorSweepClockMs(wall); got != wall.UnixMilli()-mentorExpiryWallGrace.Milliseconds() {
		t.Fatalf("the sweep ignores an untrusted bar clock too, got %d", got)
	}
}

func TestP2CSweepClockHoldsTheWallBackByTheGraceButNotTheBar(t *testing.T) {
	at := &AutoTrader{}
	wall := b3Clock(10, 30)
	if got, want := at.mentorSweepClockMs(wall), wall.UnixMilli()-mentorExpiryWallGrace.Milliseconds(); got != want {
		t.Fatalf("no tick → wall − grace, got %d want %d", got, want)
	}
	at.noteMentorBarClock(wall.UnixMilli() - 500)
	if got := at.mentorSweepClockMs(wall); got != wall.UnixMilli()-500 {
		t.Fatalf("a ticked close is never held back by the grace, got %d", got)
	}
}

func TestP2CSweepOwnsOnlyPlacedMentorEntries(t *testing.T) {
	const exp = int64(1_000_000)
	five := 5
	base := store.ArmedOrderDB{Origin: store.ArmOriginMentor, State: store.StateWorking, SignalID: "sig", ExpiryMs: exp, Contracts: &five}
	cases := []struct {
		name string
		mut  func(*store.ArmedOrderDB)
		at   int64
		want bool
	}{
		{"working unfilled, due", func(*store.ArmedOrderDB) {}, exp, true},
		{"working unfilled, before expiry", func(*store.ArmedOrderDB) {}, exp - 1, false},
		{"place_pending, due", func(r *store.ArmedOrderDB) { r.State = store.StatePlacePending }, exp, true},
		{"part fill with remainder, due", func(r *store.ArmedOrderDB) { r.FillQuantity = 3 }, exp, true},
		{"fully filled quantity, nothing left", func(r *store.ArmedOrderDB) { r.FillQuantity = 5 }, exp, false},
		{"cancel_pending already", func(r *store.ArmedOrderDB) { r.State = store.StateCancelPending }, exp, false},
		{"filled", func(r *store.ArmedOrderDB) { r.State = store.StateFilled }, exp, false},
		{"unplaced arm (the pass retires it)", func(r *store.ArmedOrderDB) { r.State = store.StateArmed; r.SignalID = "" }, exp, false},
		{"non-mentor row", func(r *store.ArmedOrderDB) { r.Origin = "" }, exp, false},
		{"no expiry", func(r *store.ArmedOrderDB) { r.ExpiryMs = 0 }, exp, false},
	}
	for _, c := range cases {
		r := base
		c.mut(&r)
		if got := mentorWorkingExpiryDue(r, c.at); got != c.want {
			t.Errorf("%s: due=%v want %v", c.name, got, c.want)
		}
	}
}

// The 5 s placement cadence reads the same expiry clock: an UNPLACED arm whose
// expiry candle has been ticked is not "due to place" even while this box's
// clock still reads the closing second.
func TestP2CPlacementCadenceDoesNotPlaceAnArmTheBarClockExpired(t *testing.T) {
	t.Setenv("MENTOR_PLACE", "on")
	at, _, ledger, _ := mentorLoopback(t, "")
	mentorWireSeams(t, at, ledger)
	now := rthInstant()
	seedMentorArmedRow(t, at, ledger, "p2c-due", now.UnixMilli()+300)
	if !at.mentorPlacementDue(now) {
		t.Fatal("fixture: an unplaced arm 300 ms before its expiry is due")
	}
	at.noteMentorBarClock(now.UnixMilli() + 301)
	if at.mentorPlacementDue(now) {
		t.Fatal("the expiry candle was ticked — the arm is expired on the expiry clock and must not be placed")
	}
}
