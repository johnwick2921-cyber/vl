package ninjatrader

import (
	"fmt"
	"sort"
	"strings"
	"time"
	"vl/kernel"

	ntwire "vl/provider/ninjatrader"
	"vl/store"
)

// ContractBootLine is the ROLL WAVE's boot line (D6). Every field is READ
// (A11): the contract from the AddOn's ACK with its receipt time, the census
// from the store, the filtered-out count from the rehydrate that just ran, the
// roll from the server's record. A field the process cannot know prints n/a.
//
// Pure so a fixture can pin the wording without a server.
func ContractBootLine(symbol string, fact ntwire.ContractFact, haveFact bool, census map[string]int64,
	readerBarsKept, readerBarsFiltered int, ringReseeded bool) string {
	cur := "n/a (no subscription ACK received; nothing stamped in the store)"
	if haveFact {
		when := "boot"
		if !fact.ReceivedAt.IsZero() {
			when = kernel.ClockCTSeconds(fact.ReceivedAt)
		}
		cur = fmt.Sprintf("%s (source=%s@%s)", fact.Contract, fact.Source, when)
	}
	// Census, stable order: named contracts sorted, then spans-roll, then null.
	var names []string
	for k := range census {
		if k != "" && k != store.ContractMixed {
			names = append(names, k)
		}
	}
	sort.Strings(names)
	parts := make([]string, 0, len(names)+2)
	for _, k := range names {
		parts = append(parts, fmt.Sprintf("%s=%d", strings.TrimPrefix(k, symbol+" "), census[k]))
	}
	parts = append(parts, fmt.Sprintf("spans-roll=%d", census[store.ContractMixed]))
	parts = append(parts, fmt.Sprintf("null=%d", census[""]))
	lastRoll := "none"
	if haveFact && fact.Previous != "" {
		lastRoll = fmt.Sprintf("%s→%s @%s", fact.Previous, fact.Contract, kernel.ClockCTSeconds(fact.RolledAt))
	}
	reseeded := "no"
	if ringReseeded {
		reseeded = "yes"
	}
	return fmt.Sprintf("📜 contract: current=%s · bars by contract: %s · readers filtered=%d/%d (kept/read) · ring reseeded=%s · last roll=%s",
		cur, strings.Join(parts, " "), readerBarsKept, readerBarsKept+readerBarsFiltered, reseeded, lastRoll)
}

// SourceBootLine is the BAR-SOURCE WAVE's boot line: which feed wrote the
// store's rows, and whether this process has caught the replay on a different
// scale from live. Every field read; the threshold is stated as [I].
func SourceBootLine(symbol string, census map[string]int64, mismatches []ntwire.ScaleMismatch, pct float64, hold string) string {
	mm := "none"
	if len(mismatches) > 0 {
		parts := make([]string, 0, len(mismatches))
		for _, m := range mismatches {
			if m.Symbol != symbol {
				continue
			}
			parts = append(parts, fmt.Sprintf("%s@%s Δ=%.2f (replay %.2f vs live %.2f, %d dropped)",
				m.Timeframe, kernel.ClockCTSeconds(m.At), m.DeltaPts, m.LastHistoricalC, m.FirstLiveC, m.HistoricalDropped))
		}
		if len(parts) > 0 {
			mm = strings.Join(parts, "; ")
		}
	}
	if hold == "" {
		hold = "replay-hold: n/a"
	}
	return fmt.Sprintf("📼 bar source: %s live=%d historical=%d mixed=%d off-scale=%d null=%d · replay-never-overwrites-live=on · unverified-replay-held=on · %s · scale-mismatch threshold=%.2f%%[env:%s] AND %.0fx[env:%s] median body [I] · mismatches this process: %s",
		symbol, census[store.BarSourceLive], census[store.BarSourceHistorical], census[store.BarSourceMixed], census[store.BarSourceOffScale], census[""], hold, pct*100, ntwire.ScaleMismatchPctSource(), ntwire.ScaleMismatchRangeMult, ntwire.ScaleMismatchRangeMultSource(), mm)
}

// contractBootLineFor assembles the line from live sources. Called after the
// boot rehydrate and again after a roll reseed.
func contractBootLineFor(bh *store.BarHistoryStore, server *ntwire.TCPServer, symbol string, kept, filtered int, reseeded bool) string {
	var fact ntwire.ContractFact
	have := false
	if server != nil {
		fact, have = server.CurrentContract(symbol)
	}
	if !have && bh != nil {
		if c, ok := bh.LatestContract(symbol); ok {
			fact, have = ntwire.ContractFact{Contract: c, Source: "store-fallback"}, true
		}
	}
	census := map[string]int64{}
	if bh != nil {
		if c, err := bh.ContractCensus(symbol); err == nil {
			census = c
		}
	}
	_ = time.Now
	return ContractBootLine(symbol, fact, have, census, kept, filtered, reseeded)
}

// OrderContractBootLine (CONTRACT ROLL, fix/contract-roll-1207) — the ORDER side
// of the contract next to the bars side, every field READ: the bars contract from
// the subscribed ACK, the order contract (NT8's front month) and NT8's next
// rollover from the AddOn's report, with the report's source and age, and the
// far-side build. A field this process has not received prints n/a; "match" is
// only ever yes/no when BOTH sides were received.
func OrderContractBootLine(symbol string, bars ntwire.ContractFact, haveBars bool, order ntwire.OrderContractFact, haveOrder bool, farSideBuild string, now time.Time) string {
	barsTxt := "n/a (no subscribed ACK yet)"
	if haveBars {
		barsTxt = bars.Contract
	}
	ordersTxt := "n/a (no AddOn contract report yet)"
	next := "n/a"
	match := "n/a"
	if haveOrder {
		ordersTxt = fmt.Sprintf("%s (NT8 front month; %s %s ago)", order.FrontMonth, order.Source, now.Sub(order.ReceivedAt).Round(time.Second))
		if order.NextContract != "" && !order.NextRollAt.IsZero() {
			next = fmt.Sprintf("%s from %s (%s, NT8 rollover table)", order.NextContract, order.NextRollDate, kernel.FormatCT(order.NextRollAt))
		}
		if haveBars {
			match = "no — NEW ENTRIES REFUSED until they agree"
			if strings.EqualFold(strings.TrimSpace(order.FrontMonth), strings.TrimSpace(bars.Contract)) {
				match = "yes"
			}
		}
	}
	build := farSideBuild
	if build == "" {
		build = "n/a"
	}
	return fmt.Sprintf("📜 contract orders-vs-bars %s: bars=%s · orders=%s · match=%s · next roll=%s · addon=%s (reports from %s)",
		symbol, barsTxt, ordersTxt, match, next, build, ntwire.MinAddonBuildContractRoll)
}

func orderContractBootLineFor(server *ntwire.TCPServer, symbol string, now time.Time) string {
	var bars ntwire.ContractFact
	var order ntwire.OrderContractFact
	haveBars, haveOrder, build := false, false, ""
	if server != nil {
		bars, haveBars = server.CurrentContract(symbol)
		order, haveOrder = server.OrderContract(symbol)
		build = server.FarSideBuildID()
	}
	return OrderContractBootLine(symbol, bars, haveBars, order, haveOrder, build, now)
}

// RollBookSummary (audit-fix R3 F4) is the owner-facing "what is open right
// now" for the contract-roll pushes: per account NT8 listed (else this trader's
// bound account), the open positions and the WORKING orders as the AddOn last
// reported them — every value READ from the received frames; an account with no
// positions/orders frame yet says n/a (never "flat").
func (t *TCPTrader) RollBookSummary() string {
	if t == nil || t.server == nil {
		return "n/a (no NT8 wire)"
	}
	var names []string
	if accts, _ := t.server.GetAccountsList(); len(accts) > 0 {
		for _, a := range accts {
			if strings.TrimSpace(a.Name) != "" {
				names = append(names, a.Name)
			}
		}
	}
	if len(names) == 0 && strings.TrimSpace(t.boundAccount) != "" {
		names = []string{t.boundAccount}
	}
	if len(names) == 0 {
		return "n/a (NT8 has listed no account yet)"
	}
	sort.Strings(names)
	parts := make([]string, 0, len(names))
	for _, acct := range names {
		pos := "positions n/a (no positions frame yet)"
		if ps, ok := t.server.PositionsFor(acct); ok {
			if len(ps) == 0 {
				pos = "flat"
			} else {
				ss := make([]string, 0, len(ps))
				for _, p := range ps {
					ss = append(ss, fmt.Sprintf("%s %d %s @ %.2f", p.Side, p.Quantity, p.Symbol, p.AvgPrice))
				}
				pos = strings.Join(ss, ", ")
			}
		}
		ord := "working orders n/a (no order book yet)"
		if book, ok := t.server.OrderSnapshots().Latest(acct); ok {
			var ws []string
			for _, o := range book.Orders {
				if o.Liveness() == ntwire.LivenessTerminal {
					continue
				}
				px := o.LimitPrice
				if o.StopPrice > 0 {
					px = o.StopPrice
				}
				ws = append(ws, fmt.Sprintf("%s %s %.2f ×%d", nonEmptyName(o.Name, o.OrderID), o.Type, px, o.Quantity))
			}
			if len(ws) == 0 {
				ord = "no working orders"
			} else {
				ord = fmt.Sprintf("%d working order(s): %s", len(ws), strings.Join(ws, ", "))
			}
		}
		parts = append(parts, acct+": "+pos+"; "+ord)
	}
	return strings.Join(parts, " | ")
}

func nonEmptyName(name, id string) string {
	if strings.TrimSpace(name) != "" {
		return name
	}
	if strings.TrimSpace(id) != "" {
		return "id " + id
	}
	return "(unnamed)"
}
