package trader

import "time"

// ntLinkStateFn — RED stub (replaced by the real read in the fix commit).
var ntLinkStateFn = func(at *AutoTrader) (connected bool, downSince time.Time, known bool) {
	return false, time.Time{}, false
}
