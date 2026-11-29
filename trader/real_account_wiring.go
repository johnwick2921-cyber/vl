package trader

// Real NT8 account per trader (owner order 2026-11-29). wireRealAccount is the
// ONLY production installer of the real-entry policy and the refusal notice,
// and it seeds the server's real-account set from the owner's stored, typed
// confirmation (store.RealAccountAuth). NewAutoTrader calls it unconditionally
// for every *TCPTrader (pinned: real_account_policy_test.go).

import (
	"fmt"
	"strings"
	"time"

	"vl/kernel"
	ntwire "vl/provider/ninjatrader"
	"vl/store"
	ntTrader "vl/trader/ninjatrader"
)

// Real-account alert kinds — all owner-pushed P0 ops kinds.
const (
	alertKindRealRefused = "real-account-refused" // a real entry was refused, with the reason
	alertKindRealOn      = "real-account-on"      // the owner confirmed a real account: real trading can start
	alertKindRealOff     = "real-account-off"     // real entries stopped (exits keep working) or the account was released
)

func wireRealAccount(at *AutoTrader, nt *ntTrader.TCPTrader) {
	nt.SetRealEntryPolicy(func(qty float64) error {
		var bal ntwire.AccountBalancePayload
		have := false
		if srv := nt.GetServer(); srv != nil {
			bal, have = srv.AccountStateFor(nt.BoundAccount())
		}
		return realEntryPolicyCheck(at.config.StrategyConfig, at.mentorEnabled(), at.pepEnabled(), bal, have, qty)
	})
	nt.SetRealRefusalSink(func(account, what, reason string) {
		day := time.Now().In(kernel.CTLocation()).Format("2006-01-02")
		at.emitAlert("P0", alertKindRealRefused, account+"|"+day+"|"+realRefusalKey(reason),
			fmt.Sprintf("REAL account %s: entry refused", account),
			fmt.Sprintf("%s refused on the REAL account %s: %s. Nothing was sent. Exits keep working.", what, account, reason))
	})
	if at.store == nil {
		return
	}
	row, err := at.store.RealAccountAuth().Get(at.id)
	if err != nil {
		at.logErrorf("🔴 real account: cannot read the stored confirmation (%v) — this trader stays SIM-only", err)
		return
	}
	applyRealAccountRow(nt.GetServer(), at.id, nt.BoundAccount(), row, at.logInfof)
}

// realRefusalKey is the stable part of a refusal reason (the text before the
// first number or parenthesis), so one kind of refusal is pushed once per CT
// day even when its numbers (a frame age, a size) change every cycle. A P0 is
// exempt from the push budgets, so the dedupe key is the only brake.
func realRefusalKey(reason string) string {
	cut := len(reason)
	if i := strings.IndexAny(reason, "0123456789("); i >= 0 {
		cut = i
	}
	return strings.TrimSpace(reason[:cut])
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
func realEntryPolicyCheck(cfg *store.StrategyConfig, mentor, pep bool, bal ntwire.AccountBalancePayload, haveBal bool, qty float64) error {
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
	if pnl := bal.RealizedPnL + bal.UnrealizedPnL; pnl <= -rc.DailyLossLimitUSD {
		return fmt.Errorf("broker truth: account P&L %.2f (realized %.2f + open %.2f) is at or past -daily_loss_limit_usd %.2f",
			pnl, bal.RealizedPnL, bal.UnrealizedPnL, rc.DailyLossLimitUSD)
	}
	return nil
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
