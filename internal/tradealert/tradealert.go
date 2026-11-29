// Package tradealert sends the owner ONE Telegram message per position fill
// change — opened, added to, partly closed, closed (owner order 2026-11-28:
// "why in and out not notify on telegram position" -> "when done"). Until this
// the owner's Telegram carried ops alerts only (internal/ownerpush); a trade
// that opened and closed while he was away from the dashboard reached him
// nowhere.
//
// SOURCE. The trigger is the committed write of a trader_positions row
// (store.PositionStore events, store/position_events.go) — the FILL as the
// ledger recorded it, from every writer (the armed/mentor fill handler, the AI
// fill poll, the NT8 exit receipts, the reconcile). An order that is placed,
// working, rejected or cancelled never writes that table and never produces a
// message.
//
// GUARANTEES, each pinned in tradealert_test.go:
//   - SEPARATE from the ops channel: its own queue, its own worker, its own
//     budget (PerHourDefault/hour). A trade message never uses an ops slot
//     (<=3/hour per kind, <=30/hour total) and never sits in the ops queue.
//     Both reach the SAME bot and chat, so the trade worker spaces its own
//     sends >= MinSendGapDefault apart (it never waits on, or spaces, an ops
//     send — the ops worker is not touched).
//   - never blocks the caller: Enqueue is a mutex-guarded append to a bounded
//     queue (the lock is released by a defer, so a panic inside cannot leave
//     it held); when it is full the OLDEST waiting trade message is dropped
//     (counted, WARN), the newest kept. The store calls it right after the
//     commit, so the order / close path never waits on Telegram.
//   - compose delay: an OPEN, and a close / partial close from any writer that
//     did not commit pnl_corrected in the same transaction (every writer but
//     store.ApplyNT8Exit — PositionEvent.Settled), is composed
//     ComposeDelayDefault after the fill, re-reading the row then, so the
//     broker's stop / target and the close path's pnl_corrected stamp have
//     landed.
//   - the worker survives a panic: a panic anywhere in a drain pass restarts
//     it (counted, ERROR), at most workerRestartMax times an hour; past that it
//     stops (WorkerStopped, ERROR) instead of spinning.
//   - no dedupe: every committed fill change is its own message (a real fill
//     is never folded into another one).
//   - a failed send is retried with backoff (30 s, 1, 2, 4 min; at most
//     maxAttempts tries) from a bounded retry list, then given up (counted,
//     ERROR). Every attempt takes a budget slot, so a dead network can never
//     turn into a retry storm.
//   - every error in building or sending is logged and ignored; a panic in the
//     composer or the sender is recovered on the worker. Nothing here writes
//     to the database or touches a strategy, trader, binding or key.
//   - switches: TRADE_ALERTS=off (also 0 / false / no) in the environment turns
//     every trade message off; the owner turns a single trader off in the
//     Telegram dialog (store trade_alert_settings, no row = ON). Both are read
//     per event, so a change applies to the next fill without a restart.
//   - never on a friend instance (no Telegram there; main.go does not start it
//     and the worker refuses independently).
package tradealert

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"vl/internal/friendmode"
	"vl/internal/ownerpush"
	"vl/logger"
	"vl/safe"
	"vl/store"
)

const (
	// QueueCapDefault bounds the trade messages waiting for the worker.
	QueueCapDefault = 256
	// PerHourDefault is the trade channel's own budget (send attempts per
	// rolling hour). Far above any real day (the busiest box day had 12 fills
	// per trader); it exists so a runaway writer cannot flood the chat.
	PerHourDefault = 200
	// SendTimeoutDefault bounds one send; the Telegram client has its own
	// shorter HTTP timeout, this is the worker's own backstop.
	SendTimeoutDefault = 20 * time.Second
	// ComposeDelayDefault: an OPEN is composed this long after the fill so the
	// stop / target the broker accepted and the plan stamp have landed; so is
	// a close / partial close whose writer did not stamp pnl_corrected in the
	// same transaction (the legacy close path stamps it a few statements after
	// the close write).
	ComposeDelayDefault = 3 * time.Second
	// MinSendGapDefault spaces the trade worker's sends: the ops alerts go
	// through the same bot to the same chat, and Telegram limits a chat to
	// about one message a second.
	MinSendGapDefault = time.Second

	maxAttempts      = 5
	retryBackoffBase = 30 * time.Second
	retryBackoffMax  = 5 * time.Minute
	retryCap         = 64
	tickEvery        = 5 * time.Second

	// workerRestartMax bounds the worker restarts in a rolling hour; one more
	// panic past it stops the worker (WorkerStopped) instead of spinning.
	workerRestartMax     = 10
	workerRestartDefault = time.Second
)

// EnvVar is the environment kill switch.
const EnvVar = "TRADE_ALERTS"

// EnvEnabled reports whether trade alerts are on in the environment. Unset (the
// default) = on; "off", "0", "false" or "no" (any case) = off.
func EnvEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(EnvVar))) {
	case "off", "0", "false", "no":
		return false
	}
	return true
}

// Sender delivers one text. nil = delivered; ownerpush.ErrNotBound = nowhere to
// send (skipped, not retried); anything else = failed (retried).
type Sender func(text string) error

// Config builds a Notifier. Zero values take the defaults.
type Config struct {
	Store        *store.Store
	Send         Sender
	QueueCap     int
	PerHour      int
	SendTimeout  time.Duration
	ComposeDelay time.Duration
	// MinSendGap spaces consecutive trade sends (wall clock). 0 =
	// MinSendGapDefault; negative = no spacing (tests).
	MinSendGap time.Duration
	Now        func() time.Time
	// Enabled overrides the friend-instance refusal (tests). nil = production.
	Enabled func() bool

	// tests only (same package): drainHook runs at the top of every drain
	// pass; restartPause replaces workerRestartDefault.
	drainHook    func()
	restartPause time.Duration
}

// Stats are the trade channel's counters. Counters record, never infer.
type Stats struct {
	Enqueued         int   `json:"enqueued"`
	Sent             int   `json:"sent"`
	Failed           int   `json:"failed"`
	Retried          int   `json:"retried"`
	GaveUp           int   `json:"gave_up"`
	DroppedQueueFull int   `json:"dropped_queue_full"`
	DroppedBudget    int   `json:"dropped_budget"`
	DroppedRetryFull int   `json:"dropped_retry_full"`
	SkippedTraderOff int   `json:"skipped_trader_off"`
	SkippedEnvOff    int   `json:"skipped_env_off"`
	SkippedUnbound   int   `json:"skipped_unbound"`
	ComposeErrors    int   `json:"compose_errors"`
	EnqueuePanics    int64 `json:"enqueue_panics"`
	WorkerRestarts   int   `json:"worker_restarts"`
	WorkerStopped    bool  `json:"worker_stopped"`
	Queued           int   `json:"queued"`
	RetryHeld        int   `json:"retry_held"`
	LastSentUnix     int64 `json:"last_sent_unix,omitempty"`
	LastFailUnix     int64 `json:"last_failed_unix,omitempty"`
}

type queued struct {
	ev      store.PositionEvent
	readyAt time.Time
}

type retryMsg struct {
	text      string
	attempts  int
	notBefore time.Time
}

// Notifier is one trade-alert channel. Production builds one (Wire); tests
// build their own with New.
type Notifier struct {
	mu        sync.Mutex
	cfg       Config
	q         []queued
	retry     []retryMsg
	sentAt    []time.Time
	stats     Stats
	busy      bool
	drains    uint64            // completed drain passes (Flush waits for a fresh one)
	dropLog   time.Time         // last queue-full WARN (coalesced: one line per minute)
	dropSince int               // drops since that WARN
	lastQty   map[int64]float64 // last open size seen per position (for "+N" on a cumulative add)
	lastSend  time.Time         // wall time the previous send returned (MinSendGap)
	enqPanics atomic.Int64      // Enqueue panics (atomic: counted with no lock in the recover)
	wake      chan struct{}
	stop      chan struct{}
	done      chan struct{} // closed when the worker goroutine returns
	once      sync.Once
}

// New builds a notifier and starts its worker. A nil Send makes a permanent
// no-op (every event is dropped at Enqueue).
func New(cfg Config) *Notifier {
	if cfg.QueueCap <= 0 {
		cfg.QueueCap = QueueCapDefault
	}
	if cfg.PerHour <= 0 {
		cfg.PerHour = PerHourDefault
	}
	if cfg.SendTimeout <= 0 {
		cfg.SendTimeout = SendTimeoutDefault
	}
	if cfg.ComposeDelay < 0 { // 0 = compose at once (tests); production passes ComposeDelayDefault
		cfg.ComposeDelay = 0
	}
	if cfg.MinSendGap == 0 {
		cfg.MinSendGap = MinSendGapDefault
	} else if cfg.MinSendGap < 0 {
		cfg.MinSendGap = 0
	}
	if cfg.restartPause <= 0 {
		cfg.restartPause = workerRestartDefault
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Enabled == nil {
		cfg.Enabled = func() bool { return !friendmode.Enabled() }
	}
	n := &Notifier{
		cfg:     cfg,
		lastQty: map[int64]float64{},
		wake:    make(chan struct{}, 1),
		stop:    make(chan struct{}),
		done:    make(chan struct{}),
	}
	safe.GoNamed("trade-alerts", n.worker)
	return n
}

// Enqueue is the position-event sink. It never blocks (a mutex-guarded append,
// the lock released by a defer) and never panics into the caller: a panic is
// recovered, counted (EnqueuePanics) and logged, and that one event is lost. A
// full queue drops the OLDEST waiting message, counted and logged.
func (n *Notifier) Enqueue(ev store.PositionEvent) {
	if n == nil || n.cfg.Send == nil {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			n.enqPanics.Add(1) // atomic: never takes the lock on the panic path
			logger.Errorf("📨 trade alert: enqueue panicked on %s pos=%d: %v — that message is lost, the position write stands", ev.Kind, ev.PositionID, r)
		}
	}()
	dropped, logDrop, since, total := n.push(ev, n.composeDelay(ev))
	if logDrop {
		// counted on every drop (stats.dropped_queue_full); the WARN is coalesced
		// to one line a minute so a flood cannot also flood the log.
		logger.Warnf("📨 trade alert: queue full (%d) — dropped %d oldest waiting message(s) to keep the newest (latest: %s pos=%d); total dropped %d", n.cfg.QueueCap, since, dropped.ev.Kind, dropped.ev.PositionID, total)
	}
	select {
	case n.wake <- struct{}{}:
	default:
	}
}

// composeDelay: an OPEN waits for the broker's stop / target; a close or
// partial close waits for its pnl_corrected stamp unless the writer committed
// it in the same transaction (Settled — store.ApplyNT8Exit). An ADD is
// composed at once.
func (n *Notifier) composeDelay(ev store.PositionEvent) time.Duration {
	switch ev.Kind {
	case store.PositionOpened:
		return n.cfg.ComposeDelay
	case store.PositionClosed, store.PositionReduced:
		if ev.Settled {
			return 0
		}
		return n.cfg.ComposeDelay
	}
	return 0
}

// push appends under the lock, released by a defer: a panic in here (the
// clock, an append) can never leave the notifier locked.
func (n *Notifier) push(ev store.PositionEvent, delay time.Duration) (dropped *queued, logDrop bool, since, total int) {
	n.mu.Lock()
	defer n.mu.Unlock()
	readyAt := n.cfg.Now().Add(delay)
	n.stats.Enqueued++
	if len(n.q) >= n.cfg.QueueCap {
		d := n.q[0]
		dropped = &d
		n.q = append(n.q[:0:0], n.q[1:]...)
		n.stats.DroppedQueueFull++
	}
	n.q = append(n.q, queued{ev: ev, readyAt: readyAt})
	if dropped != nil {
		n.dropSince++
		if wall := time.Now(); wall.Sub(n.dropLog) >= time.Minute {
			logDrop, since = true, n.dropSince
			n.dropLog, n.dropSince = wall, 0
		}
	}
	return dropped, logDrop, since, n.stats.DroppedQueueFull
}

// Stats returns a copy of the counters.
func (n *Notifier) Stats() Stats {
	if n == nil {
		return Stats{}
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	st := n.stats
	st.Queued = len(n.q)
	st.RetryHeld = len(n.retry)
	st.EnqueuePanics = n.enqPanics.Load()
	return st
}

// Flush waits (up to timeout) until the queue is empty and the worker idle.
// Tests only; production never waits on a trade message.
func (n *Notifier) Flush(timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	n.mu.Lock()
	gen := n.drains
	n.mu.Unlock()
	for time.Now().Before(deadline) {
		select {
		case n.wake <- struct{}{}:
		default:
		}
		n.mu.Lock()
		idle := len(n.q) == 0 && !n.busy && n.drains > gen
		n.mu.Unlock()
		if idle {
			return true
		}
		time.Sleep(5 * time.Millisecond)
	}
	return false
}

// Close stops the worker and waits (bounded) for it to return, so nothing it
// queued runs after Close: no log line, no store read. Only tests call it; the
// production notifier lives as long as the process.
func (n *Notifier) Close() {
	if n == nil {
		return
	}
	n.once.Do(func() { close(n.stop) })
	select {
	case <-n.done:
	case <-time.After(closeWait):
		logger.Warnf("📨 trade alert: worker did not stop within %s of Close", closeWait)
	}
}

// closeWait bounds Close: a send in flight ends at its own deadline.
const closeWait = 10 * time.Second

// worker runs the drain loop and restarts it after a panic: counted
// (WorkerRestarts), logged ERROR, after restartPause. More than
// workerRestartMax restarts in a rolling hour stops it (WorkerStopped, ERROR):
// a worker that panics on every pass must not spin. Trading never waits on
// any of it (Enqueue does not need the worker).
func (n *Notifier) worker() {
	defer close(n.done)
	var restarts []time.Time
	resumed := false
	for {
		stopped, r := n.runWorker(resumed)
		if stopped {
			return
		}
		resumed = true
		wall := time.Now()
		live := restarts[:0]
		for _, at := range restarts {
			if wall.Sub(at) < time.Hour {
				live = append(live, at)
			}
		}
		restarts = live
		n.mu.Lock()
		n.busy = false // a pass that panicked never cleared it
		if len(restarts) >= workerRestartMax {
			n.stats.WorkerStopped = true
			n.mu.Unlock()
			logger.Errorf("📨 trade alert: worker panicked again (%v) after %d restarts within an hour — STOPPED: no trade message is sent until the bot restarts; trading is unaffected", r, len(restarts))
			return
		}
		restarts = append(restarts, wall)
		n.stats.WorkerRestarts++
		count := n.stats.WorkerRestarts
		n.mu.Unlock()
		logger.Errorf("📨 trade alert: worker panicked: %v — restarting in %s (restart %d, %d in the last hour; stops past %d)", r, n.cfg.restartPause, count, len(restarts), workerRestartMax)
		select {
		case <-n.stop:
			return
		case <-time.After(n.cfg.restartPause):
		}
	}
}

// runWorker is one life of the drain loop: (true, nil) on Close, (false, r)
// on a panic. A restarted life drains at once (the wake that queued the
// pending events was consumed by the life that panicked).
func (n *Notifier) runWorker(drainFirst bool) (stopped bool, rec interface{}) {
	defer func() {
		if r := recover(); r != nil {
			stopped, rec = false, r
		}
	}()
	t := time.NewTicker(tickEvery)
	defer t.Stop()
	if drainFirst {
		n.drain()
	}
	for {
		select {
		case <-n.stop:
			return true, nil
		case <-n.wake:
		case <-t.C:
		}
		n.drain()
	}
}

// drain handles every ready event, then every due retry.
func (n *Notifier) drain() {
	if hook := n.cfg.drainHook; hook != nil {
		hook()
	}
	for {
		select { // stopped: handle nothing more (Close waits for this)
		case <-n.stop:
			return
		default:
		}
		now := n.cfg.Now() // outside the lock: a panicking clock cannot leave it held
		n.mu.Lock()
		if len(n.q) == 0 {
			n.mu.Unlock()
			break
		}
		head := n.q[0]
		if now.Before(head.readyAt) {
			n.mu.Unlock()
			// wait out the compose delay of the head (bounded by the config),
			// then look again; a later event never overtakes an earlier one.
			wait := head.readyAt.Sub(now)
			if wait > n.cfg.ComposeDelay+time.Second {
				wait = n.cfg.ComposeDelay + time.Second
			}
			select {
			case <-n.stop:
				return
			case <-time.After(wait):
			}
			continue
		}
		n.q = n.q[1:]
		n.busy = true
		n.mu.Unlock()
		n.handle(head.ev)
		n.mu.Lock()
		n.busy = false
		n.mu.Unlock()
	}
	n.mu.Lock()
	n.busy = true
	n.mu.Unlock()
	n.retryDue()
	n.mu.Lock()
	n.busy = false
	n.drains++
	n.mu.Unlock()
}

func (n *Notifier) handle(ev store.PositionEvent) {
	defer func() {
		if r := recover(); r != nil {
			n.mu.Lock()
			n.stats.ComposeErrors++
			n.mu.Unlock()
			logger.Errorf("📨 trade alert: composing %s pos=%d panicked: %v — no message, trading unaffected", ev.Kind, ev.PositionID, r)
		}
	}()
	if !EnvEnabled() {
		n.count(func(s *Stats) { s.SkippedEnvOff++ })
		return
	}
	if !n.cfg.Enabled() {
		return
	}
	st := n.cfg.Store
	if st == nil {
		n.count(func(s *Stats) { s.ComposeErrors++ })
		return
	}
	row, err := st.Position().ByID(ev.PositionID)
	if err != nil || row == nil {
		n.count(func(s *Stats) { s.ComposeErrors++ })
		logger.Warnf("📨 trade alert: position %d unreadable for the %s message (%v) — no message", ev.PositionID, ev.Kind, err)
		return
	}
	on, err := st.TradeAlertSettings().Enabled(row.TraderID)
	if err != nil {
		logger.Warnf("📨 trade alert: trader %s switch unreadable (%v) — treated as ON (the default)", shortID(row.TraderID), err)
	}
	prevQty, hadPrev := n.trackQty(ev, row)
	if !on {
		n.count(func(s *Stats) { s.SkippedTraderOff++ })
		return
	}
	text := Compose(st, ev, row, prevQty, hadPrev)
	if strings.TrimSpace(text) == "" {
		n.count(func(s *Stats) { s.ComposeErrors++ })
		return
	}
	n.attempt(retryMsg{text: ownerpush.Scrub(text)})
}

// trackQty remembers the open size per position so a cumulative add (whose
// writer only knows the new size) can still say "+N". It returns the size seen
// before this event.
func (n *Notifier) trackQty(ev store.PositionEvent, row *store.TraderPosition) (float64, bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	prev, ok := n.lastQty[ev.PositionID]
	switch {
	case ev.Kind == store.PositionClosed:
		delete(n.lastQty, ev.PositionID)
	case ev.QtyAfter > 0:
		n.lastQty[ev.PositionID] = ev.QtyAfter
	default:
		n.lastQty[ev.PositionID] = row.Quantity
	}
	if len(n.lastQty) > 4096 { // bounded: a leak of never-closed ids cannot grow forever
		n.lastQty = map[int64]float64{}
	}
	return prev, ok
}

func (n *Notifier) count(f func(*Stats)) {
	n.mu.Lock()
	f(&n.stats)
	n.mu.Unlock()
}

// budgetLocked reports (and takes) a send slot in the rolling hour.
func (n *Notifier) budgetLocked(now time.Time) bool {
	live := n.sentAt[:0]
	for _, at := range n.sentAt {
		if now.Sub(at) < time.Hour {
			live = append(live, at)
		}
	}
	n.sentAt = live
	if len(n.sentAt) >= n.cfg.PerHour {
		return false
	}
	n.sentAt = append(n.sentAt, now)
	return true
}

// attempt sends one message (first try or retry) under the budget and a
// deadline, and files a failure for a backed-off retry.
func (n *Notifier) attempt(m retryMsg) {
	now := n.cfg.Now()
	n.mu.Lock()
	if !n.budgetLocked(now) {
		n.stats.DroppedBudget++
		n.mu.Unlock()
		logger.Warnf("📨 trade alert: hourly budget (%d) spent — message dropped: %s", n.cfg.PerHour, firstLine(m.text))
		return
	}
	last := n.lastSend
	n.mu.Unlock()
	if !n.spaceAfter(last) {
		return // Close while spacing
	}
	err := n.sendWithDeadline(m.text)
	end := n.cfg.Now()
	n.mu.Lock()
	defer n.mu.Unlock()
	n.lastSend = time.Now()
	switch {
	case err == nil:
		n.stats.Sent++
		n.stats.LastSentUnix = end.Unix()
		logger.Infof("📨 trade alert: SENT (attempt %d) %s", m.attempts+1, firstLine(m.text))
	case errors.Is(err, ownerpush.ErrNotBound):
		n.stats.SkippedUnbound++
	default:
		n.stats.Failed++
		n.stats.LastFailUnix = end.Unix()
		m.attempts++
		if m.attempts >= maxAttempts {
			n.stats.GaveUp++
			logger.Errorf("📨 trade alert: SEND FAILED %d times — given up: %s (%s)", m.attempts, firstLine(m.text), ownerpush.Scrub(err.Error()))
			return
		}
		m.notBefore = end.Add(backoff(m.attempts))
		if len(n.retry) >= retryCap {
			n.retry = append(n.retry[:0:0], n.retry[1:]...)
			n.stats.DroppedRetryFull++
			logger.Warnf("📨 trade alert: retry list full (%d) — the oldest held message was dropped", retryCap)
		}
		n.retry = append(n.retry, m)
		logger.Warnf("📨 trade alert: SEND FAILED (attempt %d): %s — retry in %s (%s)", m.attempts, firstLine(m.text), backoff(m.attempts), ownerpush.Scrub(err.Error()))
	}
}

// spaceAfter waits (on the trade worker only) until MinSendGap has passed
// since the previous trade send returned; false = the notifier was closed.
func (n *Notifier) spaceAfter(last time.Time) bool {
	if n.cfg.MinSendGap <= 0 || last.IsZero() {
		return true
	}
	wait := n.cfg.MinSendGap - time.Since(last)
	if wait <= 0 {
		return true
	}
	select {
	case <-n.stop:
		return false
	case <-time.After(wait):
		return true
	}
}

func backoff(failures int) time.Duration {
	d := retryBackoffBase
	for i := 1; i < failures && d < retryBackoffMax; i++ {
		d *= 2
	}
	if d > retryBackoffMax {
		d = retryBackoffMax
	}
	return d
}

func (n *Notifier) retryDue() {
	now := n.cfg.Now()
	n.mu.Lock()
	var due, keep []retryMsg
	for _, m := range n.retry {
		if now.Before(m.notBefore) {
			keep = append(keep, m)
			continue
		}
		due = append(due, m)
	}
	n.retry = keep
	n.stats.Retried += len(due)
	n.mu.Unlock()
	for _, m := range due {
		n.attempt(m)
	}
}

// sendWithDeadline runs the sender on its own goroutine; a panic is a failure,
// a sender that outlives the deadline is abandoned (a duplicate is the cheaper
// error than a wedged worker).
func (n *Notifier) sendWithDeadline(text string) error {
	res := make(chan error, 1)
	safe.GoNamed("trade-alert-send", func() {
		defer func() {
			if r := recover(); r != nil {
				res <- fmt.Errorf("sender panicked: %v", r)
			}
		}()
		res <- n.cfg.Send(text)
	})
	t := time.NewTimer(n.cfg.SendTimeout)
	defer t.Stop()
	select {
	case err := <-res:
		return err
	case <-t.C:
		return fmt.Errorf("send exceeded its %s deadline", n.cfg.SendTimeout)
	}
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

// ── process default (main.go) ────────────────────────────────────────────

var (
	defMu sync.RWMutex
	def   *Notifier
)

// Wire builds the production notifier around send and installs it as the
// position-event sink of st. Idempotent (the first call wins). main.go calls
// it only on the owner's box.
func Wire(st *store.Store, send Sender) *Notifier {
	defMu.Lock()
	defer defMu.Unlock()
	if def != nil || st == nil || send == nil {
		return def
	}
	def = New(Config{Store: st, Send: send, ComposeDelay: ComposeDelayDefault})
	st.Position().SetEventSink(def.Enqueue)
	return def
}

// StatsSnapshot is the process default's counters; ok=false when none runs
// (a friend instance, never wired) — absent, never a fabricated 0.
func StatsSnapshot() (Stats, bool) {
	defMu.RLock()
	n := def
	defMu.RUnlock()
	if n == nil {
		return Stats{}, false
	}
	return n.Stats(), true
}

// BootLine renders the boot line FROM the running state: the env switch, the
// budget numbers, and each trader's switch (READ from the store; a trader the
// table has no row for is ON by default and says so).
func BootLine(st *store.Store) string {
	state := "on"
	if !EnvEnabled() {
		state = "off (" + EnvVar + "=" + os.Getenv(EnvVar) + ")"
	}
	line := fmt.Sprintf("trade_alerts=%s · position opened / added / partly closed / closed -> the owner's bound Telegram chat, one message per fill change, own budget <=%d/hour and own queue (%d, full = drop oldest) separate from the ops alerts (same chat; trade sends spaced >=%s) · failed sends retried %d times with backoff · worker restarts after a panic (<=%d/hour) · per-trader switch in the Telegram dialog", state, PerHourDefault, QueueCapDefault, MinSendGapDefault, maxAttempts-1, workerRestartMax)
	if st == nil {
		return line + " · traders: n/a (no store)"
	}
	traders, err := st.Trader().ListAll()
	if err != nil {
		return line + " · traders: n/a (" + err.Error() + ")"
	}
	parts := make([]string, 0, len(traders))
	for _, t := range traders {
		on, err := st.TradeAlertSettings().Enabled(t.ID)
		name := strings.TrimSpace(t.Name)
		if name == "" {
			name = shortID(t.ID)
		}
		switch {
		case err != nil:
			parts = append(parts, name+"=n/a")
		case on:
			parts = append(parts, name+"=on")
		default:
			parts = append(parts, name+"=off")
		}
	}
	if len(parts) == 0 {
		return line + " · traders: none"
	}
	return line + " · traders: " + strings.Join(parts, ", ")
}
