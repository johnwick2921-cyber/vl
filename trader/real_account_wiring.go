package trader

// Real NT8 account per trader (owner order 2026-11-29). wireRealAccount is the
// ONLY production installer of the real-entry policy and the refusal notice,
// and it seeds the server's real-account set from the owner's stored, typed
// confirmation (store.RealAccountAuth). NewAutoTrader calls it unconditionally
// for every *TCPTrader (pinned: real_account_policy_test.go).

import (
	"fmt"
	"regexp"
	"strings"
	"time"

	"vl/kernel"
	ntwire "vl/provider/ninjatrader"
	"vl/safe"
	"vl/store"
	ntTrader "vl/trader/ninjatrader"
)

// Real-account alert kinds — all owner-pushed P0 ops kinds.
const (
	alertKindRealRefused = "real-account-refused" // a real entry was refused, with the reason
	alertKindRealOn      = "real-account-on"      // the owner confirmed a real account: real trading can start
	alertKindRealOff     = "real-account-off"     // real entries stopped (exits keep working) or the account was released
	// alertKindRealCalendar (final review P3-5) is the CME-calendar refusal of
	// a real entry — by design (a date that is not "normal", or the last 30 min
	// before an early close), not an incident: P2, at most one per account per
	// CT day. The only real-account kind that is not a P0.
	alertKindRealCalendar = "real-account-calendar"
)

func wireRealAccount(at *AutoTrader, nt *ntTrader.TCPTrader) {
	nt.SetRealEntryPolicy(func(qty float64) error {
		var bal ntwire.AccountBalancePayload
		have := false
		var balAge time.Duration
		if srv := nt.GetServer(); srv != nil {
			var received time.Time
			bal, received, have = srv.AccountStateReceivedFor(nt.BoundAccount())
			balAge = realBalanceAge(received, time.Now())
		}
		return realEntryPolicyCheck(at.config.StrategyConfig, at.mentorEnabled(), at.pepEnabled(), bal, have, balAge, qty)
	})
	nt.SetRealRefusalSink(func(account, what, reason string) {
		day := time.Now().In(kernel.CTLocation()).Format("2006-01-02")
		at.emitAlert("P0", alertKindRealRefused, account+"|"+day+"|"+realRefusalKey(reason),
			fmt.Sprintf("REAL account %s: entry refused", account),
			fmt.Sprintf("%s refused on the REAL account %s: %s. Nothing was sent. Exits keep working.", what, account, reason))
	})
	nt.SetRealCalendarRefusalSink(func(account, what, reason string) {
		at.realCalendarRefusalNotice(account, what, reason, time.Now())
	})
	if at.store == nil {
		return
	}
	get := func() (*store.RealAccountAuth, error) { return at.store.RealAccountAuth().Get(at.id) }
	row, err := get()
	if err != nil {
		// Review P3-6: never strand an open real position without exit rights
		// because one store read failed. Retry in the background; meanwhile a
		// bound NON-SIM account that NT8 shows holding a position is seeded
		// EXITS-ONLY so the rescue protective stop still passes the gate.
		at.logErrorf("🔴 real account: cannot read the stored confirmation (%v) — retrying; entries stay off until it is read", err)
		srv, bound := nt.GetServer(), nt.BoundAccount()
		safe.GoNamed("real-account-boot-recover", func() {
			realAccountBootRecover(srv, at.id, bound, get,
				realBootRecoverTries, realBootRecoverWait, at.logInfof,
				func(title, body string) {
					at.emitAlert("P0", alertKindRealOff, at.id+"|boot-recover|"+time.Now().UTC().Format(time.RFC3339Nano), title, body)
				})
		})
		return
	}
	applyRealAccountRow(nt.GetServer(), at.id, nt.BoundAccount(), row, at.logInfof)
}

// Boot recovery cadence for a failed real-account store read (review P3-6):
// 40 reads 15 s apart (10 min) — long enough for the AddOn to connect and
// stream the account's positions.
const (
	realBootRecoverTries = 40
	realBootRecoverWait  = 15 * time.Second
)

// realAccountBootRecover retries the stored real-account read. Each failed
// read checks whether the trader's bound account is a NON-SIM account that NT8
// shows holding a position; the first time it is, that account is seeded
// EXITS-ONLY (entries=false — never an entry right) and the owner is told, so
// a protective stop for the open position passes the gate. A successful read
// applies the stored row (applyRealAccountRow) and ends the loop.
func realAccountBootRecover(srv *ntwire.TCPServer, traderID, bound string, get func() (*store.RealAccountAuth, error),
	tries int, wait time.Duration, logf func(string, ...any), alert func(title, body string)) {
	if srv == nil || get == nil || tries < 1 {
		return
	}
	seeded := false
	var lastErr error
	for i := 0; i < tries; i++ {
		row, err := get()
		if err == nil {
			if row != nil && row.Active() && row.Account == bound {
				applyRealAccountRow(srv, traderID, bound, row, logf)
			} else if seeded {
				// Final review P3-8: no active row for this account — the seed
				// existed only to keep exits for a held position. Once NT8
				// PROVES the account flat with no working orders (fresh
				// positions frame AND fresh order book), drop it; unproven
				// flat keeps it, so exits are never blocked.
				if flat, why := ntTrader.RealAccountFlatOnBroker(srv, bound, SnapshotMaxAge(), time.Now()); flat {
					if derr := srv.SetRealAccountAuthFor(traderID, nil); derr != nil {
						logf("🔴 real account: store read back (no active row for %s → %s) and NT8 shows it flat, but dropping the exits-only seed failed: %v", traderID, bound, derr)
					} else {
						logf("💵 real account: store read back (no active row for %s → %s) and NT8 shows it flat with no working orders — the exits-only seed is dropped", traderID, bound)
					}
				} else {
					logf("💵 real account: store read back (no active row for %s → %s); the exits-only seed is kept so exits are never blocked (%s)", traderID, bound, why)
				}
			}
			return
		}
		lastErr = err
		if !seeded && realBootSeedable(srv, bound) {
			e := &ntwire.RealAccountAuthEntry{Account: bound, Entries: false, MaxQty: ntTrader.RealMaxContracts()}
			if serr := srv.SetRealAccountAuthFor(traderID, e); serr != nil {
				logf("🔴 real account: exits-only seed for %s → %s refused: %v", traderID, bound, serr)
			} else {
				seeded = true
				logf("💵 real account: store unreadable (%v) and NT8 shows %s holding a position — seeded EXITS-ONLY for trader %s (no entries)", err, bound, traderID)
				if alert != nil {
					alert(fmt.Sprintf("REAL account %s: store unreadable — exits only", bound),
						fmt.Sprintf("Trader %s: the real-account confirmation could not be read at boot (%v). NT8 shows %s holding a position, so it is EXITS-ONLY (protective stops and closes work, no new entries) until the store reads back.", traderID, err, bound))
				}
			}
		}
		if i < tries-1 {
			time.Sleep(wait)
		}
	}
	logf("🔴 real account: gave up reading the stored confirmation for %s after %d tries (%v) — %s", traderID, tries, lastErr,
		map[bool]string{true: "the exits-only seed holds", false: "this trader stays SIM-only"}[seeded])
	if alert != nil && !seeded {
		alert("REAL account: confirmation unreadable",
			fmt.Sprintf("Trader %s: the real-account confirmation could not be read after %d tries (%v). It stays SIM-only for real entries; restart the bot once the store is healthy.", traderID, tries, lastErr))
	}
}

// realBootSeedable: bound is a NON-SIM account on NT8's live list and its
// last positions frame (any age) shows a non-zero position.
func realBootSeedable(srv *ntwire.TCPServer, bound string) bool {
	if srv == nil || bound == "" {
		return false
	}
	accts, _ := srv.GetAccountsList()
	nonSim := false
	for _, a := range accts {
		if a.Name == bound {
			nonSim = !a.IsSim
			break
		}
	}
	if !nonSim {
		return false
	}
	positions, ok := srv.PositionsFor(bound)
	if !ok {
		return false
	}
	for _, p := range positions {
		if p.Quantity != 0 {
			return true
		}
	}
	return false
}

// realRefusalNumber matches a number with any unit letters glued to it ("2",
// "0.5", "-150.00", "12s", "1m15s", "LTE1"'s trailing "1").
var realRefusalNumber = regexp.MustCompile(`[0-9][0-9.a-zµ]*`)

// realRefusalKey is the refusal reason with every number replaced by "#", so
// one DISTINCT reason is pushed once per CT day even when its numbers (a frame
// age, a size) change every cycle, while two different reasons never share a
// key (review P3-3: the old key cut at the first digit, so every "qty …"
// reason was one key). A P0 is exempt from the push budgets, so the dedupe
// key is the only brake.
func realRefusalKey(reason string) string {
	return strings.TrimSpace(realRefusalNumber.ReplaceAllString(reason, "#"))
}

// realBalanceFreshFor is how old the broker balance frame may be when a real
// entry is judged (the AddOn polls every account's balance each 30 s
// heartbeat) — the positions frame's window.
const realBalanceFreshFor = 75 * time.Second

func realBalanceAge(received, now time.Time) time.Duration {
	if received.IsZero() {
		return time.Duration(1<<62 - 1) // never received a time: not fresh
	}
	return now.Sub(received)
}

// applyRealAccountRow puts one stored row into the server's set. Only an active
// row (confirmed / exits_only) for the trader's CURRENT binding counts; entries
// need confirmed AND VL_REAL_ACCOUNTS=on.
func applyRealAccountRow(srv *ntwire.TCPServer, traderID, bound string, row *store.RealAccountAuth, logf func(string, ...any)) {
	if srv == nil || row == nil || !row.Active() || row.Account == "" || row.Account != bound {
		return
	}
	e := &ntwire.RealAccountAuthEntry{
		Account: row.Account,
		Entries: row.State == store.RealAccountConfirmed && ntTrader.RealAccountsOn(),
		MaxQty:  ntTrader.RealMaxContracts(),
	}
	if err := srv.SetRealAccountAuthFor(traderID, e); err != nil {
		logf("🔴 real account: trader %s → %s NOT authorised: %v", traderID, row.Account, err)
		return
	}
	logf("💵 real account: trader %s → %s state=%s entries=%v max_qty=%d", traderID, row.Account, row.State, e.Entries, e.MaxQty)
}

// realEntryPolicyCheck is the strategy-side precondition for ONE real entry
// (owner decision 2, 2026-11-29; guardrails + broker truth folded from the v2
// safety review). Every leg is EXPLICIT: an unset value, a default or an env
// fallback never counts. Over the cap is refused, never resized.
func realEntryPolicyCheck(cfg *store.StrategyConfig, mentor, pep bool, bal ntwire.AccountBalancePayload, haveBal bool, balAge time.Duration, qty float64) error {
	if cfg == nil {
		return fmt.Errorf("no strategy config — real entries need explicit limits")
	}
	rc := cfg.RiskControl
	if rc.GuardrailsEnabled == nil || !*rc.GuardrailsEnabled {
		return fmt.Errorf("guardrails_enabled must be ON (without it the daily loss limit is not enforced)")
	}
	if rc.DailyLossEnabled == nil || !*rc.DailyLossEnabled {
		return fmt.Errorf("daily_loss_enabled must be ON in Studio")
	}
	if rc.DailyLossLimitUSD <= 0 {
		return fmt.Errorf("daily_loss_limit_usd must be set above 0 in Studio (no env fallback for a real account)")
	}
	var capName string
	var capN int
	switch {
	case pep:
		capName = "pep_contracts"
		if cfg.Pep != nil && cfg.Pep.Contracts != nil {
			capN = *cfg.Pep.Contracts
		}
	case mentor:
		capName, capN = "mentor_max_contracts", rc.MentorMaxContracts
	default:
		capName, capN = "max_contracts_per_order", rc.MaxContractsPerOrder
	}
	if capN <= 0 {
		return fmt.Errorf("%s must be set explicitly above 0 in Studio (the default does not count for a real account)", capName)
	}
	if qty > float64(capN) {
		return fmt.Errorf("qty %.0f is over %s=%d — refused, never resized", qty, capName, capN)
	}
	if !haveBal {
		return fmt.Errorf("no broker balance frame for the real account — the broker-truth loss check cannot run")
	}
	if balAge > realBalanceFreshFor || balAge < 0 {
		return fmt.Errorf("the broker balance frame is not fresh (%s old, need ≤ %s) — the broker-truth loss check cannot run", balAgeText(balAge), realBalanceFreshFor)
	}
	if pnl := bal.RealizedPnL + bal.UnrealizedPnL; pnl <= -rc.DailyLossLimitUSD {
		return fmt.Errorf("broker truth: account P&L %.2f (realized %.2f + open %.2f) is at or past -daily_loss_limit_usd %.2f",
			pnl, bal.RealizedPnL, bal.UnrealizedPnL, rc.DailyLossLimitUSD)
	}
	return nil
}

func balAgeText(d time.Duration) string {
	if d >= time.Duration(1<<62-1) {
		return "never"
	}
	return d.Round(time.Second).String()
}

// NotifyRealAccount is the API's owner notice for a real-account change
// (confirmed / entries stopped / released). P0, pushed to the owner's phone.
func (at *AutoTrader) NotifyRealAccount(on bool, account, body string) {
	ev := account + "|" + time.Now().UTC().Format(time.RFC3339Nano)
	if on {
		title := fmt.Sprintf("REAL account %s: confirmed — this trader may trade it", account)
		at.logInfof("💵 %s — %s", title, body)
		at.emitAlert("P0", alertKindRealOn, ev, title, body)
		return
	}
	title := fmt.Sprintf("REAL account %s: real entries OFF", account)
	at.logInfof("💵 %s — %s", title, body)
	at.emitAlert("P0", alertKindRealOff, ev, title, body)
}

// RealAccountsBootLine is the one boot line: real_accounts=on|off and the
// stored confirmed / exits_only bindings ("trader->account").
func RealAccountsBootLine(st *store.Store) string {
	onOff := "off"
	if ntTrader.RealAccountsOn() {
		onOff = "on"
	}
	var conf, exits []string
	if st != nil {
		rows, err := st.RealAccountAuth().ActiveRows()
		if err != nil {
			return fmt.Sprintf("real_accounts=%s confirmed=n/a exits_only=n/a max_contracts=%d (store read failed: %v)", onOff, ntTrader.RealMaxContracts(), err)
		}
		for _, r := range rows {
			if r.State == store.RealAccountConfirmed {
				conf = append(conf, r.TraderID+"->"+r.Account)
			} else {
				exits = append(exits, r.TraderID+"->"+r.Account)
			}
		}
	}
	return fmt.Sprintf("real_accounts=%s confirmed=[%s] exits_only=[%s] max_contracts=%d",
		onOff, strings.Join(conf, ","), strings.Join(exits, ","), ntTrader.RealMaxContracts())
}

// realCalendarRefusalNotice (final review P3-5) is the owner notice for a
// CME-calendar refusal of a real entry. The refusal is BY DESIGN (owner rule:
// no new real entry on a date that is not "normal", nor in the last 30 min
// before an early close), so it is not a P0: it is logged, and ONE P2 alert
// (row + info push) is raised per account per CT day — the event id is the
// account and the CT day only, whatever the reason or how many cycles hit it.
func (at *AutoTrader) realCalendarRefusalNotice(account, what, reason string, now time.Time) {
	day := now.In(kernel.CTLocation()).Format("2006-01-02")
	created, _ := at.emitAlert("P2", alertKindRealCalendar, account+"|"+day,
		fmt.Sprintf("REAL account %s: no new entries today (CME calendar)", account),
		fmt.Sprintf("%s was not sent on the REAL account %s: %s. This is the calendar rule, not a fault; SIM is unchanged and exits keep working. Told once per CT day.", what, account, reason))
	if created {
		at.logInfof("💵 real account %s: %s refused by the CME calendar rule — %s (P2 notice, once per CT day)", account, what, reason)
	}
}
