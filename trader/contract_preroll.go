package trader

import (
	"fmt"
	"strings"
	"time"

	"vl/kernel"
	ntwire "vl/provider/ninjatrader"
	ntTrader "vl/trader/ninjatrader"
)

// ── CONTRACT ROLL — THE PRE-ROLL GATE (fix/contract-roll-1207, live audit P1-A) ─
//
// NT8 resolves an ORDER's contract at send time (its front month), while the
// bars stay on the contract their subscription was opened on until a rebuild.
// NT8's own rollover table (MasterInstrument.RolloverCollection, read from
// NinjaTrader.sqlite 2026-12-07) makes MNQ 03-27 the front month on 2026-12-14;
// on 2026-09-14 the same switch landed for MNQ between 10:26:46 CT (an ACK still
// naming 09-26) and 10:42:36 CT (the in-process roll: the 2026-09-13 bot log,
// line 8164234 "CONTRACT ROLLED MNQ 09-26 → MNQ 12-26 at 2026-09-14 10:42:36 CDT";
// 13:14:29 was only a fresh boot's ACK), not at midnight, and ES had switched
// before MNQ — the exact instant is NT8's, not a date rule's. So the gate keys
// on what NT8 REPORTS:
//
//   - the AddOn (>= MinAddonBuildContractRoll) reports, per symbol, its front
//     month (the order contract), its bars contract and NT8's next rollover, on
//     the subscribed ACK and every 30 s heartbeat;
//   - NEW entries are refused from preRollLead before NT8's rollover date until
//     the bars (the subscribed ACK) and the orders (the AddOn's front month) both
//     name the NEW contract;
//   - a roll observed IN THIS PROCESS then holds new entries (post_roll) until a
//     restart re-seeds the ring and the mentor state on the new contract (review
//     P1, 2026-12-08) — the gate does NOT reopen by itself after an in-process
//     roll; a process whose first ACK names the new contract opens normally;
//   - at ANY time, bars and orders naming different contracts, or a report that is
//     missing or stale, refuses NEW entries (fail closed).
//
// Exits, stops, closes and protection never consult it: the AddOn resolves them
// from the contract the account HOLDS (VLContractRoll.cs), so a December position
// is closed and protected on December after the switch (a failed positions read
// refuses the close/stop and Go retries — audit-fix R3 F6). The owner is told at
// pre_roll START, on a sustained unknown, on fallback_window, on post_roll and on
// an overdue switch (audit-fix R3 F4).
//
// WHY 24 h (preRollLead). (1) NT8's switch instant is not knowable from the date:
// the table date is a calendar day compared with the NT8 PC's clock, and the
// observed MNQ switch came ~10-13 h into that day; a lead shorter than a day
// could open entries in a span NT8 has already rolled. (2) It puts at least one
// full RTH session's end — the EOD flat — between the last entry the gate allows
// and the earliest the switch can come (the table date's 00:00 local, or the
// 17:00 CT session open the evening before), so no bot position is meant to
// straddle the switch. (3) It costs at most one trading day per quarter; for
// 2026-12-14 (a Monday) it starts Sun 2026-12-13 00:00 CT and lasts until NT8
// actually switches — in September that came mid-morning on the table date, so
// Monday's RTH open is expected to be blocked too (then post_roll until restart).
const preRollLead = 24 * time.Hour

// orderFactMaxAge: three missed 30 s heartbeats (plus slack) and the report no
// longer describes NT8 — a stale report reads as unknown and refuses.
const orderFactMaxAge = 95 * time.Second

// rollFallbackDaysBeforeExpiry: with no rollover date from NT8 (an AddOn below
// MinAddonBuildContractRoll, or NT8 named none) the gate falls back to a date
// window on the BARS contract — from 8 calendar days before its third-Friday
// expiry (NT8's table: Mon expiry−4 for Sep/Dec 2026, Fri expiry−7 for Jun 2026;
// 8 covers both with the 24 h lead) through the expiry day.
const rollFallbackDaysBeforeExpiry = 8

// preRollFacts is everything the verdict reads — all RECEIVED values.
type preRollFacts struct {
	Now          time.Time
	Symbol       string
	BarsContract string // the subscribed ACK's contract ("" = none named)
	HaveOrder    bool
	Order        ntwire.OrderContractFact
	FarSideBuild string // the AddOn's build id ("" = unknown)
	// RolledFrom / RolledAt: the bars contract this PROCESS observed a roll from
	// (ntwire.ContractFact.Previous/RolledAt; "" / zero = no roll this process).
	RolledFrom string
	RolledAt   time.Time
	// RollSource (audit-fix R3 F3): how the AddOn resolved the contract it rolled
	// TO (ntwire.ContractFact.RollSource). Since R4 G1 it only words the
	// post_roll reason — every in-process roll latches, whatever its source.
	RollSource string
	// EpisodeStart / EndEpisodes (audit-fix R4 G6): the box-level episode
	// registry on the trader's TCP server (nil for fixture facts: the trader's
	// own first-seen beat is used, as before).
	EpisodeStart func(key string, now time.Time) (time.Time, bool)
	EndEpisodes  func(prefix string)
}

// preRollVerdict is the gate's answer. State is one word for /api/health and
// the boot line: open | pre_roll | mismatch | unknown | fallback_window | post_roll.
type preRollVerdict struct {
	Blocked bool
	State   string
	Reason  string
}

func sameContract(a, b string) bool {
	return strings.TrimSpace(a) != "" && strings.EqualFold(strings.TrimSpace(a), strings.TrimSpace(b))
}

// preRollVerdictAt is the PURE decision (no wire, no clock).
func preRollVerdictAt(f preRollFacts) preRollVerdict {
	// POST-ROLL (audit-fix review P1, 2026-12-08). A roll observed IN THIS PROCESS
	// holds new entries until a restart, whatever the AddOn reports: the ring was
	// purged and is refilled only by the new contract's replay, and the mentor's
	// seeded state (1m EMAs, trigger lines, the stitched key levels) was built on
	// the retired contract — about 250-290 pts off — and nothing re-seeds it on a
	// roll (the re-seed follows the refill generation; the evaluator fails closed
	// only on depth missing at seed time). A restart re-derives all of it on the
	// new contract, and its first ACK is not a roll (no previous value). Before this
	// round the gate reopened by itself the moment bars and orders both named March.
	// AUDIT-FIX R4 G1: EVERY in-process contract change latches, whatever named
	// it. Round 3 F3 latched only a roll NT8's own table named — but the roll
	// record sticks (a later ACK naming the same contract returns early), so a
	// change first named by the AddOn's date-rule fallback (Thu 12-10) left the
	// fallback source on the record and entries resumed after NT8's real switch
	// (Mon 12-14) WITHOUT a restart, on a ring purged and refilled and a mentor
	// state still seeded on the old contract. The F3 protection lives in the
	// AddOn instead: it never moves its bars on the fallback (the watchdog's
	// RollTrigger; a reconnect or re-subscribe re-opens the already-named
	// contract when Resolve is not NT8's table — harness K7/K8).
	if strings.TrimSpace(f.RolledFrom) != "" && !f.RolledAt.IsZero() {
		named := ""
		if !ntwire.RollFromNT8Table(f.RollSource) {
			named = " (named by the AddOn's " + strings.TrimSpace(f.RollSource) + ", not NT8's rollover table)"
		}
		return preRollVerdict{true, "post_roll", fmt.Sprintf("the bars rolled %s → %s in this process (%s CT)%s; the ring and the mentor state were seeded on %s — new entries are held until the bot is restarted (the restart re-seeds on %s)",
			f.RolledFrom, nonEmptyStr(f.BarsContract, "n/a"), f.RolledAt.In(kernel.CTLocation()).Format("Mon 01-02 15:04:05"), named, f.RolledFrom, nonEmptyStr(f.BarsContract, "the new contract"))}
	}
	if !ntwire.FarSideProven(f.FarSideBuild, ntwire.MinAddonBuildContractRoll) {
		build := f.FarSideBuild
		if build == "" {
			build = "unknown"
		}
		return rollFallbackVerdict(f, fmt.Sprintf("the AddOn (build %s, below %s) cannot report NT8's rollover", build, ntwire.MinAddonBuildContractRoll))
	}
	if strings.TrimSpace(f.BarsContract) == "" {
		return preRollVerdict{true, "unknown", "no subscribed ACK has named the contract the bars are on — entries wait until it does"}
	}
	if !f.HaveOrder {
		return preRollVerdict{true, "unknown", fmt.Sprintf("the AddOn has not reported the contract an order would go to (bars are on %s) — entries wait for its report", f.BarsContract)}
	}
	if age := f.Now.Sub(f.Order.ReceivedAt); age > orderFactMaxAge {
		return preRollVerdict{true, "unknown", fmt.Sprintf("the AddOn's order-contract report is %s old (> %s) — entries wait for a fresh one", age.Round(time.Second), orderFactMaxAge)}
	}
	if !sameContract(f.Order.FrontMonth, f.BarsContract) {
		return preRollVerdict{true, "mismatch", fmt.Sprintf("orders resolve to %s (NT8's front month) but the bars are on %s — entries resume when both name the same contract (after a roll this process saw: only after a restart — post_roll)", f.Order.FrontMonth, f.BarsContract)}
	}
	if f.Order.BarsContract != "" && !sameContract(f.Order.BarsContract, f.BarsContract) {
		return preRollVerdict{true, "mismatch", fmt.Sprintf("the AddOn's bars are on %s but the bot's bars are on %s — entries resume when both name the same contract (after a roll this process saw: only after a restart — post_roll)", f.Order.BarsContract, f.BarsContract)}
	}
	if f.Order.NextContract == "" || f.Order.NextRollAt.IsZero() {
		return rollFallbackVerdict(f, "NT8 named no next rollover")
	}
	if start := f.Order.NextRollAt.Add(-preRollLead); !f.Now.Before(start) {
		return preRollVerdict{true, "pre_roll", fmt.Sprintf("NT8 makes %s the front month on %s (its rollover table; %s CT) — no new entries from %s CT until the bars and the orders both name %s",
			f.Order.NextContract, nonEmptyStr(f.Order.NextRollDate, f.Order.NextRollAt.In(kernel.CTLocation()).Format("2006-01-02")),
			f.Order.NextRollAt.In(kernel.CTLocation()).Format("Mon 01-02 15:04"), start.In(kernel.CTLocation()).Format("Mon 01-02 15:04"), f.Order.NextContract)}
	}
	return preRollVerdict{false, "open", ""}
}

// rollFallbackVerdict: no rollover date from NT8 — the date window on the bars
// contract. Nothing named at all = nothing to judge (the legacy gates apply).
func rollFallbackVerdict(f preRollFacts, why string) preRollVerdict {
	_, m, y, ok := parseResolvedContract(f.BarsContract)
	if !ok {
		return preRollVerdict{false, "open", ""}
	}
	expiry := thirdFriday(y, m)
	start := expiry.AddDate(0, 0, -rollFallbackDaysBeforeExpiry)
	end := expiry.AddDate(0, 0, 1)
	if !f.Now.Before(start) && f.Now.Before(end) {
		return preRollVerdict{true, "fallback_window", fmt.Sprintf("%s; date fallback: %s expires %s, no new entries from %s (expiry −%dd) — entries resume when an AddOn that reports NT8's rollover is installed, or after the expiry",
			why, f.BarsContract, expiry.Format("2006-01-02"), start.Format("2006-01-02"), rollFallbackDaysBeforeExpiry)}
	}
	return preRollVerdict{false, "open", ""}
}

func nonEmptyStr(v, alt string) string {
	if strings.TrimSpace(v) == "" {
		return alt
	}
	return v
}

// contractFactsFn reads the two sides of the contract for at's futures symbol.
// ok=false for a trader that is not on the NT8 TCP wire (nothing is judged). A
// var so the monitor pins can drive the push without a socket.
var contractFactsFn = func(at *AutoTrader) (preRollFacts, bool) {
	if at == nil || at.config.Exchange != "ninjatrader" {
		return preRollFacts{}, false
	}
	nt, ok := at.trader.(*ntTrader.TCPTrader)
	if !ok {
		return preRollFacts{}, false
	}
	sym := strings.ToUpper(at.futuresSymbol())
	bars, haveBars, order, haveOrder, build := nt.ContractFacts(sym)
	f := preRollFacts{Symbol: sym, HaveOrder: haveOrder, Order: order, FarSideBuild: build,
		EpisodeStart: nt.ContractEpisodeStart, EndEpisodes: nt.EndContractEpisodes}
	if haveBars {
		f.BarsContract = bars.Contract
		f.RolledFrom, f.RolledAt, f.RollSource = bars.Previous, bars.RolledAt, bars.RollSource
	}
	return f, true
}

// contractRollBookFn (audit-fix R3 F4) is the open positions + working orders
// per account the roll pushes list (TCPTrader.RollBookSummary). A var so the
// monitor pins can drive the push without a socket.
var contractRollBookFn = func(at *AutoTrader) string {
	if at == nil {
		return "n/a"
	}
	if nt, ok := at.trader.(*ntTrader.TCPTrader); ok {
		return nt.RollBookSummary()
	}
	return "n/a (not on the NT8 wire)"
}

// entryBlockedByPreRoll is the admission predicate (entry_admission.go).
func (at *AutoTrader) entryBlockedByPreRoll(now time.Time) (string, bool) {
	f, ok := contractFactsFn(at)
	if !ok {
		return "", false
	}
	f.Now = now
	v := preRollVerdictAt(f)
	if !v.Blocked {
		return "", false
	}
	return f.Symbol + " " + v.State + ": " + v.Reason, true
}

// ContractHealth is the /api/health `contract` object for a trader: both sides
// of the contract as RECEIVED, NT8's next rollover and the gate's verdict. A
// value the process has not received is "n/a" (never a guess).
type ContractHealth struct {
	Symbol         string `json:"symbol"`
	Bars           string `json:"bars"`
	Orders         string `json:"orders"`
	AddonBars      string `json:"addon_bars"`
	Match          bool   `json:"match"`
	NextContract   string `json:"next_contract"`
	NextRollDate   string `json:"next_roll_date"`
	NextRollAt     string `json:"next_roll_at,omitempty"`
	ReportSource   string `json:"report_source"`
	ReportAgeSecs  int64  `json:"report_age_secs"`
	Gate           string `json:"gate"`
	GateReason     string `json:"gate_reason,omitempty"`
	EntriesBlocked bool   `json:"entries_blocked"`
}

// HealthContract returns the trader's contract picture (ok=false off the NT8 wire).
func (at *AutoTrader) HealthContract(now time.Time) (ContractHealth, bool) {
	f, ok := contractFactsFn(at)
	if !ok {
		return ContractHealth{}, false
	}
	f.Now = now
	v := preRollVerdictAt(f)
	h := ContractHealth{Symbol: f.Symbol, Bars: nonEmptyStr(f.BarsContract, "n/a"), Orders: "n/a", AddonBars: "n/a",
		NextContract: "n/a", NextRollDate: "n/a", ReportSource: "n/a", ReportAgeSecs: -1,
		Gate: v.State, GateReason: v.Reason, EntriesBlocked: v.Blocked}
	if f.HaveOrder {
		h.Orders = f.Order.FrontMonth
		h.AddonBars = nonEmptyStr(f.Order.BarsContract, "n/a")
		h.NextContract = nonEmptyStr(f.Order.NextContract, "n/a")
		h.NextRollDate = nonEmptyStr(f.Order.NextRollDate, "n/a")
		if !f.Order.NextRollAt.IsZero() {
			h.NextRollAt = f.Order.NextRollAt.UTC().Format(time.RFC3339)
		}
		h.ReportSource = f.Order.Source
		h.ReportAgeSecs = int64(now.Sub(f.Order.ReceivedAt) / time.Second)
		h.Match = sameContract(f.Order.FrontMonth, f.BarsContract)
	}
	return h, true
}

// ── owner push on a sustained mismatch ──────────────────────────────────────

// alertKindContractMismatch is the P0 kind: bars and orders name different
// contracts. Like feed-down it describes the box's NT8 contract, not a trader:
// N traders raise N rows, the owner is told once (ownerPushKey).
const alertKindContractMismatch = "contract_mismatch"

// contractMismatchGrace: a normal roll passes through a mismatch for up to one
// AddOn front-month check (60 s) plus the rebuild and its ACK; only a mismatch
// that outlives this is news.
const contractMismatchGrace = 2 * time.Minute

// preRollOverdue: NT8's table date passed this long ago and NT8 still names the
// old front month (a later table edit, or NT8 not refreshing its front month
// until it restarts). The gate keeps refusing — correctly — but that is a silent
// no-trade day without a push (m469 "the bot cannot trade" class). Review P3,
// 2026-12-08: in September NT8 switched ~10.5 h into its table date.
const preRollOverdue = 12 * time.Hour

// checkContractMismatch is the monitorTick leg: one P0 + owner push per
// (symbol, bars, orders) episode that outlives the grace. Entries are already
// refused by the gate from the first beat; the push is so the owner looks.
// It also tells the owner ONCE (same box-level kind, its own event id) when an
// in-process roll holds entries until a restart (post_roll), and when a
// pre_roll has outlived NT8's table date by preRollOverdue.
func (at *AutoTrader) checkContractMismatch(now time.Time) {
	f, ok := contractFactsFn(at)
	if !ok {
		return
	}
	f.Now = now
	v := preRollVerdictAt(f)
	if v.State != "unknown" && f.EndEpisodes != nil {
		f.EndEpisodes("unknown|" + f.Symbol + "|") // the box left unknown: a later one is a new episode
	}
	switch v.State {
	case "post_roll":
		at.contractMismatchKey, at.contractMismatchSince = "", time.Time{}
		// AUDIT-FIX R3 F4: the old text said "exits, stops and closes are not
		// affected" — they ARE on a different contract now. What is true: the
		// AddOn closes and protects the contract the account HOLDS.
		at.emitAlert("P0", alertKindContractMismatch, "post_roll|"+f.Symbol+"|"+f.RolledFrom+"|"+f.BarsContract,
			"Contract rolled — new entries held until the bot is restarted",
			fmt.Sprintf("%s: %s. A position still open on %s keeps being exited and protected on the held contract (the AddOn closes and protects the contract the account holds, never the new front month) — check it in NT8. Restart the bot flat (no position, no working orders) to resume entries on %s. Open positions/working orders now: %s.",
				f.Symbol, v.Reason, nonEmptyStr(f.RolledFrom, "the old contract"), nonEmptyStr(f.BarsContract, "the new contract"), contractRollBookFn(at)))
		return
	case "pre_roll":
		at.contractMismatchKey, at.contractMismatchSince = "", time.Time{}
		// AUDIT-FIX R3 F4: pre_roll START is news — it used to begin silently
		// (Sun 12-13 00:00 CT) and hold every entry until NT8 switches. ONE P0,
		// box-level, per (symbol, front, next, NT8's date).
		if f.HaveOrder && f.Order.NextContract != "" && !f.Order.NextRollAt.IsZero() {
			rollCT := f.Order.NextRollAt.In(kernel.CTLocation())
			at.emitAlert("P0", alertKindContractMismatch, "pre_roll_start|"+f.Symbol+"|"+f.Order.FrontMonth+"|"+f.Order.NextContract+"|"+f.Order.NextRollAt.UTC().Format(time.RFC3339),
				"Contract roll window — new entries held until NT8 switches to "+f.Order.NextContract,
				fmt.Sprintf("%s: New entries held from now until NT8 switches to %s (NT8's rollover date %s %s; in September the switch came ~10:30 CT on that day, so expect %s ~10:30 CT); then restart the bot. Be flat with no working orders across the switch. Open positions/working orders now: %s.",
					f.Symbol, f.Order.NextContract, rollCT.Format("Mon"), nonEmptyStr(f.Order.NextRollDate, rollCT.Format("2006-01-02")), rollCT.Format("Mon"), contractRollBookFn(at)))
		}
		if f.HaveOrder && !f.Order.NextRollAt.IsZero() && now.Sub(f.Order.NextRollAt) >= preRollOverdue {
			at.emitAlert("P0", alertKindContractMismatch, "pre_roll_overdue|"+f.Symbol+"|"+f.Order.FrontMonth+"|"+f.Order.NextContract+"|"+f.Order.NextRollAt.UTC().Format(time.RFC3339),
				"Contract roll overdue — NT8 has not switched, new entries held",
				fmt.Sprintf("%s: NT8's rollover table made %s the front month on %s (%s ago) but NT8 still names %s, so new entries are held. Check NT8's front month (restarting NT8 refreshes it); exits, stops and closes are not affected.",
					f.Symbol, f.Order.NextContract, nonEmptyStr(f.Order.NextRollDate, f.Order.NextRollAt.In(kernel.CTLocation()).Format("2006-01-02")),
					now.Sub(f.Order.NextRollAt).Round(time.Minute), f.Order.FrontMonth))
		}
		return
	case "fallback_window":
		// AUDIT-FIX R3 F4: the date fallback holds entries too — say so ONCE.
		at.contractMismatchKey, at.contractMismatchSince = "", time.Time{}
		at.emitAlert("P0", alertKindContractMismatch, "fallback_window|"+f.Symbol+"|"+f.BarsContract,
			"Contract roll (date fallback) — new entries held",
			fmt.Sprintf("%s: %s. Open positions/working orders now: %s.", f.Symbol, v.Reason, contractRollBookFn(at)))
		return
	case "unknown":
		// AUDIT-FIX R3 F4: unknown holds entries (fail closed). A boot passes
		// through it until the first ACK/report, so only an unknown that
		// outlives the grace is news — ONCE per episode.
		// AUDIT-FIX R4 G6: box-level facts + ONE episode start shared at the
		// server — N traders on one box push ONCE per episode (the push key was
		// built from each trader's own first-seen beat: N pushes).
		front := ""
		if f.HaveOrder {
			front = f.Order.FrontMonth
		}
		key := "unknown|" + f.Symbol + "|" + f.BarsContract + "|" + front
		if f.EpisodeStart != nil {
			if start, ok := f.EpisodeStart(key, now); ok {
				at.contractMismatchKey, at.contractMismatchSince = key, start
			}
		}
		if key != at.contractMismatchKey {
			at.contractMismatchKey, at.contractMismatchSince = key, now
			return
		}
		if now.Sub(at.contractMismatchSince) < contractMismatchGrace {
			return
		}
		at.emitAlert("P0", alertKindContractMismatch, key+"|"+at.contractMismatchSince.UTC().Format(time.RFC3339),
			"Contract unknown — new entries held",
			fmt.Sprintf("%s: %s. New entries are refused until the AddOn names both contracts. Since %s. Open positions/working orders now: %s.",
				f.Symbol, v.Reason, at.contractMismatchSince.In(kernel.CTLocation()).Format("01-02")+" "+kernel.ClockCTSeconds(at.contractMismatchSince), contractRollBookFn(at)))
		return
	case "mismatch":
	default:
		at.contractMismatchKey, at.contractMismatchSince = "", time.Time{}
		return
	}
	key := f.Symbol + "|" + f.BarsContract + "|" + f.Order.FrontMonth + "|" + f.Order.BarsContract
	if key != at.contractMismatchKey {
		at.contractMismatchKey, at.contractMismatchSince = key, now
		return
	}
	if now.Sub(at.contractMismatchSince) < contractMismatchGrace {
		return
	}
	at.emitAlert("P0", alertKindContractMismatch, key,
		"Contract mismatch — bars and orders are on different contracts",
		fmt.Sprintf("%s: %s. New entries are refused; exits, stops and closes act on the contract the account holds. Since %s.",
			f.Symbol, v.Reason, at.contractMismatchSince.In(kernel.CTLocation()).Format("01-02")+" "+kernel.ClockCTSeconds(at.contractMismatchSince)))
}
