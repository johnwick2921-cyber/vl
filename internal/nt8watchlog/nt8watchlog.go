// Package nt8watchlog is the ONE-WAY channel from the updater worker (which can
// see and start NinjaTrader on Windows) to the bot (which owns the owner's
// Telegram push): fix/nt8-autostart-1205, owner order 2026-12-05 "why it has to
// keep nt8 on".
//
// The worker APPENDS one JSON line per event to
// <data>/updater/nt8-watchdog.jsonl; the bot reads new lines and pushes each
// one through internal/ownerpush under the key "<kind>|<id>" (ownerpush dedupes
// per key, and its seen keys survive a restart, so re-reading the file is
// harmless). Nothing is ever deleted or rewritten here: the file only grows,
// and a reader skips events older than MaxAge (stale news is not pushed).
//
// Why a file and not a call: the worker is a separate systemd --user process
// that must keep working while the bot is down or restarting (the 2026-12-05
// Update), and the worker has no Telegram credentials (by design — it reads the
// bot's loopback views only). The bot already pushes every other ops alert.
package nt8watchlog

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"vl/safe"
)

// The event kinds. Each is an owner-push kind (the text before "|" in the key);
// the P0 ones are listed in internal/ownerpush p0KindPrefixes.
const (
	// KindStarted: NT8 was not running and the updater started it.
	KindStarted = "nt8-started"
	// KindStartFailed: the updater could not start NT8 (gave up after its tries).
	KindStartFailed = "nt8-start-failed"
	// KindNotConnected: NT8 runs but its data connection is not Connected.
	KindNotConnected = "nt8-not-connected"
	// KindRecovered: a recovery_needed Update cleared itself.
	KindRecovered = "nt8-recovered"
	// KindRecoverLockPending (round 2, P3-5): a self-clear released the job's
	// hold but its main-tree lock release failed; the worker retries the lock
	// release every tick and records KindRecovered once it succeeds. This line
	// is the durable record of that half-done step (a worker restart reads it).
	KindRecoverLockPending = "nt8-recover-lock-pending"
)

// BotLinkDownKind is the bot's own NT8-link-down P0 kind (trader
// alertKindNT8LinkDown, pinned equal by trader's parity test), whose episode id
// is LinkDownEpisodeID(spell start).
const BotLinkDownKind = "nt8-link-down"

// LinkDownEpisodeID is the episode id of a link-down spell that started at t —
// the bot's nt8-link-down key tail ("linkdown:<unix>") and the id the worker's
// AddOn-link-down nt8-not-connected event carries for the SAME outage.
func LinkDownEpisodeID(t time.Time) string { return fmt.Sprintf("linkdown:%d", t.Unix()) }

// SupersededBy (round 2, P3-4: one P0 per outage) names the bot key that
// already covers an event key, or "": the worker's "NT8 open but the AddOn link
// is down" alert for a link-down spell the bot's nt8-link-down P0 already
// reported is the same outage told twice. The pump skips it when that key was
// spoken (ownerpush.Spoken).
func SupersededBy(key string) string {
	prefix := KindNotConnected + "|linkdown:"
	if !strings.HasPrefix(key, prefix) {
		return ""
	}
	return BotLinkDownKind + "|" + strings.TrimPrefix(key, KindNotConnected+"|")
}

// SuppressSuperseded wraps an owner push: a key SupersededBy a key spoken
// already is not pushed (logged instead) and reads as not accepted.
func SuppressSuperseded(push func(key, text string) bool, spoken func(key string) bool, logf func(string, ...any)) func(key, text string) bool {
	return func(key, text string) bool {
		if sup := SupersededBy(key); sup != "" && spoken != nil && spoken(sup) {
			if logf != nil {
				logf("nt8 watchdog pushes: %s not pushed — the bot's %s already told the owner about this outage (one P0 per outage)", key, sup)
			}
			return false
		}
		return push(key, text)
	}
}

// MaxAge is how old an event may be and still be pushed.
const MaxAge = 30 * time.Minute

// maxLineBytes bounds one line (a corrupt or hostile file cannot make the
// reader allocate without bound).
const maxLineBytes = 4096

// Event is one line of the ledger.
type Event struct {
	ID   string    `json:"id"`   // unique per event (the dedupe key's tail)
	Kind string    `json:"kind"` // one of the Kind* constants
	At   time.Time `json:"at"`   // when it happened (UTC)
	Text string    `json:"text"` // the owner-facing message, ready to push
}

// FileName is the ledger's name under <data>/updater.
const FileName = "nt8-watchdog.jsonl"

// Path is the ledger's path for a data dir.
func Path(dataDir string) string { return filepath.Join(dataDir, "updater", FileName) }

// Key is the owner-push key for an event.
func (e Event) Key() string { return e.Kind + "|" + e.ID }

// Append writes one event as one line (O_APPEND: never rewrites what is there).
func Append(path string, e Event) error {
	if e.ID == "" || e.Kind == "" || strings.TrimSpace(e.Text) == "" || e.At.IsZero() {
		return errors.New("nt8watchlog: an event needs an id, a kind, a time and a text")
	}
	if strings.ContainsAny(e.ID, "|\n") || strings.ContainsAny(e.Kind, "|\n") {
		return errors.New("nt8watchlog: id and kind must not contain '|' or a newline")
	}
	e.At = e.At.UTC()
	b, err := json.Marshal(e)
	if err != nil {
		return err
	}
	if len(b) >= maxLineBytes {
		return fmt.Errorf("nt8watchlog: event is %d bytes (max %d)", len(b), maxLineBytes-1)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(append(b, '\n')); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// ReadFrom returns the complete events after byte offset off and the offset
// to pass next time. A missing file is no events (off unchanged). A partial
// last line (a write in flight) is left for the next read. A line that does
// not parse is skipped (counted in bad). If the file is SHORTER than off (it
// was replaced), reading restarts at 0.
func ReadFrom(path string, off int64) (events []Event, next int64, bad int, err error) {
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, off, 0, nil
		}
		return nil, off, 0, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, off, 0, err
	}
	if fi.Size() < off {
		off = 0
	}
	if _, err := f.Seek(off, io.SeekStart); err != nil {
		return nil, off, 0, err
	}
	r := bufio.NewReaderSize(f, maxLineBytes)
	next = off
	for {
		line, rerr := r.ReadSlice('\n')
		if rerr == bufio.ErrBufferFull {
			// an over-long line: skip to its end, count it bad
			n := int64(len(line))
			for rerr == bufio.ErrBufferFull {
				line, rerr = r.ReadSlice('\n')
				n += int64(len(line))
			}
			if rerr != nil {
				return events, next, bad, nil // the over-long line is still being written
			}
			next += n
			bad++
			continue
		}
		if rerr != nil {
			return events, next, bad, nil // EOF (a partial line stays for next time)
		}
		next += int64(len(line))
		var e Event
		if json.Unmarshal(line, &e) != nil || e.ID == "" || e.Kind == "" || e.Text == "" {
			bad++
			continue
		}
		events = append(events, e)
	}
}

// Fresh reports whether e is young enough to push at now.
func Fresh(e Event, now time.Time) bool {
	return !e.At.IsZero() && now.Sub(e.At) <= MaxAge && !e.At.After(now.Add(5*time.Minute))
}

// PumpOnce reads the events after off, pushes every FRESH one through push
// (key "<kind>|<id>"), and returns the next offset and how many it pushed. A
// stale event is skipped (it was news when it happened; the receipts and the
// worker log keep it).
func PumpOnce(path string, off int64, push func(key, text string) bool, now time.Time) (next int64, pushed int, err error) {
	evs, next, _, err := ReadFrom(path, off)
	if err != nil {
		return off, 0, err
	}
	for _, e := range evs {
		if !Fresh(e, now) {
			continue
		}
		if push(e.Key(), e.Text) {
			pushed++
		}
	}
	return next, pushed, nil
}

// Pump runs PumpOnce every `every` until ctx ends, starting at offset 0 (a bot
// restart re-reads the file: stale events are skipped and ownerpush's persisted
// dedupe drops the ones it already sent). It is the bot's side of the channel.
func Pump(ctx context.Context, path string, push func(key, text string) bool, now func() time.Time, every time.Duration, logf func(string, ...any)) {
	safe.GoNamed("nt8watchlog-pump", func() {
		var off int64
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			next, n, err := PumpOnce(path, off, push, now())
			if err != nil {
				if logf != nil {
					logf("nt8 watchdog pushes: read %s: %v", path, err)
				}
			} else {
				off = next
				if n > 0 && logf != nil {
					logf("nt8 watchdog pushes: %d event(s) pushed to the owner", n)
				}
			}
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	})
}

// Find returns the newest event of kind with id (any age), if any.
func Find(path, kind, id string) (Event, bool) {
	evs, _, _, err := ReadFrom(path, 0)
	if err != nil {
		return Event{}, false
	}
	for i := len(evs) - 1; i >= 0; i-- {
		if evs[i].Kind == kind && evs[i].ID == id {
			return evs[i], true
		}
	}
	return Event{}, false
}

// RecoveredSuffix is what the bot's job view appends to a recovery_needed job's
// recovery_reason once the worker recorded its self-clear (KindRecovered, id
// "job-<job id>"): the job file itself is immutable once finished.
const RecoveredSuffix = " — RECOVERED automatically: "
