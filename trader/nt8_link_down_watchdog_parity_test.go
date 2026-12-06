package trader

import (
	"testing"

	"vl/internal/nt8watchlog"
	"vl/internal/ownerpush"
)

// fix/nt8-autostart-1205 round 2 (P3-4) — PARITY AT THE PRODUCTION CALL SITES.
// The bot's nt8-link-down P0 (checkFeedDown -> emitAlert -> maybeOwnerPush) and
// the updater worker's "NT8 open but the AddOn link is down" alert must name the
// SAME outage with the SAME key, so the bot's pump (nt8watchlog.SuppressSuperseded
// over ownerpush.Spoken) pushes it once: the worker builds its event id from
// /api/health link_down_since (HealthLinkDownSince), the bot from ntLinkStateFn.
// Mutant "the bot keys its episode differently" or "health reports another
// instant" → RED.
func TestLinkDownKeyIsTheWorkersSupersededKey(t *testing.T) {
	now := ctTimeAt(t, "2026-12-24", "17:16")
	_, flush := installPushAt(t, &now)
	at, _ := feedTrader(t)
	at.startTime = ctTimeAt(t, "2026-12-24", "17:05")
	withProvider(t, nil)
	withLinkState(t, false, at.startTime)

	at.checkFeedDown(now)
	flush()

	since, ok := at.HealthLinkDownSince()
	if !ok || !since.Equal(at.startTime) {
		t.Fatalf("health link_down_since = %v (ok %v), want the spell start %v", since, ok, at.startTime)
	}
	workerKey := nt8watchlog.KindNotConnected + "|" + nt8watchlog.LinkDownEpisodeID(since)
	sup := nt8watchlog.SupersededBy(workerKey)
	if sup == "" || !ownerpush.Spoken(sup) {
		t.Fatalf("the bot's nt8-link-down push is not the key the worker's event is superseded by (%q spoken=%v)", sup, ownerpush.Spoken(sup))
	}
	if alertKindNT8LinkDown != nt8watchlog.BotLinkDownKind {
		t.Fatalf("kind %q vs %q", alertKindNT8LinkDown, nt8watchlog.BotLinkDownKind)
	}
	// link up: no spell to report
	withLinkState(t, true, at.startTime)
	if _, ok := at.HealthLinkDownSince(); ok {
		t.Fatal("link up: health must not report a link_down_since")
	}
}
