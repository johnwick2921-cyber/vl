package ninjatrader

import (
	"fmt"
	"strings"
	"sync"
	"time"
)

// ── ROLL WAVE (2026-09-10) — THE CURRENT CONTRACT IS ONE VALUE FROM ONE SOURCE ─
//
// The AddOn resolves the front month by a UTC date rule (VLContractResolver.cs
// :80, expiry minus eight days) and re-subscribes on reconnect. On 2026-09-10 the
// rule flipped at 19:00 CT; the wire changed at the 21:15:03 CT reconnect, when
// the subscription ACK named "MNQ 12-26" where the previous one had named
// "MNQ 09-26". Nothing on the Go side noticed: the ring kept ~2,000 September
// bars and appended December ones, and a ~292-point step presented to every
// reader as a move.
//
// The rule now: the contract is whatever the AddOn's MOST RECENT RECEIVED frame
// named. That frame is the `subscribed` ACK — the hello carries only build_id.
// (C4 is stale since the 2026-09-11 AddOn: every bar frame names its contract
// too, and since audit-fix R3 F1 that frame contract is what each bar is
// stamped with in the ring and the store; a frame whose contract is no longer
// the ACK's is dropped at drain.) A date rule is exactly the defect this
// replaces and is never consulted (A24).

// ContractFact is the current contract with its provenance: the frame that
// named it and when that frame was received (the four-clock rule — a fact
// carries its observation and its receipt time, and names its source).
type ContractFact struct {
	Contract   string    // e.g. "MNQ 12-26"
	Source     string    // "subscribed" — the only frame that names it today
	ReceivedAt time.Time // when that ACK arrived
	Previous   string    // the contract before the last roll ("" if never rolled this process)
	RolledAt   time.Time // zero if no roll observed this process
	// RollSource (audit-fix R3 F3): the roll ACK's front_source — how the AddOn
	// resolved the NEW contract ("rolling->…" = NT8's table, "date-rule-fallback",
	// "" = an older AddOn that does not say). Empty when no roll was observed.
	RollSource string
}

// CurrentContract returns the contract the AddOn most recently named for a
// symbol. ok=false means NO frame has named one this process — the caller
// prints n/a and never guesses (A24).
func (s *TCPServer) CurrentContract(symbol string) (ContractFact, bool) {
	if s == nil {
		return ContractFact{}, false
	}
	key := strings.ToUpper(strings.TrimSpace(symbol))
	s.subStateMu.RLock()
	st, ok := s.subStates[key]
	s.subStateMu.RUnlock()
	if !ok || st.State != "subscribed" || strings.TrimSpace(st.Contract) == "" {
		return ContractFact{}, false
	}
	f := ContractFact{Contract: st.Contract, Source: "subscribed", ReceivedAt: st.UpdatedAt}
	s.rollMu.RLock()
	if r, ok := s.rolls[key]; ok {
		f.Previous, f.RolledAt, f.RollSource = r.from, r.at, r.source
	}
	s.rollMu.RUnlock()
	return f, true
}

// rollEvent is one observed contract change for a symbol, kept so the boot
// line and the desk strip can say "since <ts>" from the record.
type rollEvent struct {
	from, to string
	at       time.Time
	source   string // the roll ACK's front_source (audit-fix R3 F3)
}

// RollListener is called ONCE per observed roll, after the ring for that
// symbol has been purged. It runs on the reader goroutine — do the work
// elsewhere. The persist layer uses it to reseed from the store for the new
// contract only and to raise the owner-facing P0.
type RollListener func(symbol, from, to string, at time.Time)

var (
	rollListenersMu sync.RWMutex
	rollListeners   []RollListener
)

// OnContractRoll registers a listener. Registration is additive and the
// listener is never removed; the persist wire registers exactly one.
func OnContractRoll(fn RollListener) {
	if fn == nil {
		return
	}
	rollListenersMu.Lock()
	rollListeners = append(rollListeners, fn)
	rollListenersMu.Unlock()
}

// observeContract is called from the `subscribed` ACK handler with the
// contract the AddOn just named. If it differs from the one previously named
// for this symbol, that is a ROLL:
//
//   - the ring for the symbol is PURGED — every timeframe, because every
//     timeframe was on the old scale. A ring that keeps the retired contract's
//     bars and appends the new one's is the 292-point tape this wave exists to
//     end. The AddOn's post-subscribe historical replay refills it on the new
//     contract; the store reseed (listener) adds what the replay does not carry.
//   - the event is recorded with both symbols and the timestamp, logged, and
//     handed to the listeners exactly once.
//
// A repeated ACK naming the SAME contract — a reconnect without a roll — does
// nothing. The first ACK of a process is not a roll either: there is no
// previous value to have rolled from.
func (s *TCPServer) observeContract(symbol, contract string, at time.Time) {
	s.observeContractFrom(symbol, contract, "", at)
}

// observeContractFrom is observeContract with the ACK's front_source (how the
// AddOn resolved the contract — audit-fix R3 F3), recorded on the roll event so
// the post_roll reason can say whether NT8's own rollover or the AddOn's
// date-rule fallback named it (since R4 G1 both latch). "" = an older AddOn.
func (s *TCPServer) observeContractFrom(symbol, contract, source string, at time.Time) {
	key := strings.ToUpper(strings.TrimSpace(symbol))
	contract = strings.TrimSpace(contract)
	if key == "" || contract == "" {
		return
	}
	// ONE entry records the ACK. The subscription state (what CurrentContract
	// reads) and the roll record are written together so no caller — handler
	// or fixture — can update one and forget the other. The first draft had the
	// handler call setSubState and then this; the pin called only this, and
	// CurrentContract answered "nothing named" after a roll it had just seen.
	// AUDIT-FIX R3 F1: naming the new contract and purging the ring happen under
	// ringRollMu, which the drain holds across its contract check + ring write —
	// so no frame judged "current" before the purge is written after it.
	s.ringRollMu.Lock()
	s.setSubState(key, "subscribed", contract, "")
	s.rollMu.Lock()
	if s.lastNamed == nil {
		s.lastNamed = make(map[string]string)
	}
	if s.rolls == nil {
		s.rolls = make(map[string]rollEvent)
	}
	if s.everNamed == nil {
		s.everNamed = make(map[string]map[string]bool)
	}
	if s.everNamed[key] == nil {
		s.everNamed[key] = make(map[string]bool)
	}
	s.everNamed[key][contract] = true
	prev := s.lastNamed[key]
	s.lastNamed[key] = contract
	if prev == "" || prev == contract {
		s.rollMu.Unlock()
		s.ringRollMu.Unlock()
		return
	}
	s.rolls[key] = rollEvent{from: prev, to: contract, at: at, source: strings.TrimSpace(source)}
	s.rollMu.Unlock()

	purged := 0
	if s.barCache != nil {
		purged = s.barCache.PurgeSymbol(key)
	}
	liveContracts.reset(key) // m446: the retired contract left the ring with the purge
	histContracts.reset(key) // ... and so did the seed it was built from
	// AUDIT-FIX R4 G3: frames that named THIS contract before its ACK (the
	// AddOn's historical callbacks run on NT8's threads) were held at drain;
	// they are written now, into the purged ring, before the drain can apply
	// anything newer. Frames held for any other contract are dropped.
	type applied struct {
		msg     barIngestMsg
		liveOut bool
		persist []Bar
	}
	var released []applied
	heldNow, heldOther := s.takeHeldLocked(key, contract)
	if s.barCache != nil {
		for _, m := range heldNow {
			m := m
			lo, pb := s.writeRingLocked(&m)
			released = append(released, applied{m, lo, pb})
		}
	}
	s.ringRollMu.Unlock()
	if heldOther > 0 {
		heldContractFramesDropped.Add(int64(heldOther))
	}
	heldContractFramesApplied.Add(int64(len(released)))
	// A9 — loud, with both symbols and the timestamp, every time.
	s.logger.Warn("📜 CONTRACT ROLLED — ring purged; the retired contract's bars stay in the store as history and are filtered, never deleted",
		"symbol", key, "from", prev, "to", contract, "at", at.Format(time.RFC3339), "ring_bars_purged", purged,
		"front_source", nonEmpty(source, "n/a (older AddOn)"), "held_frames_applied", len(released), "held_frames_dropped", heldOther)

	rollListenersMu.RLock()
	ls := append([]RollListener(nil), rollListeners...)
	rollListenersMu.RUnlock()
	for _, fn := range ls {
		fn(key, prev, contract, at)
	}
	for _, r := range released {
		s.fanOutIngest(r.msg, r.liveOut, r.persist)
	}
}

// ── CONTRACT ROLL (AddOn 2026-12-07-a, fix/contract-roll-1207) ────────────────
//
// The ORDER side of the contract. NT8 resolves an order's contract at send time
// (its front month); the bars stay on the contract their subscription was opened
// on until a rebuild. The AddOn now reports, per subscribed symbol, its front
// month, its bars contract and NT8's next rollover — on the subscribed ACK and on
// every heartbeat — and Go's pre-roll gate (trader/contract_preroll.go) refuses
// new entries until bars and orders agree.

// OrderContractFact is the AddOn's latest order-contract report for a symbol,
// with its source frame and receipt time (four-clock rule). A field the AddOn
// did not send stays empty/zero — never filled in here.
type OrderContractFact struct {
	Symbol       string
	FrontMonth   string    // the contract an ORDER resolves to (NT8's front month)
	BarsContract string    // the contract the AddOn's bars subscription is on
	NextContract string    // NT8's next contract ("" = NT8 named none)
	NextRollAt   time.Time // when NT8 makes NextContract front (zero = unknown)
	NextRollDate string    // that date as NT8's table states it ("2026-12-14")
	Source       string    // "subscribed" | "heartbeat"
	ReceivedAt   time.Time
}

// noteOrderContract records one report. A report with no front month is not a
// fact about orders and is ignored (an older AddOn never sends one).
func (s *TCPServer) noteOrderContract(r ContractReport, source string, at time.Time) {
	key := strings.ToUpper(strings.TrimSpace(r.Symbol))
	front := strings.TrimSpace(r.FrontMonth)
	if s == nil || key == "" || front == "" {
		return
	}
	f := OrderContractFact{
		Symbol: key, FrontMonth: front, BarsContract: strings.TrimSpace(r.BarsContract),
		NextContract: strings.TrimSpace(r.NextContract), NextRollDate: strings.TrimSpace(r.NextRollDate),
		Source: source, ReceivedAt: at,
	}
	if r.NextRollAtMs > 0 {
		f.NextRollAt = time.UnixMilli(r.NextRollAtMs)
	}
	s.rollMu.Lock()
	if s.orderFacts == nil {
		s.orderFacts = make(map[string]OrderContractFact)
	}
	prev, had := s.orderFacts[key]
	s.orderFacts[key] = f
	s.rollMu.Unlock()
	// One line per CHANGE (a steady 30 s heartbeat is not news).
	if !had || prev.FrontMonth != f.FrontMonth || prev.BarsContract != f.BarsContract || prev.NextContract != f.NextContract || !prev.NextRollAt.Equal(f.NextRollAt) {
		next := "n/a (NT8 named no next contract)"
		if f.NextContract != "" && !f.NextRollAt.IsZero() {
			next = fmt.Sprintf("%s from %s (%s)", f.NextContract, f.NextRollDate, f.NextRollAt.UTC().Format(time.RFC3339))
		}
		s.logger.Info(fmt.Sprintf("📜 order contract: %s orders=%s bars(AddOn)=%s next roll=%s (source=%s)",
			key, f.FrontMonth, nonEmpty(f.BarsContract, "n/a"), next, source))
	}
}

// OrderContract returns the AddOn's latest order-contract report for a symbol.
// ok=false = no report this process (an older AddOn, or none received yet).
func (s *TCPServer) OrderContract(symbol string) (OrderContractFact, bool) {
	if s == nil {
		return OrderContractFact{}, false
	}
	key := strings.ToUpper(strings.TrimSpace(symbol))
	s.rollMu.RLock()
	f, ok := s.orderFacts[key]
	s.rollMu.RUnlock()
	return f, ok
}

func nonEmpty(v, alt string) string {
	if strings.TrimSpace(v) == "" {
		return alt
	}
	return v
}

// NoteOrderContractForTest feeds one report through the production recorder
// (fixtures in other packages).
func (s *TCPServer) NoteOrderContractForTest(r ContractReport, source string, at time.Time) {
	s.noteOrderContract(r, source, at)
}

// ObserveContractForTest feeds a subscribed ACK's contract through the production
// observeContract (fixtures in other packages).
func (s *TCPServer) ObserveContractForTest(symbol, contract string, at time.Time) {
	s.observeContract(symbol, contract, at)
}

// RollFromNT8Table reports whether a roll ACK's front_source names NT8's OWN
// front month (the rolling name + MasterInstrument rollover expiry, "rolling…")
// rather than the AddOn's date-rule fallback. "" (an older AddOn that does not
// say) reads TRUE. Since audit-fix R4 G1 it only words the post_roll reason:
// EVERY in-process contract change latches post_roll, whatever its source (the
// roll record sticks — a later ACK naming the same contract returns early — so
// a fallback-named change must not be the one that lets entries resume on a
// mentor state seeded on the old contract).
func RollFromNT8Table(source string) bool {
	src := strings.ToLower(strings.TrimSpace(source))
	return src == "" || strings.HasPrefix(src, "rolling")
}

// EnqueueBarUpdateForTest posts one bar_update through the PRODUCTION enqueue
// (the reader goroutine's call) without draining it — fixtures in other
// packages reproduce a frame queued before a roll ACK and drained after it.
func (s *TCPServer) EnqueueBarUpdateForTest(symbol, timeframe, contract string, bars []Bar) {
	s.enqueueBarUpdate(symbol, timeframe, contract, bars)
}

// EnqueueBarHistoricalForTest posts one bars_historical batch through the
// PRODUCTION enqueue without draining it.
func (s *TCPServer) EnqueueBarHistoricalForTest(symbol, timeframe, contract string, bars []Bar) {
	s.enqueueBarHistoricalContract(symbol, timeframe, contract, bars)
}

// DrainBarIngestForTest applies every queued ingest message through the
// PRODUCTION applyBarIngest (the drain goroutine's body), in order, and
// returns how many it applied. Only for a server whose drain goroutine is not
// running (NewTCPServer without Start).
func (s *TCPServer) DrainBarIngestForTest() int {
	n := 0
	for {
		select {
		case msg := <-s.barIngestCh:
			s.applyBarIngest(msg)
			n++
		default:
			return n
		}
	}
}

// ── audit-fix R4 G6 — box-level episode starts ───────────────────────────────
//
// A held-entries contract state (today: "unknown") is a fact about the box's
// NT8 contract, not about a trader. Its owner push must be keyed by box-level
// facts and ONE episode start: the first trader to see the state starts the
// episode here, every trader on this server reads the same start, and the push
// key (kind|event) then dedups N traders to one push. R3 F4 keyed it by each
// trader's own first-seen beat — N traders, N pushes.

// ContractEpisodeStart returns the episode start recorded for key, recording
// now if none is.
func (s *TCPServer) ContractEpisodeStart(key string, now time.Time) time.Time {
	if s == nil {
		return now
	}
	s.contractEpMu.Lock()
	defer s.contractEpMu.Unlock()
	if s.contractEps == nil {
		s.contractEps = make(map[string]time.Time)
	}
	if t, ok := s.contractEps[key]; ok {
		return t
	}
	s.contractEps[key] = now
	return now
}

// EndContractEpisodes ends every episode whose key starts with prefix (the
// state left: the next one is a new episode with its own start).
func (s *TCPServer) EndContractEpisodes(prefix string) {
	if s == nil {
		return
	}
	s.contractEpMu.Lock()
	defer s.contractEpMu.Unlock()
	for k := range s.contractEps {
		if strings.HasPrefix(k, prefix) {
			delete(s.contractEps, k)
		}
	}
}
