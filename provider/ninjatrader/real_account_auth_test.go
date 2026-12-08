package ninjatrader

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// nextAny returns the next frame (any type) within d.
func (w *wireClient) nextAny(d time.Duration) (Envelope, bool) {
	select {
	case env, ok := <-w.frames:
		return env, ok
	case <-time.After(d):
		return Envelope{}, false
	}
}

func decodeRealAuth(t *testing.T, env Envelope) RealAccountAuthPayload {
	t.Helper()
	var p RealAccountAuthPayload
	if err := json.Unmarshal(env.Payload, &p); err != nil {
		t.Fatalf("real_account_auth payload: %v", err)
	}
	return p
}

// The frame is sent on EVERY connect, right AFTER the account allow-list (so
// the AddOn's session-account check already holds the real account), and again
// on every reconnect: an AddOn restart starts with an empty set (fail closed)
// and only this re-send gives it the owner's confirmation back.
func TestRealAccountAuthSentAfterAllowlistOnEveryConnect(t *testing.T) {
	s := startedServer(t, nil)
	s.RegisterBoundAccount("Sim101")
	if err := s.SetRealAccountAuthFor("t1", &RealAccountAuthEntry{Account: "LTE1", Entries: true, MaxQty: 1}); err != nil {
		t.Fatal(err)
	}
	for round := 1; round <= 2; round++ {
		w := dialWire(t, s, HelloPayload{BuildID: MinAddonBuildRealAccount})
		sawRegister := false
		var auth *RealAccountAuthPayload
		for auth == nil {
			env, ok := w.nextAny(2 * time.Second)
			if !ok {
				t.Fatalf("round %d: real_account_auth never sent on connect", round)
			}
			switch env.Type {
			case FrameAccountRegister:
				var p AccountRegisterPayload
				_ = json.Unmarshal(env.Payload, &p)
				if !strings.Contains(strings.Join(p.Accounts, ","), "LTE1") {
					t.Fatalf("round %d: account_register %v must carry the real account (session check)", round, p.Accounts)
				}
				sawRegister = true
			case FrameRealAccountAuth:
				p := decodeRealAuth(t, env)
				auth = &p
			}
		}
		if !sawRegister {
			t.Fatalf("round %d: real_account_auth arrived BEFORE account_register", round)
		}
		if auth.Seq == 0 || len(auth.Accounts) != 1 {
			t.Fatalf("round %d: payload = %+v", round, *auth)
		}
		e := auth.Accounts[0]
		if e.Account != "LTE1" || e.TraderID != "t1" || !e.Entries || e.MaxQty != 1 {
			t.Fatalf("round %d: entry = %+v", round, e)
		}
		_ = w.conn.Close()
		waitDisconnected(s)
	}
}

func waitDisconnected(s *TCPServer) {
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && s.IsConnected() {
		time.Sleep(2 * time.Millisecond)
	}
}

// The full set replaces the old one; an EMPTY list is legal and revokes all
// (unlike account_register). It is sent at once on a change.
func TestRealAccountAuthChangeSendsFullSetAndEmptyRevokes(t *testing.T) {
	s := startedServer(t, nil)
	w := dialWire(t, s, HelloPayload{BuildID: MinAddonBuildRealAccount})
	if env, ok := w.next(FrameRealAccountAuth, 2*time.Second); !ok {
		t.Fatal("connect must send the (empty) set too")
	} else if p := decodeRealAuth(t, env); len(p.Accounts) != 0 {
		t.Fatalf("nothing confirmed yet, got %+v", p)
	}
	if err := s.SetRealAccountAuthFor("t1", &RealAccountAuthEntry{Account: "LTE1", Entries: true, MaxQty: 1}); err != nil {
		t.Fatal(err)
	}
	env, ok := w.next(FrameRealAccountAuth, 2*time.Second)
	if !ok || len(decodeRealAuth(t, env).Accounts) != 1 {
		t.Fatal("a change must be sent at once")
	}
	if err := s.SetRealAccountAuthFor("t1", nil); err != nil {
		t.Fatal(err)
	}
	env, ok = w.next(FrameRealAccountAuth, 2*time.Second)
	if !ok {
		t.Fatal("a revoke must be sent at once")
	}
	if !bytes.Contains(env.Payload, []byte(`"accounts":[]`)) {
		t.Fatalf("an empty set must be sent as [] (revoke all), got %s", env.Payload)
	}
	if _, ok := s.RealAccountAuthFor("LTE1"); ok {
		t.Fatal("revoked account still authorised in Go")
	}
}

// Only the current connection's ack of the CURRENT seq counts; a disconnect or
// a change retires it.
func TestRealAccountAuthAckOnlyForCurrentSeqAndConnection(t *testing.T) {
	s := startedServer(t, nil)
	if err := s.SetRealAccountAuthFor("t1", &RealAccountAuthEntry{Account: "LTE1", Entries: true, MaxQty: 1}); err != nil {
		t.Fatal(err)
	}
	w := dialWire(t, s, HelloPayload{BuildID: MinAddonBuildRealAccount})
	env, ok := w.next(FrameRealAccountAuth, 2*time.Second)
	if !ok {
		t.Fatal("no auth frame")
	}
	seq := decodeRealAuth(t, env).Seq
	if s.RealAccountAuthAcked() {
		t.Fatal("acked before any ack frame")
	}
	_ = WriteFrame(w.conn, FrameRealAccountAuthAck, RealAccountAuthAckPayload{Seq: seq - 1, Accounts: []string{"LTE1"}})
	time.Sleep(50 * time.Millisecond)
	if s.RealAccountAuthAcked() {
		t.Fatal("an ack of an OLD seq must not count")
	}
	_ = WriteFrame(w.conn, FrameRealAccountAuthAck, RealAccountAuthAckPayload{Seq: seq, Accounts: []string{}})
	time.Sleep(50 * time.Millisecond)
	if s.RealAccountAuthAcked() {
		t.Fatal("an ack whose account list differs must not count")
	}
	_ = WriteFrame(w.conn, FrameRealAccountAuthAck, RealAccountAuthAckPayload{Seq: seq, Accounts: []string{"LTE1"}})
	deadline := time.Now().Add(2 * time.Second)
	for !s.RealAccountAuthAcked() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !s.RealAccountAuthAcked() {
		t.Fatal("the current seq's ack must count")
	}
	_ = s.SetRealAccountAuthFor("t1", &RealAccountAuthEntry{Account: "LTE1", Entries: false, MaxQty: 1})
	if s.RealAccountAuthAcked() {
		t.Fatal("a change must retire the ack until the AddOn acks the new seq")
	}
	_ = WriteFrame(w.conn, FrameRealAccountAuthAck, RealAccountAuthAckPayload{Seq: seq + 1, Accounts: []string{"LTE1"}})
	deadline = time.Now().Add(2 * time.Second)
	for !s.RealAccountAuthAcked() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	_ = w.conn.Close()
	waitDisconnected(s)
	if s.RealAccountAuthAcked() {
		t.Fatal("a disconnect must retire the ack (the next AddOn starts empty)")
	}
}

// v1 holds ONE real account in the whole bot. A second account (another
// trader, or two traders on one account) is refused and nothing changes.
func TestRealAccountAuthOneAccountInTheWholeBot(t *testing.T) {
	s := NewTCPServer(nil)
	if err := s.SetRealAccountAuthFor("t1", &RealAccountAuthEntry{Account: "LTE1", Entries: true, MaxQty: 1}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetRealAccountAuthFor("t2", &RealAccountAuthEntry{Account: "LTE2", Entries: true, MaxQty: 1}); err == nil {
		t.Fatal("a second real account must be refused")
	}
	if err := s.SetRealAccountAuthFor("t2", &RealAccountAuthEntry{Account: "LTE1", Entries: true, MaxQty: 1}); err == nil {
		t.Fatal("a second trader on the same real account must be refused")
	}
	if e, ok := s.RealAccountAuthFor("LTE1"); !ok || e.TraderID != "t1" {
		t.Fatalf("refusal changed the set: %+v ok=%v", e, ok)
	}
	if _, ok := s.RealAccountAuthFor("LTE2"); ok {
		t.Fatal("refused account landed in the set")
	}
	if err := s.SetRealAccountAuthFor("t1", &RealAccountAuthEntry{Account: "", Entries: true}); err == nil {
		t.Fatal("an empty account name must be refused")
	}
}

// Wire shape: the documented field names (vltrader_tcp_PROTOCOL.md).
func TestRealAccountAuthWireShape(t *testing.T) {
	var buf bytes.Buffer
	if err := WriteFrame(&buf, FrameRealAccountAuth, RealAccountAuthPayload{Seq: 7, Accounts: []RealAccountAuthEntry{{Account: "LTE1", TraderID: "t1", Entries: true, MaxQty: 1}}}); err != nil {
		t.Fatal(err)
	}
	env, err := ReadFrame(&buf)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"seq":7,"accounts":[{"account":"LTE1","trader_id":"t1","entries":true,"max_qty":1}]}`
	if string(env.Payload) != want || env.Type != "real_account_auth" {
		t.Fatalf("frame = %s %s, want real_account_auth %s", env.Type, env.Payload, want)
	}
	buf.Reset()
	_ = WriteFrame(&buf, FrameRealAccountAuthAck, RealAccountAuthAckPayload{Seq: 7, Accounts: []string{"LTE1"}})
	env, _ = ReadFrame(&buf)
	if env.Type != "real_account_auth_ack" || string(env.Payload) != `{"seq":7,"accounts":["LTE1"]}` {
		t.Fatalf("ack frame = %s %s", env.Type, env.Payload)
	}
}

// P2-1 (review 2026-11-29): the seq is seeded PER PROCESS from the clock, so a
// RESTARTED bot (NT8 kept running, the AddOn still holds the old process's
// seq floor) never sends a LOWER seq than the process before it — and the
// first frame on connect, with nothing confirmed, is a VALID empty set (seq >
// 0), never seq 0 (which the AddOn's strict TryParse refuses with a WARN on
// every connect).
func TestRealAccountAuthSeqSeededPerProcessNeverZero(t *testing.T) {
	old := startedServer(t, nil)
	if err := old.SetRealAccountAuthFor("t1", &RealAccountAuthEntry{Account: "LTE1", Entries: true, MaxQty: 1}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 50; i++ { // the old process ran a while: many changes
		_ = old.SetRealAccountAuthFor("t1", &RealAccountAuthEntry{Account: "LTE1", Entries: i%2 == 0, MaxQty: 1})
	}
	oldSeq, _ := old.realAuthSnapshot()

	// The restarted bot: a NEW server, nothing confirmed yet.
	s := startedServer(t, nil)
	w := dialWire(t, s, HelloPayload{BuildID: MinAddonBuildRealAccount})
	env, ok := w.next(FrameRealAccountAuth, 2*time.Second)
	if !ok {
		t.Fatal("connect must send the (empty) set")
	}
	p := decodeRealAuth(t, env)
	if p.Seq == 0 {
		t.Fatalf("the empty set on connect carries seq 0 — the AddOn refuses it (TryParse: seq must be > 0): %s", env.Payload)
	}
	if len(p.Accounts) != 0 {
		t.Fatalf("nothing confirmed, got %+v", p)
	}
	if p.Seq <= oldSeq {
		t.Fatalf("a restarted bot's seq %d must be above the previous process's %d (the AddOn ignores an older seq)", p.Seq, oldSeq)
	}
	// Stop real entries from the NEW process (entries=false) goes out with a
	// seq above the old process's too.
	if err := s.SetRealAccountAuthFor("t1", &RealAccountAuthEntry{Account: "LTE1", Entries: false, MaxQty: 1}); err != nil {
		t.Fatal(err)
	}
	env, ok = w.next(FrameRealAccountAuth, 2*time.Second)
	if !ok {
		t.Fatal("the change must be sent")
	}
	if q := decodeRealAuth(t, env); q.Seq <= oldSeq || q.Seq <= p.Seq || q.Accounts[0].Entries {
		t.Fatalf("stop from the new process: %+v (old seq %d)", q, oldSeq)
	}
	// The ack of that seq counts on this connection.
	_ = WriteFrame(w.conn, FrameRealAccountAuthAck, RealAccountAuthAckPayload{Seq: decodeRealAuth(t, env).Seq, Accounts: []string{"LTE1"}})
	deadline := time.Now().Add(2 * time.Second)
	for !s.RealAccountAuthAcked() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !s.RealAccountAuthAcked() {
		t.Fatal("the new process's ack must count")
	}
}

// R4 (review 2026-11-29): an ack that arrives on a PREVIOUS connection never
// counts for the current one, even when it names the current seq and set (the
// seq does not change across a reconnect, so only the connection tells them
// apart).
func TestRealAccountAuthAckFromPreviousConnectionNeverCounts(t *testing.T) {
	s := startedServer(t, nil)
	if err := s.SetRealAccountAuthFor("t1", &RealAccountAuthEntry{Account: "LTE1", Entries: true, MaxQty: 1}); err != nil {
		t.Fatal(err)
	}
	w1 := dialWire(t, s, HelloPayload{BuildID: MinAddonBuildRealAccount})
	env, ok := w1.next(FrameRealAccountAuth, 2*time.Second)
	if !ok {
		t.Fatal("no auth frame on the first connection")
	}
	seq := decodeRealAuth(t, env).Seq
	s.connMu.Lock()
	c1 := s.conn
	s.connMu.Unlock()
	if c1 == nil {
		t.Fatal("fixture: no published connection")
	}
	_ = w1.conn.Close()
	waitDisconnected(s)
	w2 := dialWire(t, s, HelloPayload{BuildID: MinAddonBuildRealAccount})
	if env, ok := w2.next(FrameRealAccountAuth, 2*time.Second); !ok || decodeRealAuth(t, env).Seq != seq {
		t.Fatal("fixture: the reconnect must re-send the same seq")
	}
	if s.recordRealAuthAck(c1, RealAccountAuthAckPayload{Seq: seq, Accounts: []string{"LTE1"}}) {
		t.Fatal("an ack from the PREVIOUS connection was recorded")
	}
	if s.RealAccountAuthAcked() {
		t.Fatal("an ack from the PREVIOUS connection made the current set read acked")
	}
}

// P3-8 (review 2026-11-29): the broker balance frame carries its RECEIPT time,
// so the real-entry policy can refuse a stale one.
func TestAccountBalanceReceiptTimeIsRecorded(t *testing.T) {
	s := NewTCPServer(nil)
	if _, _, ok := s.AccountStateReceivedFor("LTE1"); ok {
		t.Fatal("no frame yet must read absent")
	}
	at := time.Now().Add(-3 * time.Minute)
	s.SeedAccountBalanceForTestAt("LTE1", AccountBalancePayload{Account: "LTE1", RealizedPnL: -5}, at)
	p, got, ok := s.AccountStateReceivedFor("LTE1")
	if !ok || !got.Equal(at) || p.RealizedPnL != -5 {
		t.Fatalf("balance = %+v received %v ok=%v, want received %v", p, got, ok, at)
	}
}
