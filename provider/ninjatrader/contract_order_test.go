package ninjatrader

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// ── CONTRACT ROLL (AddOn 2026-12-07-a, fix/contract-roll-1207) — server half ──
//
// Every pin drives the PRODUCTION read loop (a real TCP server and a fake AddOn
// writing frames) or the production SendSignal chokepoint.

func waitTrue(t *testing.T, what string, f func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if f() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// The subscribed ACK of a new AddOn and every heartbeat record the ORDER side of
// the contract (front month, the AddOn's bars contract, NT8's next rollover),
// next to the bars side the ACK already recorded.
//
// RED on the base: the ACK's front_month / next_* fields and the heartbeat's
// contracts list were dropped on the floor (no OrderContract existed).
func TestAckAndHeartbeatRecordTheOrderContract(t *testing.T) {
	s := startedServer(t, nil)
	w := dialWire(t, s, HelloPayload{BuildID: MinAddonBuildContractRoll})
	if err := WriteFrame(w.conn, FrameSubscribed, SubscribedPayload{Symbol: "MNQ", ResolvedContract: "MNQ 12-26",
		FrontMonth: "MNQ 12-26", NextContract: "MNQ 03-27", NextRollAtMs: 1797228000000, NextRollDate: "2026-12-14"}); err != nil {
		t.Fatal(err)
	}
	waitTrue(t, "order contract from the ACK", func() bool { _, ok := s.OrderContract("MNQ"); return ok })
	f, _ := s.OrderContract("mnq")
	if f.FrontMonth != "MNQ 12-26" || f.BarsContract != "MNQ 12-26" || f.NextContract != "MNQ 03-27" || f.NextRollDate != "2026-12-14" ||
		f.NextRollAt.UnixMilli() != 1797228000000 || f.Source != "subscribed" || f.ReceivedAt.IsZero() {
		t.Fatalf("ACK fact = %+v", f)
	}
	// NT8 rolls: the heartbeat reports the order side moved, the bars not yet.
	if err := WriteFrame(w.conn, FrameHeartbeat, HeartbeatPayload{BuildID: MinAddonBuildContractRoll, Contracts: []ContractReport{
		{Symbol: "MNQ", FrontMonth: "MNQ 03-27", BarsContract: "MNQ 12-26", NextContract: "MNQ 06-27", NextRollAtMs: 1804572000000, NextRollDate: "2027-03-09"}}}); err != nil {
		t.Fatal(err)
	}
	waitTrue(t, "order contract from the heartbeat", func() bool { f, _ := s.OrderContract("MNQ"); return f.Source == "heartbeat" })
	f, _ = s.OrderContract("MNQ")
	if f.FrontMonth != "MNQ 03-27" || f.BarsContract != "MNQ 12-26" || f.NextContract != "MNQ 06-27" {
		t.Fatalf("heartbeat fact = %+v", f)
	}
	if c, ok := s.CurrentContract("MNQ"); !ok || c.Contract != "MNQ 12-26" {
		t.Fatalf("the bars side stays the ACK's: %+v %v", c, ok)
	}
}

// An older AddOn's ACK names only resolved_contract: the bars side is recorded,
// the order side is NOT invented from it.
func TestOlderAddonAckRecordsNoOrderContract(t *testing.T) {
	s := startedServer(t, nil)
	w := dialWire(t, s, HelloPayload{BuildID: "2026-12-05-b"})
	if err := WriteFrame(w.conn, FrameSubscribed, SubscribedPayload{Symbol: "MNQ", ResolvedContract: "MNQ 12-26"}); err != nil {
		t.Fatal(err)
	}
	waitTrue(t, "bars contract", func() bool { _, ok := s.CurrentContract("MNQ"); return ok })
	if f, ok := s.OrderContract("MNQ"); ok {
		t.Fatalf("an older AddOn's ACK must not fabricate an order contract: %+v", f)
	}
	if err := WriteFrame(w.conn, FrameHeartbeat, HeartbeatPayload{BuildID: "2026-12-05-b"}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	if _, ok := s.OrderContract("MNQ"); ok {
		t.Fatal("a heartbeat with no contracts list must not record one")
	}
}

// Every ENTRY names the bars contract (stamped at the SendSignal chokepoint), and
// before any ACK the frame carries no contract key at all (byte-identical for an
// older AddOn).
//
// RED on the base: SignalPayload had no contract; the AddOn could not refuse a
// March order placed on December prices.
func TestSendSignalNamesTheBarsContract(t *testing.T) {
	s, cli, send, _ := newAttemptedHarness(t)
	read := func() map[string]any {
		t.Helper()
		ch := make(chan map[string]any, 1)
		go func() {
			env, err := ReadFrame(cli)
			if err != nil || env.Type != FrameSignal {
				ch <- nil
				return
			}
			var m map[string]any
			_ = json.Unmarshal(env.Payload, &m)
			ch <- m
		}()
		select {
		case m := <-ch:
			return m
		case <-time.After(3 * time.Second):
			t.Fatal("no signal frame")
			return nil
		}
	}
	ts := func() string { return time.Now().UTC().Format(time.RFC3339Nano) }
	go send(SignalPayload{Symbol: "MNQ", Side: "long", Quantity: 1, SignalID: "pre-ack", Timestamp: ts()})
	m := read()
	if _, has := m["contract"]; has {
		t.Fatalf("before any ACK the entry must carry NO contract key: %v", m)
	}
	s.observeContract("MNQ", "MNQ 12-26", time.Now())
	go send(SignalPayload{Symbol: "MNQ", Side: "long", Quantity: 1, SignalID: "post-ack", Timestamp: ts()})
	m = read()
	if m["contract"] != "MNQ 12-26" {
		t.Fatalf("the entry must name the bars contract, got %v", m["contract"])
	}
	// A roll observed between two entries: the next one names the NEW contract.
	s.observeContract("MNQ", "MNQ 03-27", time.Now())
	go send(SignalPayload{Symbol: "MNQ", Side: "short", Quantity: 1, SignalID: "post-roll", Timestamp: ts()})
	m = read()
	if m["contract"] != "MNQ 03-27" {
		t.Fatalf("after the roll the entry must name MNQ 03-27, got %v", m["contract"])
	}
}

// The exit frames deliberately carry NO contract (the AddOn closes / protects the
// contract the account HOLDS): pinned so a later edit cannot add a second name
// that could disagree with the held position.
func TestExitFramesCarryNoContract(t *testing.T) {
	for _, v := range []any{ClosePositionPayload{Symbol: "MNQ"}, PlaceProtectiveStopPayload{Symbol: "MNQ"}, MoveStopPayload{Symbol: "MNQ"}} {
		b, _ := json.Marshal(v)
		if strings.Contains(string(b), `"contract"`) {
			t.Fatalf("%T must not carry a contract: %s", v, b)
		}
	}
}
