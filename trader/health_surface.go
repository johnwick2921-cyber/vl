package trader

import (
	"time"

	"vl/market"
)

// HealthIsRunning reports whether this trader's loop is currently running
// (P2-6: /api/health's trader-running count). Read-only.
func (at *AutoTrader) HealthIsRunning() bool {
	if at == nil {
		return false
	}
	at.isRunningMutex.RLock()
	defer at.isRunningMutex.RUnlock()
	return at.isRunning
}

// HealthFeedStatus returns the NT8 price-feed status string from the most
// recent feed_status frame ("" until one arrives — the admission gate is
// default-ALLOW in that state, and the health payload says so, never a
// fabricated "up").
func (at *AutoTrader) HealthFeedStatus() string {
	if at == nil {
		return ""
	}
	nt := at.armedTrader()
	if nt == nil {
		return ""
	}
	return nt.FeedStatus()
}

// HealthFeedMode returns the broker market-data mode from the most recent
// feed_status frame ("realtime" | "delayed" | "" = UNKNOWN). "" never means
// realtime — the UI must label it as broker mode unknown, not realtime.
func (at *AutoTrader) HealthFeedMode() string {
	if at == nil {
		return ""
	}
	nt := at.armedTrader()
	if nt == nil {
		return ""
	}
	return nt.FeedMode()
}

// HealthLinkDownSince (fix/nt8-autostart-1205 round 2, P3-4) is the NT8 link
// down spell start the nt8-link-down P0 keys its episode on (ntLinkStateFn — the
// same read, so the worker's "AddOn link down" alert for the outage carries the
// same "linkdown:<unix>" id and is not pushed twice). ok=false while the link is
// up, for a non-NT trader, or when no spell start is known.
func (at *AutoTrader) HealthLinkDownSince() (time.Time, bool) {
	if at == nil {
		return time.Time{}, false
	}
	connected, since, known := ntLinkStateFn(at)
	if !known || connected || since.IsZero() {
		return time.Time{}, false
	}
	return since, true
}

// HealthLinkConnected reports the REAL NT8 TCP socket state for the health
// payload (P-D stale link latch): true only while a client is actually
// connected. A latched feed_status frame alone is NOT link evidence —
// feed_status is edge-triggered (sent only on change), so its last value can
// outlive the socket by hours. ok=false when there is no NT8 TCP trader to
// measure.
func (at *AutoTrader) HealthLinkConnected() (connected, ok bool) {
	if at == nil {
		return false, false
	}
	nt := at.armedTrader()
	if nt == nil {
		return false, false
	}
	return nt.IsConnected(), true
}

// HealthLastBarAgeMs returns the age of the newest 1m bar from the shared
// futures bars provider (the same source the kernel reads), or ok=false when
// no bar is available.
func (at *AutoTrader) HealthLastBarAgeMs(now time.Time) (ageMs int64, ok bool) {
	if at == nil || market.FuturesBarsProvider == nil {
		return 0, false
	}
	bars := market.FuturesBarsProvider(at.futuresSymbol(), "1m", 1)
	if len(bars) == 0 {
		return 0, false
	}
	return now.UnixMilli() - bars[len(bars)-1].OpenTime, true
}
