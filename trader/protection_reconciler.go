package trader

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"vl/kernel"
	"vl/market"
	nt "vl/provider/ninjatrader"
	"vl/store"
)

// ── D5 — A POSITION WITHOUT PROTECTION (2026-09-07) ──────────────────────────
//
// C6 established that nothing rebuilds the bracket after a restart or a
// reconnect. The AddOn's placedBrackets is an in-memory Dictionary written in
// exactly one place — SubmitBracketOnEntryFill — and repopulated from nowhere.
// After NT8 restarts, the stop and target may still be resting at the broker
// (working orders survive and are re-synced) while OUR side has forgotten they
// exist; or they may be gone, and nothing notices.
//
// The 09-06 incident is the same hole reached by a different route: position
// 592 held no protection for 8h19m and NOTHING in this process was looking.
// Every mechanism we had watched orders it believed in. None asked the plain
// question: is there an open position, and does the broker hold a stop for it?
//
// OWNER RULING 2026-09-07: "a position without protection is the one case where
// acting beats reporting." So this raises the P0 AND places the stop.
//
// A24 GOVERNS THE UNKNOWNS, and there are three of them:
//   · no book, or a stale one            → say so, do nothing
//   · a protective order in an unreadable state → say so, do nothing
//   · protection present but not sized   → say so, do nothing
// Only "the broker holds NOTHING protective for an open position" is acted on.

type protectionAction int

const (
	protectionOK protectionAction = iota
	protectionUnknown
	protectionPlace
	protectionAlertOnly
	protectionFlatten
)

func (a protectionAction) String() string {
	switch a {
	case protectionOK:
		return "ok"
	case protectionPlace:
		return "place"
	case protectionAlertOnly:
		return "alert-only"
	case protectionFlatten:
		return "flatten"
	}
	return "unknown"
}

type protectionVerdict struct {
	Action  protectionAction
	Why     string
	StopPx  float64
	Source  string // accepted_risk | plan
	NeedQty int
	HaveQty int
	// PendingStuck (m203) is true when a protective stop has stayed in a
	// pending state past the bounded window: it STOPPED counting as coverage
	// this pass, and the caller must raise the deduped P0
	// "protection_pending_stuck" plus a counter tick.
	PendingStuck bool
}

// isProtectiveStopFor requires a stop order acting against the position.
// A bracket suffix identifies intent, but cannot override contradictory type
// or action. Missing shape is handled as unknown by adjudicateProtection.
func isProtectiveStopFor(o nt.NT8Order, side string) bool {
	if !strings.Contains(strings.ToLower(o.Type), "stop") {
		return false
	}
	act := strings.ToLower(strings.TrimSpace(o.Action))
	switch strings.ToUpper(strings.TrimSpace(side)) {
	case "LONG":
		return strings.Contains(act, "sell")
	case "SHORT":
		return strings.Contains(act, "buy")
	}
	return false
}

func sameSymbolLoose(a, b string) bool {
	a = strings.ToUpper(strings.TrimSpace(a))
	b = strings.ToUpper(strings.TrimSpace(b))
	if a == "" || b == "" {
		return true // the frame did not scope it; do not exclude on absence
	}
	return a == b || strings.HasPrefix(a, b) || strings.HasPrefix(b, a)
}

// protectionMentorStopEnabled — PROTECTION_MENTOR_STOP (default ON, REL17-F4
// safety fix). "0"/"false"/"off"/"no" disables the mentor-driver stop override
// and the through-price flatten; everything else (or unset) ships the fix.
func protectionMentorStopEnabled() bool {
	v := strings.TrimSpace(strings.ToLower(os.Getenv("PROTECTION_MENTOR_STOP")))
	return v != "0" && v != "false" && v != "off" && v != "no"
}

// mentorDriverCurrentStop returns the tightest CURRENT resting stop of the
// registered mentor live position for (symbol, side), and whether one exists.
// "Tightest" = the live leg stop closest to price in the protective direction:
// for a long the HIGHEST leg stop, for a short the LOWEST leg stop. Legs with no
// quantity do not carry a stop. It reads the registry under mentorExitMu (via
// mentorLivePosList) so it never races the exit-drive loop's write-back.
func (at *AutoTrader) mentorDriverCurrentStop(symbol, side string) (float64, bool) {
	if at == nil || !protectionMentorStopEnabled() {
		return 0, false
	}
	best := 0.0
	found := false
	long := strings.EqualFold(side, "LONG")
	// P1-B review P3 (2026-12-08): a FINISHED plan (its own receipts closed it)
	// or an orphaned one (a fresh book holds none of its orders) lingers 1-2
	// candles; for a short the LOWEST leg stop wins, so its dead break-even
	// could protect (or flatten) a new same-side lot. Skip such plans whenever
	// a live plan stands on the side; alone on the side they are still read.
	var plans []*mentorLivePos
	liveOnSide := false
	for _, lp := range at.mentorLivePosList() {
		if lp == nil || lp.Pos.Contracts <= 0 {
			continue
		}
		if !strings.EqualFold(lp.Pos.Symbol, symbol) || !strings.EqualFold(lp.Pos.Side, side) {
			continue
		}
		plans = append(plans, lp)
		if !at.mentorPlanDeadForStopRead(lp) {
			liveOnSide = true
		}
	}
	for _, lp := range plans {
		if liveOnSide && at.mentorPlanDeadForStopRead(lp) {
			continue
		}
		for _, leg := range lp.Legs {
			if leg.Qty <= 0 || leg.Stop <= 0 {
				continue
			}
			if !found {
				best, found = leg.Stop, true
				continue
			}
			if long {
				if leg.Stop > best {
					best = leg.Stop
				}
			} else {
				if leg.Stop < best {
					best = leg.Stop
				}
			}
		}
	}
	return best, found
}

// protectionFreshPrice returns the newest 1m bar CLOSE as the "last price" for
// the F4 through-check, but ONLY when it is FRESH — the same staleness rule the
// mentor stale-data block uses (kernel.StaleEntryGateFeed, ~75 s, CME-open/halt
// aware). No provider / no 1m bars / a stale feed → (0, false): the protective
// side cannot be judged, so the caller must NOT flatten.
//
// P1-b (REL17): StaleEntryGateFeed fail-opens (returns "not stale") whenever the
// CME is closed — during the 16:00–17:00 halt or the weekend an hours-old close
// would read as fresh. So the CME-open check is made FIRST: while the CME is
// closed there is no fresh price, full stop, and the caller places (never
// flattens) — a SWING4H held across the break is never flattened on a stale close.
func protectionFreshPrice(symbol string, now time.Time) (float64, bool) {
	if !kernel.IsCMEOpen(now) {
		return 0, false
	}
	if market.FuturesBarsProvider == nil {
		return 0, false
	}
	bars := market.FuturesBarsProvider(symbol, "1m", 1)
	if len(bars) == 0 {
		return 0, false
	}
	newest := bars[len(bars)-1]
	// FeedStaleAt = the B4 wall rule OR the monotonic receipt age (release
	// #22): a backward wall step can no longer make a dead feed's last close
	// read as fresh. The clock-step entry hold is NOT consulted here —
	// protection is never frozen by a clock step.
	if stale, _ := kernel.FeedStaleAt(symbol, newest.OpenTime, now); stale {
		return 0, false
	}
	return newest.Close, true
}

// adjudicateProtection is PURE. It answers one question: does the broker hold a
// live stop covering this open position? When the position is a registered
// mentor live position, the price to place is the driver's CURRENT stop (the
// tightest live leg stop) instead of the accepted-risk / plan stop, and a stop
// already through the FRESH last price flattens rather than places.
func adjudicateProtection(symbol, side string, posQty int, book []nt.NT8Order, haveBook bool,
	acceptedStop *float64, planStop float64, mentorStop *float64, freshPrice *float64) protectionVerdict {
	return adjudicateProtectionWith(symbol, side, posQty, book, haveBook, acceptedStop, planStop, mentorStop, nil, freshPrice, "", time.Time{})
}

// knownBrokerStop is the TIGHTEST stop the broker is known to have held for
// the position's own signal (P2-1): a stop this process MOVED (auto-BE / trail,
// TCPTrader.KnownStopForSignal) or the newest "<signal>-sl" price in the
// persisted F12 book history. From names which, for the log and the alert.
type knownBrokerStop struct {
	Px   float64
	From string
}

// stopTighter reports whether a is TIGHTER than b for the position side: a
// long's stop higher, a short's stop lower (closer to price, less risk).
func stopTighter(side string, a, b float64) bool {
	if strings.EqualFold(strings.TrimSpace(side), "SHORT") {
		return a < b
	}
	return a > b
}

// stopThrough reports whether a FRESH last price is already through the stop:
// the stop would have filled, so placing it would put it behind the market.
func stopThrough(side string, price, stop float64) bool {
	if strings.EqualFold(strings.TrimSpace(side), "LONG") {
		return price <= stop
	}
	return price >= stop
}

// protectiveSLNameRe (m217) matches a protective-stop order name: "-sl" or a
// numbered leg "-sl2" / "-sl3" (the "-sl"-only HasSuffix missed leg 2/3).
var protectiveSLNameRe = regexp.MustCompile(`(?i)-sl[0-9]*$`)

// isProtectiveSLName reports whether an order name is a protective-stop name
// ("<signal>-sl", "<signal>-sl2", "<signal>-sl3", …).
func isProtectiveSLName(name string) bool {
	return protectiveSLNameRe.MatchString(strings.TrimSpace(name))
}

// pendingSLSeen records the last sighting of a pending -sl order, so a stop
// stuck UNCHANGED (same stopPrice + quantity) for 3 consecutive passes is
// flagged. Purely observational — it never changes coverage.
type pendingSLSeen struct {
	StopPrice float64
	Qty       int
	Count     int
}

// pendingSLSeenMap keys pending -sl sightings by trader id + order name. Each
// key is written by exactly one trader's monitor goroutine (single writer).
var pendingSLSeenMap sync.Map // trader id + "|" + order name → *pendingSLSeen

// pendingSLStuckSeen records a pending -sl sighting and reports whether the SAME
// (name, stopPrice, qty) has now been pending for 3 consecutive passes (stuck).
func pendingSLStuckSeen(traderID, name string, stopPrice float64, qty int) bool {
	key := traderID + "|" + name
	v, _ := pendingSLSeenMap.LoadOrStore(key, new(pendingSLSeen))
	p := v.(*pendingSLSeen)
	if p.StopPrice == stopPrice && p.Qty == qty {
		p.Count++
	} else {
		p.StopPrice = stopPrice
		p.Qty = qty
		p.Count = 1
	}
	return p.Count >= 3
}

// clearPendingSLSeen drops the sighting record for an order once it is no
// longer pending (it went live, was cancelled, or left the book).
func clearPendingSLSeen(traderID, name string) {
	pendingSLSeenMap.Delete(traderID + "|" + name)
}

// adjudicateProtectionWith is adjudicateProtection plus P2-1's known broker
// stop. PURE except for the m217 pending-SL stuck bookkeeping: traderID+now
// feed the 3-consecutive-unchanged-pass alert (observational only — it never
// changes coverage). The price order for a non-mentor position is: the tightest
// stop the broker is KNOWN to have held (never placed wider than it — a BE move
// must never be undone by the net), else the accepted-risk stop, else the
// plan's.
func adjudicateProtectionWith(symbol, side string, posQty int, book []nt.NT8Order, haveBook bool,
	acceptedStop *float64, planStop float64, mentorStop *float64, brokerStop *knownBrokerStop, freshPrice *float64,
	traderID string, now time.Time) (v protectionVerdict) {

	if posQty <= 0 {
		return protectionVerdict{Action: protectionOK, Why: "no open position"}
	}
	if !haveBook {
		return protectionVerdict{Action: protectionUnknown, NeedQty: posQty,
			Why: "no broker book — whether this position is protected is UNKNOWN, and an unknown is not a licence to place a second stop"}
	}

	covered, liveStops, unreadable, unsized := 0, 0, 0, 0
	localOnly, dying := 0, 0
	pendingStuck := false
	for i := range book {
		o := book[i]
		if !sameSymbolLoose(o.Symbol, symbol) {
			continue
		}
		// F12 (port of #117 52134afc): a "-sl" NAME is intent, not coverage. A
		// named order whose shape is unreadable, and that is live (or whose state
		// cannot be read), is POSSIBLE protection — neither coverage nor absence
		// is proved.
		namedStop := isProtectiveSLName(o.Name)
		if namedStop && (strings.TrimSpace(o.Type) == "" || strings.TrimSpace(o.Action) == "") &&
			(o.IsLiveAtExchange() || !o.IsStateReadable()) {
			unreadable++
			continue
		}
		if !isProtectiveStopFor(o, side) {
			continue
		}
		if !o.IsStateReadable() {
			unreadable++
			continue
		}
		if o.IsLiveAtExchange() {
			// A live -sl counts its OWN quantity. A pending sighting it carried
			// has resolved.
			if namedStop && traderID != "" {
				clearPendingSLSeen(traderID, o.Name)
			}
			liveStops++
			if o.Quantity <= 0 {
				unsized++
				continue
			}
			covered += o.Quantity
			continue
		}
		// Not live at the exchange.
		if namedStop && o.Liveness() == nt.LivenessPending {
			// m217: a pending -sl ALWAYS counts as cover by its own quantity
			// (m198's deferral and m203's stop-counting bound are gone). Stuck is
			// ALERT-ONLY: the same (name, stopPrice, qty) pending on 3 consecutive
			// passes raises the P0, but the order keeps counting and never places.
			if o.Quantity > 0 {
				covered += o.Quantity
			} else {
				unsized++
			}
			if traderID != "" && pendingSLStuckSeen(traderID, o.Name, o.StopPrice, o.Quantity) {
				pendingStuck = true
			}
			continue
		}
		// Dying / local-only / terminal: present, but not protection.
		if namedStop && traderID != "" {
			clearPendingSLSeen(traderID, o.Name)
		}
		switch {
		case o.IsHeldLocally():
			localOnly++
		case o.IsCancelInFlight():
			dying++
		}
	}

	if pendingStuck {
		// A pending -sl has been unchanged for 3 passes. Every verdict that
		// follows carries PendingStuck so the caller raises the deduped
		// "protection_pending_stuck" P0 exactly once (by event id) — ALERT only.
		defer func() { v.PendingStuck = true }()
	}
	if covered >= posQty {
		return protectionVerdict{Action: protectionOK, NeedQty: posQty, HaveQty: covered,
			Why: fmt.Sprintf("%d protective stop(s) at the exchange cover %d of %d (live + settling)", liveStops, covered, posQty)}
	}
	if unreadable > 0 {
		return protectionVerdict{Action: protectionUnknown, NeedQty: posQty, HaveQty: covered,
			Why: fmt.Sprintf("%d protective order(s) in a state this build cannot read — treating as possibly live and taking no action", unreadable)}
	}
	if unsized > 0 {
		return protectionVerdict{Action: protectionUnknown, NeedQty: posQty, HaveQty: covered,
			Why: fmt.Sprintf("%d protective stop(s) carry no quantity — coverage UNKNOWN, so no second stop is placed", unsized)}
	}
	if covered > 0 {
		// m217 partial cover: ALERT-ONLY, never place (a second stop beside an
		// existing one risks a double exit — the pre-#43 behaviour).
		return protectionVerdict{Action: protectionAlertOnly, NeedQty: posQty, HaveQty: covered,
			Why: fmt.Sprintf("PARTIALLY protected: %d of %d covered (live + settling) — raised, not placed", covered, posQty)}
	}

	// covered == 0: NOTHING protective at the exchange. The only placement path.
	notProtection := ""
	if localOnly > 0 || dying > 0 {
		notProtection = fmt.Sprintf(" (%d held locally by NT8 and %d being cancelled — present, but not protection at the exchange)", localOnly, dying)
	}
	// REL17-F4: a registered mentor live position places at the driver's CURRENT
	// stop, never the original. If a FRESH last price is already through that
	// stop, the stop would have filled — flatten at market instead of placing a
	// stop that is already behind the market.
	if mentorStop != nil && *mentorStop > 0 {
		checked := " — no fresh last price, so the protective side could NOT be checked"
		if freshPrice != nil && *freshPrice > 0 {
			long := strings.EqualFold(side, "LONG")
			through := (long && *freshPrice <= *mentorStop) || (!long && *freshPrice >= *mentorStop)
			if through {
				return protectionVerdict{Action: protectionFlatten, StopPx: *mentorStop,
					NeedQty: posQty,
					Why:     fmt.Sprintf("NO protective order at the broker and the mentor driver's stop %.2f is already through the fresh last price %.2f — the stop would have filled, so the position is flattened", *mentorStop, *freshPrice)}
			}
			checked = fmt.Sprintf(" — fresh last price %.2f is on the protective side", *freshPrice)
		}
		return protectionVerdict{Action: protectionPlace, StopPx: *mentorStop, Source: "mentor_driver",
			NeedQty: posQty,
			Why: "NO protective order at the broker for an open mentor position" + notProtection +
				fmt.Sprintf("%s; placing the driver's CURRENT (moved BE/1:1/trail) stop, not the original", checked)}
	}
	// P2-1 (release #22 rescan): a stop the broker is KNOWN to have held for
	// THIS position's signal — moved by auto-BE / a trail, or read from the
	// book history — is the floor. The plan stop (armed_orders.stop_px) and
	// the accepted-risk stop are the ORIGINAL; placing either after a BE move
	// re-opens the risk the move removed (654: plan 30551.25 vs BE 30456.50 =
	// 94.75 pts, $189.50). The B1 widen ban guards move_stop only, so this is
	// where the net must refuse to widen.
	if brokerStop != nil && brokerStop.Px > 0 {
		px, src := brokerStop.Px, "broker_stop("+brokerStop.From+")"
		if acceptedStop != nil && *acceptedStop > 0 && stopTighter(side, *acceptedStop, px) {
			px, src = *acceptedStop, "accepted_risk"
		}
		if freshPrice != nil && *freshPrice > 0 && stopThrough(side, *freshPrice, px) {
			return protectionVerdict{Action: protectionFlatten, StopPx: px, Source: src,
				NeedQty: posQty,
				Why:     fmt.Sprintf("NO protective order at the broker and the tightest known stop %.2f (%s) is already through the fresh last price %.2f — the stop would have filled, so the position is flattened", px, src, *freshPrice)}
		}
		checked := " — no fresh last price, so the protective side could NOT be checked"
		if freshPrice != nil && *freshPrice > 0 {
			checked = fmt.Sprintf(" — fresh last price %.2f is on the protective side", *freshPrice)
		}
		planNote := ""
		if planStop > 0 && math.Abs(planStop-px) > 1e-9 {
			planNote = fmt.Sprintf(", NOT the plan's original %.2f", planStop)
		}
		return protectionVerdict{Action: protectionPlace, StopPx: px, Source: src,
			NeedQty: posQty,
			Why: "NO protective order at the broker for an open position" + notProtection +
				fmt.Sprintf(" — placing the TIGHTEST stop the broker is known to have held (%.2f from %s)%s%s", px, src, planNote, checked)}
	}
	if acceptedStop != nil && *acceptedStop > 0 {
		return protectionVerdict{Action: protectionPlace, StopPx: *acceptedStop, Source: "accepted_risk",
			NeedQty: posQty, Why: "NO protective order at the broker for an open position" + notProtection + " — placing the stop the broker itself accepted"}
	}
	if planStop > 0 {
		return protectionVerdict{Action: protectionPlace, StopPx: planStop, Source: "plan",
			NeedQty: posQty, Why: "NO protective order at the broker for an open position" + notProtection + ", and no accepted-risk record — placing the plan's composed stop"}
	}
	return protectionVerdict{Action: protectionAlertOnly, NeedQty: posQty,
		Why: "NO protective order at the broker for an open position" + notProtection + ", and NO price to place one at (no accepted-risk record, no composed plan stop) — raised, not invented"}
}

// ── THE WIRED HALF ───────────────────────────────────────────────────────────

// protectionUnprotected counts positions found with NO protection at the
// broker, for the boot line. A COUNTER, never an inference (checklist 35).
var protectionUnprotected sync.Map // trader id → *int64

// protectionOverCovered (m198 #43-A) counts positions found with MORE live
// protective quantity than contracts — the double-stop symptom (two stops for
// one contract). Counted, never inferred (checklist 35). NOT auto-cancelled
// here; that is #45.
var protectionOverCovered sync.Map // trader id → *int64

// protectionLastAction throttles the log: a verdict repeats every minute while
// the condition lasts, and only a CHANGE is worth a line.
var protectionLastAction sync.Map // trader id + symbol + side → string

// protectionFlattenRetries counts the per-(trader,symbol,side) flatten close
// re-sends, so a failing flatten logs its retry count instead of a new P0 each
// pass (REL17-F4 P2: the alert is deduped, the close retry is not).
var protectionFlattenRetries sync.Map // trader id + symbol + side → int64

// protectionFlattenEpisode records the per-(trader,symbol,side) episode start
// (Unix ms) on the transition INTO flatten, so the P0 event id can carry it
// (P1-a: a STABLE id would suppress every later episode forever). Cleared when
// the verdict leaves flatten.
var protectionFlattenEpisode sync.Map // trader id + symbol + side → int64

// protectionPlaceEpisode is the same thing for the PLACE verdict (m438, #53):
// the episode start (Unix ms) stamped on the transition INTO protectionPlace.
// The P0 event id used to carry now.UnixMilli() — a NEW id every 1-minute pass —
// so a stop that stayed refused / unconfirmed wrote a new in-app P0 row and a
// new owner push every minute (8 Telegram messages in 8 minutes, then the hourly
// budget was gone for FEED DOWN too). One id per episode now; the placement
// attempt itself still runs every pass. Cleared when the verdict leaves place.
var protectionPlaceEpisode sync.Map // trader id + symbol + side → int64

// protectionSends is what the owner was told, and what went out, in the current
// place / flatten episode.
type protectionSends struct {
	// told: a P0 of this episode really said its order could NOT be sent. Only the
	// FIRST P0 of an episode is raised (its event id is the episode's), so a refusal
	// after a send is silent: "now SENT" would then answer a message nobody got.
	told bool
	sent bool // an order of this episode was sent
}

// protectionSendState: trader id + symbol + side → protectionSends. When a retry
// sends an order the owner was told could not be sent, he must hear that too: told
// to set a stop (or close) by hand, he would otherwise add one beside the bot's.
var protectionSendState sync.Map

func sendsSoFar(key string) protectionSends {
	if v, ok := protectionSendState.Load(key); ok {
		return v.(protectionSends)
	}
	return protectionSends{}
}

// noteSendOutcome records one pass of an episode. told = a P0 that says its order
// could NOT be sent was raised by this pass; nowSent = this pass sent one the
// owner was told could not be, and answered it (once).
func noteSendOutcome(key string, failed, told, nowSent bool) {
	s := sendsSoFar(key)
	s.told = told || (s.told && !nowSent)
	s.sent = s.sent || !failed
	protectionSendState.Store(key, s)
}

// UnprotectedFound is the boot line's figure — READ from the counter (A11).
func UnprotectedFound(traderID string) int64 {
	if v, ok := protectionUnprotected.Load(traderID); ok {
		return atomic.LoadInt64(v.(*int64))
	}
	return 0
}

func incUnprotected(traderID string) {
	v, _ := protectionUnprotected.LoadOrStore(traderID, new(int64))
	atomic.AddInt64(v.(*int64), 1)
}

// incOverCovered (m198 #43-A) counts an over-covered position finding.
func incOverCovered(traderID string) {
	v, _ := protectionOverCovered.LoadOrStore(traderID, new(int64))
	atomic.AddInt64(v.(*int64), 1)
}

// OverCoveredFound (m198 #43-A) reads the over-coverage counter for the boot
// line (A11: READ, never assert).
func OverCoveredFound(traderID string) int64 {
	if v, ok := protectionOverCovered.Load(traderID); ok {
		return atomic.LoadInt64(v.(*int64))
	}
	return 0
}

// protectionPendingStuck (m203) counts passes where a protective stop has
// stayed pending past the bounded deferral window — the fail-open the bound
// closes. Counted, never inferred (checklist 35).
var protectionPendingStuck sync.Map // trader id → *int64

func incPendingStuck(traderID string) {
	v, _ := protectionPendingStuck.LoadOrStore(traderID, new(int64))
	atomic.AddInt64(v.(*int64), 1)
}

// PendingStuckFound (m203) reads the stuck-pending counter for the boot line.
func PendingStuckFound(traderID string) int64 {
	if v, ok := protectionPendingStuck.Load(traderID); ok {
		return atomic.LoadInt64(v.(*int64))
	}
	return 0
}

// protectionPricesFor resolves the two prices D5 may place at, in the owner's
// order of preference: the stop the BROKER accepted, else the plan's composed
// stop. Both may be absent, and absence is reported, never invented (A24).
func (at *AutoTrader) protectionPricesFor(symbol, side string) (signalID string, acceptedStop *float64, planStop float64) {
	if at == nil || at.store == nil {
		return "", nil, 0
	}
	// The open position row carries the entry's signal identity.
	if ps := at.store.Position(); ps != nil {
		if rows, err := ps.GetOpenPositions(at.id); err == nil {
			for _, r := range rows {
				if r != nil && strings.EqualFold(r.Symbol, symbol) &&
					strings.EqualFold(r.Side, side) && r.EntryOrderID != "" {
					signalID = r.EntryOrderID
					break
				}
			}
		}
	}
	// The plan's composed stop, from the arm that filled into this position.
	//
	// STRICTLY BY SIGNAL ID. ArmedOrderDB carries no symbol, so with no signal
	// id there is no way to prove a filled arm belongs to THIS position — and a
	// stop taken from another instrument's plan is worse than no stop at all.
	// An unidentifiable position therefore yields no price, and the verdict
	// becomes a P0 that places nothing and says why (A24: never invent).
	if signalID != "" {
		if ao := at.store.ArmedOrders(); ao != nil {
			if rows, err := ao.ListFilled(at.id, 20); err == nil {
				for _, r := range rows {
					if r.SignalID == signalID {
						planStop = r.StopPx
						break
					}
				}
			}
		}
	}
	// The broker's OWN accepted price wins over our composition of it.
	if ar := at.store.AcceptedRisk(); ar != nil && signalID != "" {
		if rows, err := ar.ForSignal(signalID); err == nil {
			for i := len(rows) - 1; i >= 0; i-- {
				if rows[i].AcceptedStopPx != nil && *rows[i].AcceptedStopPx > 0 {
					v := *rows[i].AcceptedStopPx
					acceptedStop = &v
					break
				}
			}
		}
	}
	return signalID, acceptedStop, planStop
}

// protectionHistoryLookback bounds the book-history scan for a signal's last
// "-sl" price. A swing held across a weekend is still inside it.
const protectionHistoryLookback = 14 * 24 * time.Hour

// knownBrokerStopFor (P2-1) returns the TIGHTEST stop the broker is known to
// have held for signalID: the stop this process last MOVED it to (auto-BE or a
// trail, recorded per signal by the TCPTrader after each sent move) and the
// newest "<signal>-sl"/"-sl2" price in the persisted F12 book history (which
// survives a restart, and still holds the price after the live book lost the
// order). Both absent → ok=false and the caller keeps the accepted/plan stop.
func (at *AutoTrader) knownBrokerStopFor(signalID, side string, now time.Time) (knownBrokerStop, bool) {
	var out knownBrokerStop
	if at == nil || strings.TrimSpace(signalID) == "" {
		return out, false
	}
	found := false
	consider := func(px float64, from string) {
		if px <= 0 {
			return
		}
		if !found || stopTighter(side, px, out.Px) {
			out, found = knownBrokerStop{Px: px, From: from}, true
		}
	}
	if k, ok := at.trader.(interface {
		KnownStopForSignal(signalID, side string) (float64, bool)
	}); ok {
		if px, ok := k.KnownStopForSignal(signalID, side); ok {
			consider(px, "moved this process")
		}
	}
	if at.store != nil {
		if _, account, _ := at.brokerBook(); account != "" {
			row, err := at.store.NT8OrderSnapshots().LatestWithOrderNamed(account, signalID+"-sl",
				now.Add(-protectionHistoryLookback).UnixMilli())
			if err != nil {
				at.logWarnf("🧷 protection: book-history read for signal %s failed — the moved stop (if any) still applies: %v", shortID(signalID), err)
			} else if row != nil {
				var orders []nt.NT8Order
				if jerr := json.Unmarshal([]byte(row.OrdersJSON), &orders); jerr == nil {
					for _, o := range orders {
						if o.Name == signalID+"-sl" || o.Name == signalID+"-sl2" || o.Name == signalID+"-sl3" {
							consider(o.StopPrice, fmt.Sprintf("book snapshot %d", row.ID))
						}
					}
				}
			}
		}
	}
	return out, found
}

// sweepStaleProtectionState deletes this trader's per-(symbol, side) protection
// state — protectionLastAction, protectionFlattenEpisode, protectionPlaceEpisode, protectionFlattenRetries, protectionSendState —
// for every key whose (symbol, side) is NOT in the positions just read. It runs
// only on a successful positions read, so a read error never forgets state (A24).
func (at *AutoTrader) sweepStaleProtectionState(positions []map[string]interface{}) {
	live := make(map[string]bool)
	for _, p := range positions {
		symbol, _ := p["symbol"].(string)
		side, _ := p["side"].(string)
		if symbol == "" || side == "" {
			continue
		}
		live[symbol+"|"+side] = true
	}
	prefix := at.id + "|"
	sweep := func(m *sync.Map) {
		m.Range(func(k, _ any) bool {
			key, ok := k.(string)
			if !ok || !strings.HasPrefix(key, prefix) {
				return true
			}
			rest := strings.TrimPrefix(key, prefix) // symbol|side
			if !live[rest] {
				m.Delete(k)
			}
			return true
		})
	}
	sweep(&protectionLastAction)
	sweep(&protectionFlattenEpisode)
	sweep(&protectionPlaceEpisode)
	sweep(&protectionFlattenRetries)
	sweep(&protectionSendState)
}

// reconcileProtectionAt is the D5 pass. It runs on the 1-minute monitor beat and
// on the reconnect edge. now is the caller's clock (A28).
//
// IT IS DELIBERATELY NOT IN maybeManageArmedOrders. That path returns early
// unless day_plan is enabled (armed_executor.go), and a position is unprotected
// regardless of day_plan. A safety check that a config flag can silence is not
// a safety check.
//
// LOOK TWICE (2026-11-24): a verdict that would place, flatten or alert is only
// a HOLD on the first look; protection_look_twice.go decides when it may act.
func (at *AutoTrader) reconcileProtectionAt(now time.Time, trigger string) {
	at.protectionPass(now, trigger, nil)
}

// protectionPass is one look. relook is nil on a beat (monitor / reconnect) and
// the Run's stop context on the background re-look, which only serves the open
// holds: it leaves every per-beat bookkeeping (the m217 pending-SL counter, the
// m469 UNVERIFIED spell, the over-covered counter) to the beats. more reports
// whether a hold is still open.
func (at *AutoTrader) protectionPass(now time.Time, trigger string, relook context.Context) (more bool) {
	if at == nil || at.exchange != "ninjatrader" {
		return false
	}
	defer func() {
		if rec := recover(); rec != nil {
			at.logWarnf("🧷 protection reconcile panicked and was contained: %v", rec)
		}
	}()
	at.protMu.Lock() // one pass at a time: a beat and a re-look never judge together
	defer at.protMu.Unlock()
	if at.trader == nil {
		return false
	}
	if relook != nil && relook.Err() != nil {
		return false // stopped while waiting for the lock
	}
	confirm := protectionConfirm()
	if confirm == 0 {
		at.protHolds = nil
		if relook != nil {
			return false
		}
	}
	srv := at.protectionServer()
	if relook != nil && srv == nil {
		return false // no wire to look at
	}
	passStart := at.beginProtectionLookLocked(srv, confirm)
	if relook != nil {
		now = passStart // the re-look has no clock of its own
	}
	defer func() {
		at.expireProtectionHoldsLocked(srv)
		if relook != nil && len(at.protHolds) == 0 && at.protRelookRun == relook {
			at.protRelookRun, at.protRelookWake = nil, nil // under protMu: a beat that opens a hold now starts a new one
		}
		more = len(at.protHolds) > 0
		if relook == nil {
			at.armProtectionRelookLocked()
		}
	}()

	positions, err := at.trader.GetPositions()
	if err != nil {
		at.restartProtectionHoldsLocked()
		if relook != nil {
			return // the beat says it; this is not a look
		}
		// A24: a read failure is not "flat". Say so and do nothing.
		at.logWarnf("🧷 protection UNVERIFIED (%s): positions unreadable: %v — no action taken", trigger, err)
		// m469: the broker cannot be read, so whether a position is open comes
		// from the bot's own table; with one open, a long spell is a P0.
		at.noteProtectionUnverified(now, at.holdingOpenPosition, "NinjaTrader's positions cannot be read")
		return
	}
	// P1-c (REL17-F4): after a SUCCESSFUL positions read (including the empty
	// case), drop this trader's protection state for every (symbol, side) that
	// is no longer held. Without this, a side that flattened stays "flatten" in
	// protectionLastAction forever — the position closed, so no later pass ever
	// visits the key — and the NEXT naked-and-through episode on that side reads
	// changed=false and flattens SILENTLY (no P0, no episode stamp). A read error
	// changes nothing (A24: an unreadable book is not a licence to forget state).
	at.sweepStaleProtectionState(positions)
	at.dropStaleProtectionHoldsLocked(positions)
	if len(positions) == 0 {
		protectionUnverifiedSince.Delete(at.id) // flat: nothing left to verify
		return
	}
	unverified := "" // m469: the first position this pass could not verify

	book, have, age, bookAt, bookLate, account := at.protectionBook(now)
	if have && snapshotMaxAge() > 0 && age > snapshotMaxAge() {
		// A book older than the bound answers about the past. The reconnect
		// edge in particular fires BEFORE any fresh snapshot: the AddOn sends
		// hello, accounts, balances and positions on connect, but no
		// order_snapshot until its next beat.
		have = false
	}

	// m217: bound the pending-SL sighting map — drop records for orders that
	// have LEFT the book entirely (rejected, filled, or the snapshot moved on).
	// Without this, a later same-named order would read a stale sighting as
	// stuck. Only with a FRESH book (a stale/absent book must not forget state,
	// A24).
	if have && relook == nil {
		bookNames := make(map[string]bool, len(book))
		for i := range book {
			bookNames[book[i].Name] = true
		}
		prefix := at.id + "|"
		pendingSLSeenMap.Range(func(k, _ any) bool {
			key, ok := k.(string)
			if !ok || !strings.HasPrefix(key, prefix) {
				return true
			}
			if !bookNames[strings.TrimPrefix(key, prefix)] {
				pendingSLSeenMap.Delete(k)
			}
			return true
		})
	}

	stuckID := at.id
	if relook != nil {
		stuckID = "" // m217 counts consecutive BEATS
	}
	holdKeys := protectionHoldKeys(positions)
	twoRows := protectionTwoRows(positions)
	if relook == nil {
		defer at.alertTwoRowsLocked(twoRows, now) // last: a database write must not delay a look
	}
	for i, p := range positions {
		symbol, _ := p["symbol"].(string)
		side, _ := p["side"].(string)
		qtyF, _ := p["quantity"].(float64)
		qty := int(math.Round(qtyF))
		if qty <= 0 || symbol == "" || side == "" {
			continue
		}
		holdKey := holdKeys[i]
		if relook != nil && at.protHolds[holdKey] == nil {
			continue // a re-look serves the open holds only
		}
		signalID, acceptedStop, planStop := at.protectionPricesFor(symbol, side)
		// REL17-F4: the registered mentor live position's CURRENT driver stop
		// wins over the accepted-risk / plan stop when a stop must be placed.
		mentorStop, hasMentorStop := at.mentorDriverCurrentStop(symbol, side)
		var mentorStopP *float64
		if hasMentorStop {
			mentorStopP = &mentorStop
		}
		// The through-check may only use a FRESH 1m close (never markPrice, never
		// the entry fallback). nil = no fresh price → the caller must not flatten.
		var freshPriceP *float64
		if fp, ok := protectionFreshPrice(symbol, now); ok {
			freshPriceP = &fp
		}
		var ksPtr *knownBrokerStop
		v := adjudicateProtectionWith(symbol, side, qty, book, have, acceptedStop, planStop, mentorStopP, nil, freshPriceP, stuckID, now)
		// P2-1: only a verdict that would PLACE a non-mentor stop asks for the
		// tightest stop the broker is known to have held (the book-history read
		// is a database scan; a protected position never pays for it).
		if (v.Action == protectionPlace || (v.Action == protectionAlertOnly && v.HaveQty == 0)) && v.Source != "mentor_driver" && !hasMentorStop {
			if ks, ok := at.knownBrokerStopFor(signalID, side, now); ok {
				ksPtr = &ks
				v = adjudicateProtectionWith(symbol, side, qty, book, have, acceptedStop, planStop, mentorStopP, ksPtr, freshPriceP, stuckID, now)
			}
		}
		if v.Action == protectionUnknown && unverified == "" {
			unverified = fmt.Sprintf("%s %s ×%d — %s", side, symbol, qty, v.Why)
		}
		if confirm > 0 {
			switch v.Action {
			case protectionOK:
				if h := at.protHolds[holdKey]; h != nil && bookLate {
					at.holdOnLateCoverLocked(h, symbol, side, qty, positionAvg(p), passStart, trigger)
				} else {
					at.dropProtectionHoldLocked(holdKey, "a stop covers it")
				}
				if relook != nil {
					at.noteProtectionCovered(symbol, side)
				}
			case protectionUnknown:
				if h := at.protHolds[holdKey]; h != nil {
					h.restart() // cover could not be read: not a look (and not one for the 70 s either)
				}
			default:
				if v.Action == protectionAlertOnly && at.protHolds[holdKey] == nil && at.lastProtectionAction(symbol, side) == v.Action.String() {
					break // already raised and still standing: actOnProtection stays silent, no look to take
				}
				if srv == nil {
					continue
				}
				var own protRowSum // read before the evidence, like every database read of the pass
				if v.Action == protectionPlace && len(twoRows[symbol+"|"+side]) > 1 {
					own = at.ownOpenRow(account, symbol, side)
				}
				proof := at.protectionMayActLocked(v, holdKey, symbol, side, qty, positionAvg(p), srv, account, bookAt, bookLate, passStart, confirm, trigger)
				if proof == nil {
					continue // a hold sends nothing
				}
				stopQty := qty
				if rows := twoRows[symbol+"|"+side]; v.Action == protectionPlace && len(rows) > 1 {
					stopQty = protectionOwnStopQty(qty, rows, own.qty, own.avg, protectionTick(symbol))
				}
				at.actOnConfirmed(v, symbol, side, stopQty, signalID, trigger, age, now, proof.check)
				at.finishProtectionActLocked(holdKey, v, proof)
				continue
			}
			if relook != nil && (v.Action == protectionOK || v.Action == protectionUnknown) {
				continue // the beat's bookkeeping
			}
		}
		at.actOnProtection(v, symbol, side, qty, signalID, trigger, age, now)
	}
	if relook != nil {
		return
	}
	if unverified != "" {
		// the broker reports this position open, so a position IS open.
		at.noteProtectionUnverified(now, func() bool { return true }, unverified)
	} else {
		protectionUnverifiedSince.Delete(at.id) // every open position verified
	}
	return
}

// protectionBook is liveBook plus the receive instant, whether the book was written
// late, and the account it came from (look-twice compares receive instants, never
// ages).
func (at *AutoTrader) protectionBook(now time.Time) (orders []nt.NT8Order, have bool, age time.Duration, bookAt time.Time, late bool, account string) {
	cache, account, _ := at.brokerBook()
	if cache == nil {
		return nil, false, 0, time.Time{}, false, account
	}
	snap, at0, late, ok := cache.LatestOrder(account)
	if !ok || at0.IsZero() {
		return nil, false, 0, time.Time{}, false, account
	}
	return snap.Orders, true, now.Sub(at0), at0, late, account
}

// protectionUnverifiedAlertAfter (m469) is how long the reconciler may go
// without being able to verify protection, while a position is open, before
// the owner gets a P0. Evidence (bot logs 10-03..11-06, the 1-minute "protection
// UNVERIFIED" lines, grouped into spells): the short spells - a reconnect, the
// book's first snapshot after it - lasted 1, 2, 2, 4, 6, 6 and 7 minutes; the
// rest were hours long (NinjaTrader closed). 10 minutes is above every short
// spell, and a position whose stop nobody can see for 10 minutes is news.
const protectionUnverifiedAlertAfter = 10 * time.Minute

// protectionUnverifiedSince: trader id -> Unix ms of the first pass of the
// current UNVERIFIED spell. A pass that verifies every open position, or reads
// the book flat, ends the spell; the next one is a new episode (new event id).
var protectionUnverifiedSince sync.Map

// noteProtectionUnverified records one UNVERIFIED pass and raises ONE P0 per
// spell once it has lasted protectionUnverifiedAlertAfter with a position open.
// It never acts on the position: an unreadable book is still not a licence to
// place or flatten (A24) - it only tells the owner to look. positionOpen is
// asked only once the spell is long enough (it is a store read, and NT8 closed
// overnight is an hours-long spell read every minute).
func (at *AutoTrader) noteProtectionUnverified(now time.Time, positionOpen func() bool, what string) {
	startMs := now.UnixMilli()
	if v, loaded := protectionUnverifiedSince.LoadOrStore(at.id, startMs); loaded {
		startMs = v.(int64)
	}
	since := time.UnixMilli(startMs)
	if now.Sub(since) < protectionUnverifiedAlertAfter || !positionOpen() {
		return
	}
	at.emitAlert("P0", alertKindProtectionUnverified,
		fmt.Sprintf("unverified:%d", startMs),
		"Open position — its stop cannot be verified",
		fmt.Sprintf("Since %s CT (%s) the bot cannot tell whether the open position is protected: %s. Nothing is placed or closed while it cannot see. Check NinjaTrader on Windows (connection, the position and its stop) now.",
			kernel.TableTimeCT(since), spanHM(now.Sub(since)), what))
}

// lastProtectionAction is the verdict this (symbol, side) was last acted on with.
func (at *AutoTrader) lastProtectionAction(symbol, side string) string {
	if prev, ok := protectionLastAction.Load(at.id + "|" + symbol + "|" + side); ok {
		return prev.(string)
	}
	return ""
}

// noteProtectionCovered records that a re-look found the position covered: the
// place / flatten / alert episode ends there, as it does on a beat. Without it a
// stop lost again before the next beat would read as the SAME episode and the
// second emergency order would go out with no P0.
func (at *AutoTrader) noteProtectionCovered(symbol, side string) {
	if at.lastProtectionAction(symbol, side) == "" {
		return // nothing was ever acted on
	}
	key := at.id + "|" + symbol + "|" + side
	protectionLastAction.Store(key, protectionOK.String())
	protectionFlattenEpisode.Delete(key)
	protectionFlattenRetries.Delete(key)
	protectionPlaceEpisode.Delete(key)
}

// actOnProtection acts on a verdict with nothing between it and the send (a
// verdict that sends nothing, or the PROTECTION_CONFIRM_MS=0 single look).
func (at *AutoTrader) actOnProtection(v protectionVerdict, symbol, side string, qty int,
	signalID, trigger string, bookAge time.Duration, now time.Time) {
	at.actOnConfirmed(v, symbol, side, qty, signalID, trigger, bookAge, now, nil)
}

// actOnConfirmed sends FIRST and records, counts and alerts after: an alert is a
// database write (busy timeout 5 s) and must not stand between the evidence and
// the order. guard is the last step before the order frame; when it says no,
// nothing is written and nothing is recorded.
func (at *AutoTrader) actOnConfirmed(v protectionVerdict, symbol, side string, qty int,
	signalID, trigger string, bookAge time.Duration, now time.Time, guard func() error) {

	var placeErr error
	var flatOutcome marketFlatOutcome
	stopSignal := signalID
	switch v.Action {
	case protectionPlace:
		if stopSignal == "" {
			stopSignal = fmt.Sprintf("recon-%s-%d", strings.ToLower(symbol), now.UnixMilli())
		}
		placeErr = at.placeProtectiveStopIf(symbol, side, qty, v.StopPx, stopSignal, "d5-reconciler:"+trigger, guard)
		if errors.Is(placeErr, nt.ErrSendWithheld) {
			return
		}
	case protectionFlatten:
		// m471 L2-2: an emergency close is a MARKET close (CloseLong/CloseShort +
		// bracket cancel), never the limit ladder — a favorable-side limit above a
		// falling market never fills, and this synthesized position has no
		// durable identity for the ladder's market fallback. It goes through the
		// L2-1 in-flight guard, so a pass inside the hold of an earlier market
		// close sends nothing and a resting limit exit is escalated, not stacked.
		flatOutcome = at.flattenPositionAtMarket(&store.TraderPosition{TraderID: at.id, Symbol: symbol, Side: side},
			"protection-through-stop", now, guard)
		if flatOutcome == marketFlatWithheld {
			return
		}
	}

	key := at.id + "|" + symbol + "|" + side
	prevAction := at.lastProtectionAction(symbol, side)
	changed := prevAction != v.Action.String()
	protectionLastAction.Store(key, v.Action.String())

	// P1-a (REL17): the flatten episode is bounded by the verdict LEAVING
	// flatten. A later flatten is a NEW episode and must raise a NEW P0 (its
	// event id carries the new episode start). Leaving clears both the episode
	// start and the retry count, so a new episode counts from 1.
	if v.Action != protectionFlatten && prevAction == "flatten" {
		protectionFlattenEpisode.Delete(key)
		protectionFlattenRetries.Delete(key)
	}
	// m438: the place episode ends when the verdict LEAVES place; the next
	// naked spell is a new episode with a new id (and so a new alert + push).
	if v.Action != protectionPlace {
		protectionPlaceEpisode.Delete(key)
	}
	if changed { // another verdict: another episode, no outcome yet
		protectionSendState.Delete(key)
	}

	// m217: a pending -sl has been UNCHANGED (same name, stopPrice, qty) for 3
	// consecutive passes — ALERT-ONLY, the order keeps counting as cover. Raise
	// the deduped P0 once and count every pass the condition is observed.
	if v.PendingStuck {
		incPendingStuck(at.id)
		at.emitAlert("P0", "protection_pending_stuck",
			fmt.Sprintf("stuckpending:%s:%s:%s:%s", symbol, side, signalID, kernel.CMESessionDayKey(now)),
			"A protective stop is stuck pending at the broker",
			fmt.Sprintf("%s %s ×%d: a -sl order has stayed pending with the same price and quantity for 3 passes. It still counts as cover — no action, alert only. %s",
				side, symbol, qty, v.Why))
		at.logErrorf("🚨 PENDING STOP STUCK (%s): %s %s ×%d — %s", trigger, side, symbol, qty, v.Why)
	}

	switch v.Action {
	case protectionOK:
		if changed {
			at.logInfof("🧷 protection OK (%s): %s %s ×%d — %s", trigger, side, symbol, qty, v.Why)
		}
		if v.HaveQty > qty {
			// m198 #43-A (3): more live protective quantity than contracts —
			// the double-stop symptom (two stops for one contract; live
			// evidence 10-16 01:18:55 “covering 2 of 1”). WARN + P0 + counted;
			// NOT auto-cancelled in #43 — that is #45.
			incOverCovered(at.id)
			at.emitAlert("P0", "protection_over_covered",
				fmt.Sprintf("overcovered:%s:%s:%d:%d:%s:%s", symbol, side, qty, v.HaveQty, signalID, kernel.CMESessionDayKey(now)),
				"Position has MORE protective quantity than contracts",
				fmt.Sprintf("%s %s ×%d is covered by %d of live stops. Double-stop symptom — a second stop may have been placed while one was mid-flight. NOT auto-cancelled (scheduled for a later wave); check NinjaTrader and cancel the extra stop by hand.",
					side, symbol, qty, v.HaveQty))
			at.logErrorf("🚨 OVER-COVERED POSITION (%s): %s %s ×%d covered by %d — %s",
				trigger, side, symbol, qty, v.HaveQty, v.Why)
		}

	case protectionUnknown:
		if changed {
			at.logWarnf("🧷 protection UNVERIFIED (%s): %s %s ×%d — %s (book age %s)",
				trigger, side, symbol, qty, v.Why, bookAge.Round(time.Second))
		}

	case protectionAlertOnly:
		if !changed {
			return
		}
		if v.HaveQty > 0 {
			// m217 partial cover: ALERT-ONLY, deduped, never place (a second
			// stop beside an existing one risks a double exit — the pre-#43
			// behaviour). Not counted as "unprotected": it IS partially covered.
			at.emitAlert("P0", "protection_partial",
				fmt.Sprintf("partial:%s:%s:%s:%s", symbol, side, signalID, kernel.CMESessionDayKey(now)),
				"Position is only partially protected",
				fmt.Sprintf("%s %s ×%d: %d of %d covered at the broker. No stop placed — placing beside an existing stop could double-exit. %s",
					side, symbol, qty, v.HaveQty, qty, v.Why))
			at.logErrorf("🚨 PARTIAL PROTECTION (%s): %s %s ×%d — %d of %d covered — %s",
				trigger, side, symbol, qty, v.HaveQty, qty, v.Why)
			return
		}
		incUnprotected(at.id)
		at.emitAlert("P0", "unprotected_position",
			fmt.Sprintf("unprotected:%s:%s:%d", symbol, side, now.UnixMilli()),
			"Open position is NOT protected at the broker",
			fmt.Sprintf("%s %s ×%d. %s No stop was placed. Check NinjaTrader and set a stop by hand if this persists.",
				side, symbol, qty, v.Why))
		at.logErrorf("🚨 UNPROTECTED POSITION (%s): %s %s ×%d — %s", trigger, side, symbol, qty, v.Why)

	case protectionPlace:
		incUnprotected(at.id)
		// m438: ONE event id per place EPISODE (see protectionPlaceEpisode). The
		// first pass of an episode stamps its start; the repeats re-emit the SAME
		// id, which the store dedupes silently (no new row, no new push).
		placeEpisode := now.UnixMilli()
		prevStart, repeat := protectionPlaceEpisode.Load(key)
		if repeat {
			placeEpisode = prevStart.(int64)
		} else {
			protectionPlaceEpisode.Store(key, placeEpisode)
		}
		// The alert follows the send and says what happened (look twice 2026-11-24).
		so := sendsSoFar(key)
		earlier := ""
		if so.sent {
			earlier = " An earlier stop of this episode was already sent, so there may be two: check the working stops in NinjaTrader before you add one, and keep one."
		}
		title := "Open position had NO stop — a protective stop was sent"
		what := fmt.Sprintf("A stop at %.2f (%s) was SENT to NinjaTrader. Sent is not confirmed: check in NinjaTrader that it is working.", v.StopPx, v.Source)
		if placeErr != nil {
			title = "Open position had NO stop — a protective stop could NOT be sent"
			what = fmt.Sprintf("The stop at %.2f (%s) could NOT be sent; the bot tries again on its next check. Set a stop by hand now.", v.StopPx, v.Source)
			if so.sent {
				what = fmt.Sprintf("The stop at %.2f (%s) could NOT be sent; the bot tries again on its next check.", v.StopPx, v.Source)
			}
			what += earlier
		}
		created, emitErr := at.emitAlert("P0", "unprotected_position",
			fmt.Sprintf("unprotected:%s:%s:%d", symbol, side, placeEpisode), title,
			fmt.Sprintf("%s %s ×%d had no protective order at the broker. %s %s",
				side, symbol, qty, what, v.Why))
		// A P0 whose row was refused still goes to the phone, once per event id: the
		// first pass of the episode only.
		told := placeErr != nil && (created || (emitErr != nil && !repeat))
		nowSent := placeErr == nil && so.told
		noteSendOutcome(key, placeErr != nil, told, nowSent)
		if nowSent {
			title = "The protective stop that could NOT be sent is now SENT — do not add another"
			at.emitAlert("P0", "unprotected_position",
				fmt.Sprintf("unprotected:%s:%s:%d:sent", symbol, side, placeEpisode), title,
				fmt.Sprintf("%s %s ×%d: %s If you already set a stop by hand, cancel one of the two.%s %s", side, symbol, qty, what, earlier, v.Why))
		}
		at.logErrorf("🚨 UNPROTECTED POSITION (%s): %s %s ×%d — stop %.2f from %s: %s",
			trigger, side, symbol, qty, v.StopPx, v.Source, title)
		switch {
		case errors.Is(placeErr, errNoStandaloneStop):
			at.logErrorf("🚨 protection NOT placed: this broker cannot place a standalone protective stop — %s %s ×%d stays unprotected", side, symbol, qty)
		case placeErr != nil:
			// The build gate lives behind this error. Naming it is the point:
			// an old AddOn cannot honour the frame, and pretending otherwise
			// would record a protection that does not exist (class 81).
			// B1-B4: the refusal carries the trader id + symbol + qty + stop, and
			// incUnprotected above already counted this pass. WARN (not ERROR):
			// the P0 alert above is the human-pager; this line is the forensic
			// trail. The NEXT 1-minute pass re-attempts once the reconnect hello
			// re-proves the far-side build (FIX-P1A).
			at.logWarnf("🧷 protection PLACEMENT REFUSED: trader=%s %s %s ×%d stop=%.2f — %v",
				at.id, side, symbol, qty, v.StopPx, placeErr)
		default:
			at.logWarnf("🧷 protective stop SENT: %s %s ×%d stop=%.2f source=%s signal=%s — SENT is not CONFIRMED; the next pass reads the book",
				side, symbol, qty, v.StopPx, v.Source, shortID(stopSignal))
		}

	case protectionFlatten:
		incUnprotected(at.id)
		// REL17-F4 P2/P1-a: the P0 is deduped per (symbol, side) EPISODE. The
		// episode start (Unix ms) is stamped on the transition INTO flatten and
		// carries into the event id, so a later episode raises a NEW P0 while
		// repeats inside one episode stay silent. The close retry still runs
		// every pass, with its count logged; the count resets per episode.
		retries := int64(0)
		if changed {
			protectionFlattenEpisode.Store(key, now.UnixMilli())
			protectionFlattenRetries.Delete(key)
		} else if prevN, ok := protectionFlattenRetries.Load(key); ok {
			retries = prevN.(int64)
		}
		retries++
		protectionFlattenRetries.Store(key, retries)
		if retries > 1 {
			at.logWarnf("🧷 protection flatten retry #%d: %s %s ×%d — market close retried through the in-flight guard (P0 alert deduped, not re-raised)",
				retries, side, symbol, qty)
		}
		// LOOK TWICE (2026-11-24): the alert follows the send and says what went
		// out. It used to be raised BEFORE the close and read "flattening",
		// whether or not a close was written (11-19: the owner read it as done).
		failed, told := flatOutcome == marketFlatFailed, false
		nowSent := !failed && sendsSoFar(key).told
		if changed || nowSent {
			what, title := "A market close was SENT to NinjaTrader. Sent is not filled: check NinjaTrader that the position is flat.", "a market close was sent"
			switch flatOutcome {
			case marketFlatInFlight:
				what, title = "A market close sent earlier is still in flight, so no second one was sent. Check NinjaTrader that the position is flat.", "a market close is already in flight"
			case marketFlatFailed:
				what, title = "The market close could NOT be sent to NinjaTrader; the bot tries again on its next check. Close the position by hand now.", "the market close could NOT be sent"
			}
			eventID := fmt.Sprintf("flatten:%s:%s:%d", symbol, side, now.UnixMilli())
			full := "Open position was naked and the stop is already behind the market — " + title
			if nowSent {
				title = "a retry of the market close is now SENT"
				if flatOutcome == marketFlatInFlight {
					title = "a market close is now in flight"
				}
				title += ", do not close it again"
				full = "Open position was naked and the stop is already behind the market — " + title
				eventID = fmt.Sprintf("flatten:%s:%s:%d:sent", symbol, side, protectionFlattenStart(key))
			}
			created, emitErr := at.emitAlert("P0", "unprotected_position", eventID, full,
				fmt.Sprintf("%s %s ×%d. %s %s", side, symbol, qty, v.Why, what))
			told = failed && (created || emitErr != nil) // changed: the episode's first P0
			at.logErrorf("🧷 protection: price already through the intended stop %.2f — %s (%s %s ×%d): %s",
				v.StopPx, title, side, symbol, qty, v.Why)
		}
		noteSendOutcome(key, failed, told, nowSent)
	}
}

// protectionFlattenStart is the start of the current flatten episode.
func protectionFlattenStart(key string) int64 {
	if v, ok := protectionFlattenEpisode.Load(key); ok {
		return v.(int64)
	}
	return 0
}

// errNoStandaloneStop: this broker has no standalone protective stop.
var errNoStandaloneStop = errors.New("this broker cannot place a standalone protective stop")

// placeProtectiveStopIf sends the stop; guard (nil = always) is asked immediately
// before the frame is written.
func (at *AutoTrader) placeProtectiveStopIf(symbol, side string, qty int, stopPx float64, signalID, reason string, guard func() error) error {
	if p, ok := at.trader.(interface {
		PlaceProtectiveStopIf(symbol, positionSide string, quantity int, stopPrice float64, signalID, reason string, guard func() error) error
	}); ok {
		return p.PlaceProtectiveStopIf(symbol, side, qty, stopPx, signalID, reason, guard)
	}
	p, ok := at.trader.(interface {
		PlaceProtectiveStop(symbol, positionSide string, quantity int, stopPrice float64, signalID, reason string) error
	})
	if !ok {
		return errNoStandaloneStop
	}
	if guard != nil {
		if err := guard(); err != nil {
			return err
		}
	}
	return p.PlaceProtectiveStop(symbol, side, qty, stopPx, signalID, reason)
}

// ── D7 — THE BOOT LINE ───────────────────────────────────────────────────────
//
// Every field is READ (A11). Three of them describe what the C# AddOn does, and
// this process cannot know those from its own source — so they are read from the
// broker's book, and print n/a until a book carrying the shape arrives. A boot
// line that asserted "entry-oco=own" from a Go constant would be claiming the
// AddOn's behaviour on the strength of a comment.
func BracketsBootLine(book []nt.NT8Order, haveBook bool, addonBuild string, unprotected int64) string {
	entryOCO, bracketOCO, tif := "n/a (no book yet)", "n/a (no book yet)", "n/a (no book yet)"
	if haveBook {
		entryOCO, bracketOCO, tif = "n/a (no entry seen)", "n/a (no bracket seen)", "n/a (no protective order seen)"
		var childOCO string
		childOCOConsistent := true
		for i := range book {
			o := book[i]
			n := strings.ToLower(strings.TrimSpace(o.Name))
			isChild := strings.HasSuffix(n, "-sl") || strings.HasSuffix(n, "-tp")
			if isChild {
				if o.TimeInForce != "" {
					tif = o.TimeInForce
				}
				if childOCO == "" {
					childOCO = o.OCO
				} else if childOCO != o.OCO {
					childOCOConsistent = false
				}
				continue
			}
			// an entry: the order named after the signal itself
			if o.OCO == "" {
				entryOCO = "own(none)"
			} else {
				entryOCO = "SHARED(" + o.OCO + ")"
			}
		}
		if childOCO != "" {
			switch {
			case !childOCOConsistent:
				bracketOCO = "MIXED"
			default:
				bracketOCO = "on-fill(shared)"
			}
		}
	}
	source := "none (no book)"
	if haveBook {
		source = "broker"
	}
	// EXECUTION N-H (10-14): with NO build received the line said
	// "no (addon none < …)" — a verdict on an AddOn this process had not heard
	// from (the boot caller passes "" by design, and the build id rides the
	// heartbeat). Unknown prints n/a; a received build below the floor is "no".
	canPlace := "n/a (no AddOn build received yet — the placement guard checks it on every stop)"
	if strings.TrimSpace(addonBuild) != "" {
		canPlace = "no (addon " + nt.BuildIDForLog(addonBuild) + " < " + nt.MinAddonBuildProtectiveStop + ")"
	}
	if nt.FarSideProven(addonBuild, nt.MinAddonBuildProtectiveStop) {
		canPlace = "yes"
	}
	return fmt.Sprintf(
		"brackets: entry-oco=%s · bracket-oco=%s · state-source=%s · protective-tif=%s · reconcile-on-reconnect=on · can-place-stop=%s · unprotected-found=%d",
		entryOCO, bracketOCO, source, tif, canPlace, unprotected)
}

// mentorPlanDeadForStopRead: the plan is finished on its own receipts, or the
// last fresh book held none of its orders (P1-B review P3).
func (at *AutoTrader) mentorPlanDeadForStopRead(p *mentorLivePos) bool {
	if at == nil || p == nil {
		return false
	}
	at.mentorExitMu.Lock()
	defer at.mentorExitMu.Unlock()
	return p.Finished || p.OrphanReads > 0
}
