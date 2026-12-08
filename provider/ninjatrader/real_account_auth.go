package ninjatrader

// Real NT8 account per trader (owner order 2026-11-29). The Go server tells the
// AddOn which ONE non-SIM account the owner confirmed, for which trader, whether
// new entries are allowed and the hard contract ceiling. The AddOn acks the set
// it now holds; Go sends no real entry until that ack is in for the CURRENT seq
// on the CURRENT connection.
//
//	Go → AddOn  real_account_auth     {seq, accounts:[{account, trader_id, entries, max_qty}]}
//	AddOn → Go  real_account_auth_ack {seq, accounts:[name,...]}
//
// The FULL set is sent each time and REPLACES the AddOn's set; an EMPTY list is
// legal and revokes every entry right (unlike account_register). It is sent on
// every connect and reconnect (sendPostAccept, right after the allow-list) and
// on every change. An AddOn restart starts EMPTY, so it is SIM-only until Go
// re-sends — fail closed.
//
// The seq (review P2-1, 2026-11-29) is seeded PER PROCESS from the clock
// (UnixNano at NewTCPServer) and only ever increments, so it is never 0 — the
// first frame on a connect with nothing confirmed is a VALID empty set — and a
// restarted bot's seq is above the previous process's. The AddOn refuses an
// older seq only on the SAME connection: each new TCP connection resets its
// seq floor (VLRealAccountAuth.ResetSeqFloor) and keeps its map, so retained
// exit rights survive and a restarted bot's set (incl. a Stop) is accepted
// even if the clock stepped back.
//
// There is no "allow exits" flag: a listed account may always be exited. The
// AddOn also keeps exit rights for an account dropped from the list while that
// account still holds a position or working orders (exits are never revoked).
//
// Compatibility: an OLDER AddOn has no handler and logs "unknown frame type"
// (VLTraderTCPClient.cs dispatch else-branch) — it stays SIM-only. An OLDER Go
// never sends the frame, so a NEW AddOn's set stays empty — SIM-only.

import (
	"fmt"
	"net"
	"sort"
	"strings"
	"time"
)

const (
	FrameRealAccountAuth    FrameType = "real_account_auth"
	FrameRealAccountAuthAck FrameType = "real_account_auth_ack"
)

// MinAddonBuildRealAccount is the first AddOn build that understands
// real_account_auth, acks it, and holds the second wall (stop present, qty ≤
// max_qty, account flat). Below it no real entry is sent. The ISO date advances.
// 2026-11-29-s (review round 2): the round-1 build -r lacks the per-connection
// seq-floor reset, the resting-entry cancel and the qty-reduce-only stop, so
// it does not count.
// 2026-11-29-t (final review P2-2/P3-2): -s cannot withdraw a real resting
// entry after an NT8/AddOn restart (its cancel walked only workingEntries) and
// its second wall did not refuse while a working entry rested, so it does not
// count either.
// 2026-12-05-a (fix/nt8-autostart-1205): the connected gate (no bars request
// until NT8's data connection is Connected) — every -t real-account behaviour
// unchanged; the minimum follows the build so the box runs ONE AddOn.
// 2026-12-05-b (review round 2): the gate keys on the serving data connection
// held Connected 30 s — real-account behaviour unchanged; the minimum follows.
// 2026-12-07-a (fix/contract-roll-1207): contract roll — entries refused unless
// the frame's contract, NT8's front month and the bars agree; exits/stops on the
// HELD contract (a real account's December position is closed on December after
// NT8 rolls). The minimum follows: a real account never runs an AddOn that would
// flatten the wrong month.
// 2026-12-08-a (release/audit-fix-1207 round 3): a failed positions read
// refuses a close/stop instead of acting on the front month; modify_bracket acts
// on a restored leg's own orders after a restart; the roll watchdog ignores the
// date-rule fallback. The minimum follows (one AddOn on the box).
// 2026-12-08-b (round 4): a reconnect never moves the bars on the date-rule
// fallback; restored brackets' accounts are hooked (their fills send a
// receipt); receipts carry the leg's cumulative fills. The minimum follows.
const MinAddonBuildRealAccount = "2026-12-08-b"

// RealAccountAuthEntry is one owner-confirmed real account.
type RealAccountAuthEntry struct {
	Account  string `json:"account"`
	TraderID string `json:"trader_id"`
	// Entries: new entries allowed (state confirmed AND VL_REAL_ACCOUNTS=on).
	// false = exits only.
	Entries bool `json:"entries"`
	// MaxQty: the AddOn refuses a real entry above this many contracts.
	MaxQty int `json:"max_qty"`
}

// RealAccountAuthPayload is the Go → AddOn frame.
type RealAccountAuthPayload struct {
	Seq      uint64                 `json:"seq"`
	Accounts []RealAccountAuthEntry `json:"accounts"`
}

// RealAccountAuthAckPayload is the AddOn → Go ack of the set it now holds.
type RealAccountAuthAckPayload struct {
	Seq      uint64   `json:"seq"`
	Accounts []string `json:"accounts"`
}

// realAuthState is the server's copy of the set. Lock order: never take connMu
// while holding mu (closeConnLocked takes mu under connMu).
type realAuthState struct {
	byTrader map[string]RealAccountAuthEntry
	seq      uint64 // seeded per process (realAuthSeqSeed), never 0
	ackedSeq uint64 // 0 = not acked on the current connection
}

// realAuthSeqSeed is the per-process starting seq: the wall clock in
// nanoseconds (≈1.8e18 in 2026 — inside the AddOn's long and JSON's exact
// integer range on the C# side, which parses whole numbers as long). Never 0.
func realAuthSeqSeed() uint64 {
	n := time.Now().UnixNano()
	if n <= 0 {
		return 1
	}
	return uint64(n)
}

// SetRealAccountAuthFor sets (entry != nil) or removes (nil) the trader's real
// account, then sends the full set to a connected AddOn. v1 allows ONE real
// account in the whole bot: a second account, or a second trader on the same
// account, is refused and nothing changes. The real account is also declared
// in the session allow-list (account_register), which the AddOn checks beside
// this set, never instead of it.
func (s *TCPServer) SetRealAccountAuthFor(traderID string, entry *RealAccountAuthEntry) error {
	tid := strings.TrimSpace(traderID)
	if tid == "" {
		return fmt.Errorf("real_account_auth: trader id required")
	}
	var e RealAccountAuthEntry
	if entry != nil {
		e = *entry
		e.Account = strings.TrimSpace(e.Account)
		e.TraderID = tid
		if e.Account == "" {
			return fmt.Errorf("real_account_auth: account name required")
		}
		if e.MaxQty < 0 {
			e.MaxQty = 0
		}
	}
	s.realAuthMu.Lock()
	if s.realAuth.byTrader == nil {
		s.realAuth.byTrader = make(map[string]RealAccountAuthEntry)
	}
	if s.realAuth.seq == 0 { // a zero-value server (tests): seed once
		s.realAuth.seq = realAuthSeqSeed()
	}
	if entry != nil {
		for other, oe := range s.realAuth.byTrader {
			if other != tid {
				s.realAuthMu.Unlock()
				return fmt.Errorf("real_account_auth: trader %s already holds real account %s — one real account in the whole bot (v1)", other, oe.Account)
			}
		}
		s.realAuth.byTrader[tid] = e
	} else {
		if _, ok := s.realAuth.byTrader[tid]; !ok {
			s.realAuthMu.Unlock()
			return nil // nothing held — no frame needed
		}
		delete(s.realAuth.byTrader, tid) // in-memory map entry only (no file, no row)
	}
	s.realAuth.seq++
	s.realAuth.ackedSeq = 0
	s.realAuthMu.Unlock()

	if entry != nil {
		s.RegisterBoundAccount(e.Account)
	}
	s.connMu.Lock()
	c := s.conn
	s.connMu.Unlock()
	if c != nil {
		s.sendRealAccountAuth(c)
	}
	return nil
}

// realAuthSnapshot returns the seq and the sorted full set.
func (s *TCPServer) realAuthSnapshot() (uint64, []RealAccountAuthEntry) {
	s.realAuthMu.Lock()
	defer s.realAuthMu.Unlock()
	if s.realAuth.seq == 0 { // a zero-value server (tests): never send seq 0
		s.realAuth.seq = realAuthSeqSeed()
	}
	out := make([]RealAccountAuthEntry, 0, len(s.realAuth.byTrader))
	for _, e := range s.realAuth.byTrader {
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Account < out[j].Account })
	return s.realAuth.seq, out
}

// RealAccountAuthSnapshot is the current set (for the boot line / API).
func (s *TCPServer) RealAccountAuthSnapshot() []RealAccountAuthEntry {
	_, out := s.realAuthSnapshot()
	return out
}

// RealAccountAuthFor returns the entry for an account name (exact match).
func (s *TCPServer) RealAccountAuthFor(account string) (RealAccountAuthEntry, bool) {
	if s == nil || account == "" {
		return RealAccountAuthEntry{}, false
	}
	s.realAuthMu.Lock()
	defer s.realAuthMu.Unlock()
	for _, e := range s.realAuth.byTrader {
		if e.Account == account {
			return e, true
		}
	}
	return RealAccountAuthEntry{}, false
}

// RealAccountAuthAcked reports that the AddOn on the CURRENT connection acked
// the CURRENT set. A change or a disconnect retires it.
func (s *TCPServer) RealAccountAuthAcked() bool {
	if s == nil {
		return false
	}
	s.realAuthMu.Lock()
	defer s.realAuthMu.Unlock()
	return s.realAuth.seq > 0 && s.realAuth.ackedSeq == s.realAuth.seq
}

// sendRealAccountAuth writes the full set (possibly empty) to c.
func (s *TCPServer) sendRealAccountAuth(c net.Conn) {
	seq, accts := s.realAuthSnapshot()
	s.writeMu.Lock()
	_ = c.SetWriteDeadline(time.Now().Add(5 * time.Second))
	err := WriteFrame(c, FrameRealAccountAuth, RealAccountAuthPayload{Seq: seq, Accounts: accts})
	s.writeMu.Unlock()
	if err != nil {
		s.logger.Warn("tcp_server: send real_account_auth", "err", err)
		return
	}
	names := make([]string, 0, len(accts))
	for _, a := range accts {
		names = append(names, fmt.Sprintf("%s->%s entries=%v max_qty=%d", a.TraderID, a.Account, a.Entries, a.MaxQty))
	}
	s.logger.Info("tcp_server: sent real_account_auth", "seq", seq, "accounts", names)
}

// recordRealAuthAck records an ack from connection c. It counts only when c is
// the published connection, the seq is the current one, and the acked names
// equal the current set exactly. connMu is held ACROSS the check and the write
// (review P3-4): a disconnect (closeConnLocked, which retires the ack under
// connMu) can no longer slip between "c is current" and "ack recorded", so an
// ack from a previous connection can never stand for the next one. Lock order
// connMu → realAuthMu, the same as closeConnLocked.
func (s *TCPServer) recordRealAuthAck(c net.Conn, p RealAccountAuthAckPayload) bool {
	s.connMu.Lock()
	defer s.connMu.Unlock()
	if c == nil || s.conn != c {
		return false
	}
	s.realAuthMu.Lock()
	defer s.realAuthMu.Unlock()
	if p.Seq == 0 || p.Seq != s.realAuth.seq {
		return false
	}
	want := make([]string, 0, len(s.realAuth.byTrader))
	for _, e := range s.realAuth.byTrader {
		want = append(want, e.Account)
	}
	got := append([]string(nil), p.Accounts...)
	sort.Strings(want)
	sort.Strings(got)
	if strings.Join(want, "\x00") != strings.Join(got, "\x00") {
		return false
	}
	s.realAuth.ackedSeq = p.Seq
	return true
}

// retireRealAuthAckLocked: called from closeConnLocked (connMu held). The next
// connection's AddOn starts with an empty set and must ack again.
func (s *TCPServer) retireRealAuthAckLocked() {
	s.realAuthMu.Lock()
	s.realAuth.ackedSeq = 0
	s.realAuthMu.Unlock()
}

// MarkRealAccountAuthAckedForTest marks the current set as acked without a
// wire frame. Tests only; production is fed by real_account_auth_ack.
func (s *TCPServer) MarkRealAccountAuthAckedForTest() {
	s.realAuthMu.Lock()
	s.realAuth.ackedSeq = s.realAuth.seq
	s.realAuthMu.Unlock()
}

// SetFarSideBuildForTest sets the far-side build proof without a hello.
// Tests only; production is fed by hello / heartbeat / order_snapshot.
func (s *TCPServer) SetFarSideBuildForTest(id string) { s.farSideBuild.Store(id) }
