package telegram

import "vl/store"

// NotifyOwnerTrade sends one OUTBOUND trade message (a position opened, added
// to, partly closed or closed — internal/tradealert, owner order 2026-11-28) to
// the owner's bound chat. It is the SAME sender the ops alerts use (token and
// bound chat read from the store at call time; unbound or no token = the
// ErrNotBound skip), but the caller is a SEPARATE channel with its own queue,
// worker and budget: a trade message never takes an ops slot and never waits
// behind or delays an ops P0. It opens NO inbound surface.
func NotifyOwnerTrade(st *store.Store, text string) error { return SendOwnerText(st, text) }
