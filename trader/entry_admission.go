package trader

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	"vl/discipline"
	"vl/kernel"
	"vl/market"
	"vl/store"
	"vl/telemetry"
	ntTrader "vl/trader/ninjatrader"
)

// ── W-EXEC-TRUTH W0 (a) — ONE ADMISSION GATE ────────────────────────────────
//
// Every producer that can open a position asks THIS function before it sends:
//
//	decision  the AI decision (executeDecisionWithRecord) — and the agent-chat
//	          door, which must be refused exactly like a decision (CTO Q17)
//	arm       the armed/planner placement (runArmedPlacementAt, per row)
//	picture   Picture HTF (before its claim and again before its send)
//
// The chain is the AI path's PINNED order (gate-order contract 2.4/E5: a
// paused refusal always NAMES the pause; CTO Q1). Each step is the EXISTING
// function, never a copy, and keeps its owner-ruled fail-open contract (Q2);
// Picture's own evidence is checked fail-closed in its pre-check (item 7).
//
// Scope per path (documented, CTO Q3/Q4/Q5):
//   - session/breaker: the decision path keeps its two separate steps
//     (consecutiveLossHalted, sessionEntryBlocked) with their own strings;
//     arm and picture ask sessionRiskGateAt, which already holds the breaker,
//     the band, T1 and the per-session trade cap — never a second copy.
//   - CME closed: arm and picture only (the decision path's runCycle skips
//     the whole cycle when the exchange is closed).
//   - plan_mode: decision (and agent) only; the arm path's EntryGate leg 0 and
//     Picture's picture intent cover it.
//   - re-entry cooldown: arm and picture through discipline.ReentryPeek
//     (non-destructive; the decision path's kernel read is the one that
//     clears). Transition stand-down stays the AI executor's, by its own
//     definition.
//
// Refusals on the decision and agent paths log and count every time, byte-
// identical to the inline chain they replace. Arm and picture refusals log and
// count ONCE per change of (path, key, refusal) — a 2-minute pass or a live-bar
// frame is not a new event (canon 35).

type admitPath string

const (
	admitDecision admitPath = "decision"
	admitAgent    admitPath = "agent"
	admitArm      admitPath = "arm"
	admitPicture  admitPath = "picture"
	// admitPep is the pep evaluator's entry (PEP MODE, owner order 2026-10-29): a
	// PepSourced decision on a pep-mode trader. Its place in every branch of the
	// chain is written out in pep_admit.go.
	admitPep admitPath = "pep"
)

// admitIntent is one request to open a position.
type admitIntent struct {
	Path   admitPath
	Symbol string
	Action string // open_long | open_short
	Now    time.Time
	// Decision is the AI decision (decision and agent paths): the plan-mode
	// and EntryGate input. Record is where the decision path stamps an
	// EntryGate refusal (nil elsewhere).
	Decision *kernel.Decision
	Record   *store.DecisionAction
	// Key identifies an arm row or a Picture opportunity for the once-per-
	// change log and counter.
	Key string
	// Price is the execution-time price the arm/picture path sees (the
	// cooldown's price input; ≤0 = unknown → the cooldown's timer is the only
	// unlock, the stricter reading).
	Price float64
	// Picture carries the picture intent for EntryGate (picture path only).
	Picture *pictureAdmission
	// Source is the arm row's machine source (W5: store.ArmSourcePicture on a
	// Picture scenario's row, "" on every planner row and every other path).
	Source string
	// MentorArm marks an armed-ledger row authored by the mentor injector
	// (P0 fix/mentor-ai-off, CTO 20:14:30Z): the mentor's arm-path entries
	// pass the AI-entries-off gate even though they carry no Decision.
	// Planner arms leave it false and stay refused while mentor_mode is ON.
	MentorArm bool
	// Swing marks a SWING4H mentor arm (m314): the one setup exempt from the
	// EOD-flat ENTRY refusal — the course holds the swing by the 4h. The T1
	// red-news blackout and the T1 force-flat lead still refuse every setup.
	Swing bool
}

func (in admitIntent) side() string {
	if in.Action == "open_short" {
		return "short"
	}
	return "long"
}

// admitDedupe remembers the last refusal per (path, key) for arm and picture.
type admitDedupe struct {
	mu   sync.Mutex
	last map[string]string
}

func (d *admitDedupe) changed(k, v string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.last == nil {
		d.last = map[string]string{}
	}
	if d.last[k] == v {
		return false
	}
	d.last[k] = v
	return true
}

func (d *admitDedupe) clear(k string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.last, k)
}

// admitRefuse records one refusal: class is the gate-block counter, record is
// the refusal text the caller stamps, logf emits the path's log line (and any
// alert). Decision/agent: every time; arm/picture: once per change.
func (at *AutoTrader) admitRefuse(in admitIntent, class, record string, logf func()) (string, bool) {
	if in.Path == admitArm || in.Path == admitPicture {
		// CTO M3 — deduped on (path, key, CLASS), never on the reason: the
		// reasons carry moving values (the cooldown's live price and distance,
		// R:R at the execution price, the loss count), and a reason-keyed
		// dedupe re-logged and re-counted ONE refusal on every tick the price
		// moved. The log line still carries the reason.
		if !at.admitLast.changed(string(in.Path)+"|"+in.Key, admitDedupeClass(class, record)) {
			return record, true
		}
	}
	if logf != nil {
		logf()
	}
	telemetry.IncGateBlock(at.id, class)
	return record, true
}

// admitDedupeClass is the value a repeated arm/picture refusal is deduped on
// (CTO M3): the gate-block class — refined, for entry_gate only, by the leg
// armRefusalClass reads (the same "entry_gate:<leg>" string the arm-refusal
// counter family is keyed on), so a new LEG re-logs while a moving number
// inside one leg does not.
func admitDedupeClass(class, reason string) string {
	if class != "entry_gate" {
		return class
	}
	leg := strings.TrimSpace(strings.TrimPrefix(strings.ToLower(reason), "entry_gate:"))
	return "entry_gate:" + armRefusalClass(leg)
}

// admitEntry runs the one admission chain. It returns ("", false) when the
// entry may proceed, or the refusal text and true.
func (at *AutoTrader) admitEntry(in admitIntent) (string, bool) {
	if in.Now.IsZero() {
		in.Now = time.Now()
	}
	now := in.Now
	sym, act := in.Symbol, in.Action
	if in.Path == admitArm || in.Path == admitPicture {
		act = in.Action + " [" + string(in.Path) + " " + in.Key + "]"
	}
	refusal, refused := at.admitChain(in, sym, act, now)
	if !refused && (in.Path == admitArm || in.Path == admitPicture) {
		at.admitLast.clear(string(in.Path) + "|" + in.Key)
	}
	return refusal, refused
}

func (at *AutoTrader) admitChain(in admitIntent, sym, act string, now time.Time) (string, bool) {
	// MENTOR P3 (P0 fix/mentor-ai-off, DS-106): with mentor_mode ON every
	// NON-mentor entry is refused HERE — the one admission chain that the
	// decision, agent-chat, arm and picture producers all ask. A mentor-sourced
	// decision (kernel.Decision.MentorSourced) passes; closes, flattens and the
	// safety paths never reach this chain (it is entry-only), so they are
	// untouched. With mentor_mode OFF the gate is inert — byte-identical.
	// It sits FIRST: for a mentor-mode trader the policy gates below are moot —
	// the AI never enters at all, and the refusal always names the mode.
	if refusal := at.mentorAdmitRefusal(in); refusal != "" {
		return at.admitRefuse(in, "mentor_ai_entries_off", refusal, func() {
			at.logWarnf("🧑‍🏫 %s %s REFUSED — %s (trader %s)", sym, act, refusal, at.id)
		})
	}
	// PEP MODE — the same switch, pep's half: with pep_enabled ON only a pep
	// decision enters; with it OFF a pep decision is refused. Inert (class "")
	// for every non-pep trader and every non-pep entry — byte-identical.
	if class, refusal := at.pepAdmitRefusal(in); class != "" {
		return at.admitRefuse(in, class, refusal, func() {
			at.logWarnf("🎯 %s %s REFUSED — %s (trader %s)", sym, act, refusal, at.id)
		})
	}
	if in.Path == admitPep && !at.runningNow() {
		// PEP runs on the armed event loop, outside runCycle: a pass already in
		// flight when Stop() lands (the loop's close waits a bounded 5 s) must not
		// place an entry for a trader that is no longer running.
		return at.admitRefuse(in, "trader_stopped", "trader_stopped: the trader is not running", func() {
			at.logWarnf("⏹ pep: %s %s REFUSED — the trader is not running.", sym, act)
		})
	}
	if in.Path == admitPicture || in.Source == store.ArmSourcePicture {
		// Picture runs on the live-bar goroutine, outside runCycle, so it has
		// no loop in front of it that stops when the trader stops or the Day
		// Plan master is off (D26). The decision and arm paths only run inside
		// runCycle, which already requires both.
		// W5 D21 — a Picture scenario's ARM row answers the same two questions
		// at its send point (one chain): the event pass, and a scan already in
		// flight when Stop or Day Plan OFF lands, must not place it.
		if !at.runningNow() {
			return at.admitRefuse(in, "trader_stopped", pictureRefusalStopped, func() {
				at.logWarnf("⏹ picture: %s %s REFUSED — the trader is not running.", sym, act)
			})
		}
		if !at.dayPlanEnabled() {
			return at.admitRefuse(in, "day_plan_off", pictureRefusalDayPlanOff, func() {
				at.logWarnf("⏹ picture: %s %s REFUSED — the Day Plan master is off.", sym, act)
			})
		}
	}
	// Feed-down gate (NinjaTrader, TRACK A): the SIM cannot fill without market
	// data, so an entry issued while the feed is down is rejected ("no market
	// data"). Default-ALLOW until a feed_status frame arrives, so a healthy bot
	// is never false-halted. (The CLOSE half of this gate stays in
	// executeDecisionWithRecord — a close is not an admission.)
	if down, status := at.ninjaFeedDown(); down {
		return at.admitRefuse(in, "feed_down", fmt.Sprintf("feed_down: NT8 price feed not Connected (status=%q)", status), func() {
			at.logWarnf("⛔ feed-gate: %s %s skipped — NT8 price feed not Connected (status=%q); SIM would reject 'no market data'. Will act when the feed returns.", act, sym, status)
		})
	}

	// B5 — dead-man watchdog: after an NT8 TCP disconnect, NEW entries stay
	// blocked until a clean positions/orders reconciliation, so we never open on
	// top of a state we haven't re-verified across a link gap. State is advanced
	// once per cycle in runCycle (driveDeadManWatchdog); here we only enforce.
	// m425b S5: that cached state is up to 60s old, so admission ALSO samples
	// the live link + connection epoch (a drop, or a drop and reconnect inside
	// the window, must not let an arm through).
	if at.deadManEntriesBlockedNow() {
		return at.admitRefuse(in, "dead_man", "dead_man_watchdog: awaiting reconciliation after link gap", func() {
			at.logWarnf("⛔ dead-man watchdog: %s %s REFUSED — NT8 link not yet reconciled after a disconnect; entries resume after a clean reconciliation.", sym, act)
		})
	}

	// A4 (G4) — FREEZE gate: a trader frozen by an identity/account echo mismatch
	// (A2) or a reconcile belief≠broker divergence is blocked from NEW entries
	// until the owner clears it (POST /api/risk/clear-freeze).
	if reason, frozen := discipline.IsFrozen(at.id); frozen {
		return at.admitRefuse(in, "frozen", "frozen: "+reason, func() {
			at.logErrorf("🚨 A4 FROZEN: %s %s REFUSED — trader is frozen (%s). Investigate, then clear via /api/risk/clear-freeze to resume.", sym, act, reason)
		})
	}

	// P1 — BOOT INTEGRITY: a binary that is not the intended release, or whose
	// prompt goldens drifted, must not open positions. This outranks every other
	// gate (it means we cannot trust WHAT this process is).
	if reason, refused := kernel.TradingRefused(); refused {
		return at.admitRefuse(in, "boot_integrity", "boot_integrity_refused: "+reason, func() {
			at.logErrorf("🔐 BOOT INTEGRITY REFUSAL: %s %s BLOCKED — %s. Fix the deploy and restart; closes still work.",
				sym, act, reason)
			at.emitAlert("P0", "boot-integrity", "boot-integrity:"+kernel.CMESessionDayKey(now),
				"🔐 Trading refused — boot integrity", reason)
		})
	}

	// m445 (release #54) — DATA INTEGRITY: no NEW entry on a data window with a
	// hole in it, or while the hole detector cannot say (fail-closed). Owner,
	// 2026-10-29: "this is a financial product, not a game — nothing related to
	// data loss can continue to trade." A system-integrity gate like the one
	// above (it means we cannot trust WHAT the bars are): ranks over every
	// policy gate, so a refusal always names the data. Entries only — exits,
	// stops, closes and protection never cross this chain. Windows and the full
	// path list: data_integrity_gate.go.
	if class, text, refused := at.dataIntegrityAdmitRefusal(in, now); refused {
		return at.admitRefuse(in, class, text, func() {
			// ONE WARN per episode per path and class (review round 2, reviewer A):
			// a pause lasts hours to days, and the decision / agent paths are
			// "log every time" by default. The gate-block COUNTER still records
			// every refusal (admitRefuse); arm / picture are already deduped there.
			if in.Path != admitArm && in.Path != admitPicture &&
				!at.admitLast.changed("data-integrity|"+string(in.Path), class) {
				return
			}
			resume := "the bars are measured filled"
			if class == integrityClassDataTruth {
				resume = "the data measures clear"
			}
			at.logWarnf("⏸ data-integrity: %s %s REFUSED — %s. Exits and protection continue; entries resume when %s.", sym, act, text, resume)
		})
	} else if in.Path != admitArm && in.Path != admitPicture {
		at.admitLast.clear("data-integrity|" + string(in.Path)) // the episode ended: the next one logs again
	}

	// P2 (ledger-close 2026-08-19) — stop_until OWNER PAUSE: the FIRST owner/
	// policy gate (system-integrity gates above rank it; every policy gate below
	// defers to it, so a paused refusal always NAMES the pause — gate-order
	// contract 2.4/E5). Blocks NEW entries only; closes, EOD-flat, the 60s
	// monitor guards, and NT8 brackets continue. Master-INDEPENDENT.
	if reason, paused := at.entryPausedAt(now); paused {
		return at.admitRefuse(in, "stop_until", "stop_until: "+reason, func() {
			at.logWarnf("⏸ stop_until: %s %s REFUSED — %s. Position management continues; entries resume on expiry or POST /api/traders/:id/resume.", sym, act, reason)
		})
	}

	// W-ONE-BUTTON M2 site 1 — INSTALLATION MAINTENANCE HOLD: while the updater
	// holds (<data>/updater/hold.json; an unreadable file holds too), NEW
	// entries are refused here, before any wire side effect (the orphan-flatten
	// in reconcileBeforeOpenNT included). Position management continues. The
	// broker-layer permit (site 4) is the second, send-side check.
	if reason, held := MaintenanceHeld(); held {
		return at.admitRefuse(in, "maintenance_hold", "maintenance_hold: "+reason, func() {
			at.logWarnf("🔒 maintenance hold: %s %s REFUSED — %s. Position management continues; entries resume when the update completes.", sym, act, reason)
		})
	}

	// Release #22 OPS-SAFETY — INSTALL PENDING: while an update job is in a
	// pre-hold state (requested → preflight), NEW entries are frozen so the
	// bot stops racing the preflight's flat check (10-14: job 30a8bbf6 was
	// refused after trader 12345 placed at 01:44:00, 4 min into preflight).
	// Read-only from the job files; clears when the job ends or times out.
	if reason, pending := InstallPending(now); pending {
		return at.admitRefuse(in, "install_pending", "install_pending: "+reason, func() {
			at.logWarnf("⏳ install pending: %s %s REFUSED — %s. Exits and protection continue.", sym, act, reason)
		})
	}

	// P3 (ledger-close 2026-08-19) — CONTRACT-ROLL gate for the continuous
	// symbol: within ROLL_BLOCK_DAYS_BEFORE_EXPIRY of the ACK-resolved front
	// contract's third-Friday expiry, NEW entries are refused (the dated-code
	// T19 gate never fires on bare "MNQ"). Runs AFTER stop_until (a paused
	// refusal must name the pause — E5) and fail-opens when unresolved.
	if reason, blocked := at.entryBlockedByRoll(now); blocked {
		return at.admitRefuse(in, "contract_roll_resolved", "contract_roll: "+reason, func() {
			at.logWarnf("📅 contract-roll: %s %s REFUSED — %s. Position management continues; the resolver rolls to the next quarterly.", sym, act, reason)
		})
	}

	// CONTRACT ROLL (fix/contract-roll-1207, live audit P1-A) — the PRE-ROLL gate:
	// NEW entries are refused from 24 h before NT8's own rollover date until the
	// bars and the orders both name the new contract, and at ANY time while they
	// name different contracts or the AddOn's report is missing/stale (fail
	// closed). Exits, stops and closes never ask it — the AddOn resolves them from
	// the contract the account holds. NO automatic resumption after a roll this
	// process saw (post_roll, review P1 2026-12-08): entries stay held until a
	// restart re-seeds the ring and the mentor state on the new contract; a process
	// whose first ACK already names the new contract opens normally (audit-fix R3
	// F4 — this comment used to say the gate reopened by itself).
	if reason, blocked := at.entryBlockedByPreRoll(now); blocked {
		return at.admitRefuse(in, "contract_preroll", "contract_preroll: "+reason, func() {
			at.logWarnf("📜 contract roll: %s %s REFUSED — %s. Exits, stops and closes act on the contract the account holds.", sym, act, reason)
		})
	}

	// r22 RISK-GATES — THE DAILY GUARDRAILS, ON EVERY PATH. Decision, agent
	// door, planner arms, MENTOR arms and Picture all ask the one verdict
	// (daily_loss_gate.go): the daily loss limit on the bot's own P&L (latched
	// until 17:00 CT once hit), the daily profit target and max daily trades —
	// the same kernel Check the AI decision cycle runs. Before r22 only the AI
	// decision cycle evaluated them, so the mentor path never saw max trades
	// and a resting arm filled straight through a hit limit. Inert while the
	// guardrails master is OFF (the owner's live setting). No mentor waiver.
	// Only a DEFINITE limit refuses here; an unknown (unresolved close, failed
	// read) refuses at the mentor's authoring gate only, as before r22.
	if v := at.dailyGuardVerdictAt(now); v.Refuse && !v.Unverified {
		logf := func() {
			at.logWarnf("🔴 daily guardrail: %s %s REFUSED — %s", sym, act, v.Reason)
		}
		switch v.Class {
		case "daily_profit_target":
			return at.admitRefuse(in, "daily_profit_target", v.Reason, logf)
		case "max_daily_trades":
			return at.admitRefuse(in, "max_daily_trades", v.Reason, logf)
		default:
			return at.admitRefuse(in, "daily_loss", v.Reason, logf)
		}
	}

	if in.Path == admitDecision || in.Path == admitAgent {
		// D1 — consecutive-loss halt: after N consecutive losing closed trades this CME
		// session-day, block NEW entries until the next session.
		if reason, halted := at.consecutiveLossHaltedAt(now); halted {
			return at.admitRefuse(in, "consecutive_loss", "consecutive_loss_halt: "+reason, func() {
				at.logWarnf("🛑 consecutive-loss halt: %s entry REFUSED — %s. No new entries until the next CME session.", sym, reason)
				// W6 — P0 halt alert, deduped to once per CME session-day.
				at.emitAlert("P0", "halt", "halt:"+kernel.CMESessionDayKey(now),
					"🛑 Consecutive-loss halt", reason)
			})
		}
	} else {
		// Arm / picture / PEP: the ONE session-risk verdict (breaker + no-trade band +
		// T1 + per-session trade cap), refusal only — the arm pass's own caller
		// keeps its band-time cancel of resting arms. For pep the day-plan session
		// LIST, T1 and force-flat windows are inert (pep and the day plan are
		// exclusive: sessionEntryBlockedT1At and forceFlatWindowAt return at once
		// without a day plan), so only the consecutive-loss breaker can refuse here.
		if risk := at.sessionRiskGateAt(now); risk.Refuse {
			// B3 (release #3b) Q1 + N5, expanded m235: a MENTOR arm waives the
			// day-plan session LIST (lunch / first-N / outside-session /
			// sessions_enabled / registry / override / trade cap) — the mentor's
			// own window + news gates govern at authoring. KEPT as mentor
			// safeties: the red-news T1 blackout, the consecutive-loss breaker
			// and the force-flat windows. m314: the ONE force-flat window a
			// SWING4H arm is exempt from is the in-session EOD flat (the course
			// holds the swing by the 4h); the T1 blackout and the T1 lead still
			// refuse every setup.
			if in.Path == admitArm && in.MentorArm && (mentorWaivesSessionBand(risk) || (in.Swing && isEODFlatWindowRisk(risk))) {
				// session list / EOD-flat-for-swing: the mentor has its own rules.
			} else {
				return at.admitRefuse(in, risk.Class, risk.Reason, func() {
					at.logWarnf("🛑 session risk: %s %s REFUSED — %s", sym, act, risk.Reason)
					if risk.Class == "consecutive_loss" {
						at.emitAlert("P0", "halt", "halt:"+kernel.CMESessionDayKey(now),
							"🛑 Consecutive-loss halt", risk.Reason)
					}
				})
			}
		}
	}

	// P2.3 — LAST-ENTRY cutoff: block NEW entries after the session's last-entry
	// time (session end − DefaultLastEntryOffsetMin = 14:30 CT for NY). Gated on
	// day_plan → dormant by default.
	// ALL paths (CTO Q4): an arm placed between the cutoff and the EOD flat is
	// the class of bug W-EXEC-TRUTH exists for.
	// B3 N6: a MENTOR arm is exempt from the per-session last-entry cutoff (its
	// window is any hour); the only hard cutoff left is the CME daily halt — no
	// new mentor entries after 15:45 CT (15 min before the 16:00 break).
	if in.Path == admitPep {
		// PEP — its own last-entry rule: nothing at/after the flat time (the day
		// plan's session last-entry offset is inert for pep; the two are exclusive).
		if reason, blocked := at.pepPastEntryCutoff(now); blocked {
			return at.admitRefuse(in, "pep_after_flat_time", "pep_after_flat_time: "+reason, func() {
				at.logWarnf("🕒 pep last-entry cutoff: %s %s REFUSED — %s.", sym, act, reason)
			})
		}
	} else if in.Path == admitArm && in.MentorArm {
		if reason, blocked := at.mentorPastDailyHaltCutoff(now); blocked {
			return at.admitRefuse(in, "last_entry", "last_entry_cutoff: "+reason, func() {
				at.logWarnf("🕒 mentor last-entry cutoff: %s %s REFUSED — %s.", sym, act, reason)
			})
		}
	} else if reason, blocked := at.entryBlockedByLastEntryAt(now); blocked {
		return at.admitRefuse(in, "last_entry", "last_entry_cutoff: "+reason, func() {
			at.logWarnf("🕒 last-entry cutoff: %s %s REFUSED — %s. Entries reopen next session.", sym, act, reason)
		})
	}
	// Final review P2-1 (2026-11-29): the early-close flat covers every trader
	// (integ P3-4), so its entry half does too — on the decision and agent
	// paths, from 15m before a shortened day's close through the close. The
	// Day Plan / mentor cutoffs above do not run for a plain AI trader, which
	// was flattened at close − 5m and could open again on the next decision.
	// Counted as last_entry (the same rule, one more trader type).
	if in.Path == admitDecision || in.Path == admitAgent {
		if reason, blocked := earlyCloseEntryBlockedAt(now); blocked {
			return at.admitRefuse(in, "last_entry", "last_entry_cutoff: "+reason, func() {
				at.logWarnf("🕒 early-close entry cutoff: %s %s REFUSED — %s.", sym, act, reason)
			})
		}
	}

	if in.Path == admitDecision || in.Path == admitAgent {
		// P3.1 — SESSION GATE: entries only inside an ENABLED session window and
		// outside the no-trade sub-windows (first-5m, lunch). Gated on day_plan.
		reason, blocked, t1 := at.sessionEntryBlockedT1At(now)
		if blocked {
			return at.admitRefuse(in, "session_gate", "session_gate: "+reason, func() {
				at.logWarnf("🗓️ session gate: %s %s REFUSED — %s.", sym, act, reason)
			})
		}
		// W1b E13 — the force-flat windows (T1 lead, in-session EOD flat): the
		// arm and picture paths read them inside sessionRiskGateAt; the
		// decision and agent paths here. Both count them under their OWN
		// class, force_flat_window (W1b E13 repair — never session_gate).
		if reason, due := at.forceFlatWindowAt(now, t1); due {
			return at.admitRefuse(in, "force_flat_window", "force_flat_window: "+reason, func() {
				at.logWarnf("⏹ force-flat window: %s %s REFUSED — %s.", sym, act, reason)
			})
		}
	} else {
		// CME closed (weekend / holiday / daily halt): the arm, picture and pep
		// paths have no runCycle skip in front of them (Picture runs on the
		// live-bar goroutine), so they ask the calendar directly (CTO Q3).
		if closed, reason := kernel.CMEClosedReason(now); closed {
			return at.admitRefuse(in, "cme_closed", "cme_closed: "+reason, func() {
				at.logWarnf("🌙 cme closed: %s %s REFUSED — %s.", sym, act, reason)
			})
		}
	}

	if in.Path == admitDecision || in.Path == admitAgent {
		// W9 — PLAN-MODE gate: advisory (default) never gates; direction blocks
		// entries against the plan bias; strict blocks entries with no matched
		// scenario cited. Gated on day_plan → dormant by default.
		if reason, blocked := at.planModeBlockedAt(in.Decision, now); blocked {
			return at.admitRefuse(in, "plan_mode", "plan_mode: "+reason, func() {
				at.logWarnf("📐 plan-mode: %s %s REFUSED — %s.", sym, act, reason)
			})
		}
	}

	// W9 — APPROVAL gate: when approval_required is ON, entries are HELD until the
	// owner approves this CME session-day (POST /api/plan/approve). Default OFF =
	// fully automatic. ALL paths (CTO Q4).
	if at.approvalRequired() && !at.approvalGranted(now) {
		return at.admitRefuse(in, "approval_required", "approval_required", func() {
			at.logWarnf("✋ approval required: %s %s HELD — awaiting owner approval for this session.", sym, act)
			at.emitAlert("P0", "approval", "approval:"+kernel.CMESessionDayKey(now),
				"✋ Entry held — approval required", sym+" "+in.Action)
		})
	}

	if in.Path == admitArm || in.Path == admitPicture {
		// B7 — RE-ENTRY COOLDOWN, non-destructive (CTO Q5): the same verdict the
		// AI kernel reads, but a peek never clears the record the AI path relies
		// on. No ATR15 on these paths → the timer is the only unlock (stricter).
		if cd := at.reentryCooldownMinutes(); cd > 0 {
			if _, reason, blocked := discipline.ReentryPeek(at.id, in.Symbol, in.side(), cd, 0, in.Price, now.UnixMilli()); blocked {
				return at.admitRefuse(in, "reentry_cooldown", "reentry_cooldown: "+reason, func() {
					at.logWarnf("⛔ re-entry cooldown: %s %s REFUSED — %s.", sym, act, reason)
				})
			}
		}
	}

	// CLASS 48 — the ONE canonical entry gate. The decision path runs it here
	// at the LIVE execution price; the picture path runs its picture intent
	// (item 7); the arm path ran it at authoring THIS pass (G1: only a row
	// admitted this pass is placed).
	switch in.Path {
	case admitDecision:
		live := 0.0
		if md, merr := market.GetWithExchange(in.Symbol, at.exchange); merr == nil && md != nil {
			live = md.CurrentPrice
		}
		reason, refused := at.entryGateForDecisionAt(in.Decision, live, now)
		recordResearchGate("decision", "", 0, in.Decision.CitedScenario, reason, refused)
		if refused {
			if in.Record != nil {
				entryGateDecisionTelemetry(at, in.Record, reason)
				return in.Record.Error, true
			}
			return reason, true
		}
	case admitAgent:
		live := 0.0
		if md, merr := market.GetWithExchange(in.Symbol, at.exchange); merr == nil && md != nil {
			live = md.CurrentPrice
		}
		// W1b E9 — the agent door's bracket, fail-closed, BEFORE EntryGate:
		// legs 5/6 abstain on a missing stop/target/ATR (their fail-open
		// contract, written for callers that always supply one), and on a path
		// that never supplied one that abstention was permanently OFF.
		if reason, refused := agentBracketRefusal(in.Decision, live, armSeamATR5m(in.Symbol)); refused {
			return at.admitRefuse(in, "entry_gate", reason, func() {
				at.logWarnf("🚦 entry-gate REFUSED agent-path: %s", reason)
			})
		}
		if reason, refused := at.entryGateForDecisionAt(in.Decision, live, now); refused {
			if !strings.HasPrefix(reason, "entry_gate:") {
				reason = "entry_gate: " + reason
			}
			return at.admitRefuse(in, "entry_gate", reason, func() {
				at.logWarnf("🚦 entry-gate REFUSED agent-path: %s", reason)
			})
		}
	case admitPicture:
		if reason, refused := at.pictureEntryGate(in); refused {
			return at.admitRefuse(in, "entry_gate", reason, func() {
				at.logWarnf("🚦 entry-gate REFUSED picture-path: %s", reason)
			})
		}
	}

	// OPS NEW-2 (10-14) — STALE FEED / CLOCK STEP ON PLANNER ARMS. A planner
	// (or Picture-scenario) arm places a limit off the newest 1m close; with
	// the NT8 feed dead and the TCP link up, that close is frozen and the limit
	// lands on a dead price. The AI path has B4 and the mentor path its own
	// stale block; the arm send point had neither, though the guide said every
	// NEW entry needs a fresh feed. Same verdict as the mentor block
	// (kernel.EntryFeedStale: a clock-step hold, the wall bar-age rule, the
	// monotonic receipt age). Mentor arms keep their own block (mentor_mode.go,
	// and the mentor-only pass). Refused rows stay armed — a refusal is never a
	// cancellation — and are logged and counted once per episode per row.
	// It is the LAST step of the chain: every policy gate above names its own
	// refusal first (a breached daily loss, a no-trade band), and the one
	// question left before the send is whether the price it uses is current.
	if (in.Path == admitArm && !in.MentorArm) || in.Path == admitPep {
		if stale, why := at.armFeedStale(now); stale {
			// Counted under the leg that fired: clock_step (the hold after a
			// wall-clock step) or stale_data (bar age / receipt age). The log
			// line names the path and the row ([arm <plan:scenario:leg>]).
			class := "stale_data"
			if strings.HasPrefix(why, "clock_step") {
				class = "clock_step"
			}
			return at.admitRefuse(in, class, class+": "+why, func() {
				at.logWarnf("⛔ %s: %s %s REFUSED — %s. A planner arm needs a fresh 1m feed and no clock-step hold; the row stays armed, resting orders are not cancelled, exits and protection continue.", class, sym, act, why)
			})
		}
	}
	return "", false
}

// reentryCooldownMinutes is the strategy's re-entry cooldown (0 = off).
func (at *AutoTrader) reentryCooldownMinutes() int {
	if at.config.StrategyConfig == nil {
		return 0
	}
	return at.config.StrategyConfig.RiskControl.ReentryCooldownMinutes
}

// runningNow reads isRunning under its lock (safe from any goroutine).
func (at *AutoTrader) runningNow() bool {
	at.isRunningMutex.RLock()
	defer at.isRunningMutex.RUnlock()
	return at.isRunning
}

// AdmitManualEntry runs the one admission chain for an entry the owner asked
// for in agent chat (W-EXEC-TRUTH W0, CTO Q17). It is the decision chain with
// a decision that cites nothing, so STRICT refuses it exactly as it refuses an
// uncited AI decision. Returns the refusal text and true, or ("", false).
//
// W1b E9: it carries no bracket, so an open is ALWAYS refused ("no explicit
// stop", fail-closed). A chat entry that carries its stop and target goes
// through OpenManualEntry, which admits it with that bracket and sends it.
func (at *AutoTrader) AdmitManualEntry(symbol, action string) (string, bool) {
	return at.AdmitManualEntryAt(symbol, action, time.Now())
}

// AdmitManualEntryAt is AdmitManualEntry on an injected clock.
func (at *AutoTrader) AdmitManualEntryAt(symbol, action string, now time.Time) (string, bool) {
	return at.AdmitManualEntryBracketAt(symbol, action, 0, 0, now)
}

// AdmitManualEntryBracketAt is the agent door's admission with the entry's
// own bracket: the decision chain, then the bracket pre-check
// (agentBracketRefusal) and EntryGate with Stop/Target set, so legs 5 (R:R at
// the live price) and 6 (min-SL ×ATR5m) JUDGE it instead of abstaining.
func (at *AutoTrader) AdmitManualEntryBracketAt(symbol, action string, stop, target float64, now time.Time) (string, bool) {
	if action != "open_long" && action != "open_short" {
		return "", false
	}
	return at.admitEntry(admitIntent{
		Path: admitAgent, Symbol: symbol, Action: action, Now: now,
		Decision: &kernel.Decision{Action: action, Symbol: symbol, StopLoss: stop, TakeProfit: target},
	})
}

// agentBracketRefusal is the agent door's bracket evidence, fail-closed (W1b
// E9, CTO ruling): an entry the owner asked for in chat must carry its OWN
// stop and target, on the right side of the live price, with an ATR5m the stop
// floor can be judged against. Anything missing is a refusal that names it —
// never an abstention, and never the broker's maps standing in for it.
func agentBracketRefusal(d *kernel.Decision, live, atr5m float64) (string, bool) {
	const pre = "entry_gate: refused: "
	const why = " — a chat/agent entry must carry its own stop and target; EntryGate legs 5/6 cannot judge an entry without one and the broker would send another decision's bracket (fail-closed)"
	if d == nil || d.StopLoss <= 0 {
		return pre + "no explicit stop" + why, true
	}
	if d.TakeProfit <= 0 {
		return pre + "no explicit target" + why, true
	}
	if live <= 0 {
		return pre + "live price unknown — the bracket cannot be checked against it (fail-closed)", true
	}
	long := d.Action != "open_short"
	if (long && !(d.StopLoss < live && live < d.TakeProfit)) || (!long && !(d.TakeProfit < live && live < d.StopLoss)) {
		return fmt.Sprintf(pre+"bracket on the wrong side of live %.2f for %s (SL %.2f TP %.2f) (fail-closed)", live, d.Action, d.StopLoss, d.TakeProfit), true
	}
	if atr5m <= 0 {
		return pre + "ATR5m unknown — the stop floor (leg 6) cannot be judged (fail-closed)", true
	}
	return "", false
}

// OpenManualEntry is the agent door's ONE send for a new entry (W1b E9): it
// admits the entry WITH its own bracket, then sends that bracket itself. It
// never relies on what the broker's per-(symbol, side) SL/TP maps happen to
// hold — the AI's last decision, or a breakeven stop written into the same key.
//
// CME futures (NT8): the entry CARRIES its own bracket in the signal
// (OpenWithBracket, W1b FOLD-3 — the AddOn places entry + OCO bracket
// atomically from it); nothing is written to the shared SL/TP maps before the
// send, and a refused send leaves them untouched — a chat entry is never sent
// without its own protective stop. Other venues follow the AI path's order: open, then
// set; a failed set is returned as *ManualEntryUnprotected (the position is
// LIVE). An admission refusal is *ManualEntryRefusal, and so is a refusal by
// the execute-side rails the entry shares with an AI decision (W1b FOLD-2,
// Execute set — see sendManualEntry); every other error is the broker's (a
// send failure) and is neither.
func (at *AutoTrader) OpenManualEntry(symbol, action string, quantity float64, leverage int, stop, target float64) (map[string]interface{}, error) {
	return at.OpenManualEntryAt(symbol, action, quantity, leverage, stop, target, time.Now())
}

// ManualEntryRefusal is the manual-entry door's ADMISSION refusal: the one
// chain refused the entry and nothing reached the broker. It is the only
// error a caller may present as "refused by the admission gate" (W1b E9
// repair) — a broker send error, or an entry that opened without its bracket,
// is a different event and must never be told as a refusal.
type ManualEntryRefusal struct {
	Reason string
	// Execute is true when the refusal came from the execute-side rails the
	// entry shares with an AI decision (W1b FOLD-2: the max-contracts cap,
	// reconcile-before-open, max positions, the same-side check, a read the
	// send needs) rather than the admission chain. No entry reached the broker
	// either way.
	Execute bool
	// FlattenSent is true when reconcile-before-open SUBMITTED a flatten of an
	// orphan position (one no ledger row explains) before the entry was
	// refused (W1b FOLD-2 repair): the ENTRY was not sent, but a close order
	// was. Never told as "nothing was sent".
	FlattenSent bool
}

func (e *ManualEntryRefusal) Error() string {
	if e.FlattenSent {
		return "an orphan flatten was sent first (reconcile-before-open); the entry was refused: " + e.Reason
	}
	return e.Reason
}

// ManualEntryUnprotected is an entry the broker OPENED whose own stop/target
// then failed to set (the non-CME order: open, then set): a LIVE position with
// no bracket. Order is what the broker returned for the open.
type ManualEntryUnprotected struct {
	Symbol, Side string
	Order        map[string]interface{}
	Err          error
}

func (e *ManualEntryUnprotected) Error() string {
	return fmt.Sprintf("manual entry %s %s OPENED but its own bracket failed to set: %v (position UNPROTECTED)", e.Symbol, e.Side, e.Err)
}

func (e *ManualEntryUnprotected) Unwrap() error { return e.Err }

// OpenManualEntryAt is OpenManualEntry on an injected admission clock.
func (at *AutoTrader) OpenManualEntryAt(symbol, action string, quantity float64, leverage int, stop, target float64, now time.Time) (map[string]interface{}, error) {
	if action != "open_long" && action != "open_short" {
		return nil, fmt.Errorf("manual entry: %q is not an entry", action)
	}
	if refusal, refused := at.AdmitManualEntryBracketAt(symbol, action, stop, target, now); refused {
		return nil, &ManualEntryRefusal{Reason: refusal}
	}
	return at.sendManualEntry(symbol, action, quantity, leverage, stop, target)
}

// sendManualEntry is the door's send, AFTER admission (W1b FOLD-2): the AI
// decision's OWN execute path (executeOpenLong / executeOpenShort →
// openEntryWithRecord) with a Decision carrying the chat's stop and target.
// Reconcile-before-open, max positions, the same-side check and the order
// record (recordAndConfirmOrder: an order row under the entry's signal id)
// apply exactly as to an AI entry; the quantity is the owner's, judged here
// first (manualEntryQuantityRefusal: refused, never clamped). Outcomes are
// typed: a rail refused before any broker write → *ManualEntryRefusal
// (Execute; FlattenSent when reconcile had already sent an orphan flatten —
// the entry was not sent, the flatten was); an entry that opened without its
// bracket (non-CME) →
// *ManualEntryUnprotected; anything else after a broker write is the
// broker's own failure.
func (at *AutoTrader) sendManualEntry(symbol, action string, quantity float64, leverage int, stop, target float64) (map[string]interface{}, error) {
	if at.trader == nil {
		return nil, fmt.Errorf("manual entry NOT sent: no broker on this trader (fail-closed)")
	}
	// W117 F4 (CTO addendum 2) — an UNBOUND NT trader has no book: every
	// position read (margin, reconcile) would refuse with a misleading
	// "positions unknown". Refuse HERE, with the broker's own binding
	// wording, before any read — the entry still never sends.
	if ntTCP, ok := at.trader.(*ntTrader.TCPTrader); ok && !ntTCP.IsBound() {
		return nil, fmt.Errorf("ninjatrader/tcp: refusing manual %s entry on %s — trader has no bound account (select an account first)", action, symbol)
	}
	if reason, refused := at.manualEntryQuantityRefusal(symbol, quantity); refused {
		at.logWarnf("⛔ agent-chat entry %s %s REFUSED — %s. Nothing sent.", symbol, action, reason)
		return nil, &ManualEntryRefusal{Reason: reason, Execute: true}
	}
	d := &kernel.Decision{Action: action, Symbol: symbol, Leverage: leverage, StopLoss: stop, TakeProfit: target}
	rec := &store.DecisionAction{Action: action, Symbol: symbol, Leverage: leverage}
	m := &manualOpen{Quantity: quantity}
	execOpen := at.executeOpenLong
	if action == "open_short" {
		execOpen = at.executeOpenShort
	}
	err := execOpen(d, rec, m)
	if err == nil {
		if rec.Error != "" { // reconcile_owned: refused, stamped on the record, nil
			return nil, &ManualEntryRefusal{Reason: rec.Error, Execute: true, FlattenSent: m.flattenSent}
		}
		return m.order, nil
	}
	var unp *ManualEntryUnprotected
	if errors.As(err, &unp) {
		return unp.Order, err
	}
	if !m.brokerCalled {
		return nil, &ManualEntryRefusal{Reason: err.Error(), Execute: true, FlattenSent: m.flattenSent}
	}
	if m.flattenSent { // FOLD-2 repair: the broker's failure came AFTER an orphan flatten went out
		return nil, fmt.Errorf("an orphan flatten was sent first (reconcile-before-open); then the entry failed at the broker: %w", err)
	}
	return nil, err
}

// manualEntryQuantityRefusal is the chat door's quantity rule (W1b FOLD-2): on
// CME the owner's contract count is sent AS TYPED or refused — a whole number,
// at most the max-contracts cap the AI's sizing clamps to (resolveMaxContracts)
// — never clamped or truncated (the owner typed that number). Other venues
// send the requested quantity (the agent's validateTradeAction judged it).
func (at *AutoTrader) manualEntryQuantityRefusal(symbol string, quantity float64) (string, bool) {
	if !(quantity > 0) || math.IsInf(quantity, 0) {
		return fmt.Sprintf("refused: quantity %v must be a positive number", quantity), true
	}
	if !market.IsCMEFuturesSymbol(symbol) {
		return "", false
	}
	q := strconv.FormatFloat(quantity, 'f', -1, 64)
	if quantity != math.Trunc(quantity) {
		return "refused: quantity " + q + " is not a whole number of contracts", true
	}
	if c := at.resolveMaxContracts(); c > 0 && quantity > float64(c) {
		return fmt.Sprintf("refused: quantity %s exceeds the max-contracts cap %d", q, c), true
	}
	return "", false
}

// armFeedStale is the planner-arm stale-data verdict (OPS NEW-2): the newest
// 1m bar of the trader's symbol judged by kernel.EntryFeedStale — the SAME
// one-verdict function the mentor block calls. No bar provider wired (no NT8
// series at all: sandbox, tests) → not stale, as on the mentor path; a wired
// live-frame provider that reports no live frame since boot fails CLOSED
// (stale) even with an empty 1m cache, still behind the clock-step hold.
func (at *AutoTrader) armFeedStale(now time.Time) (bool, string) {
	if at == nil || market.FuturesBarsProvider == nil {
		return false, ""
	}
	newestOpen := int64(0)
	if bars := market.FuturesBarsProvider(at.futuresSymbol(), "1m", 1); len(bars) > 0 {
		newestOpen = bars[len(bars)-1].OpenTime
	}
	return kernel.EntryFeedStale(at.futuresSymbol(), newestOpen, now)
}
