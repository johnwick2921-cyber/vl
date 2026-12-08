using System;
using System.Collections.Generic;
using System.Linq;
using NinjaTrader.Data;
using NinjaTrader.NinjaScript.AddOns;

class Program
{
    static int failures = 0;
    static long fakeNow = 1_700_000_000_000L; // deterministic clock
    static void Check(bool cond, string name)
    {
        Console.WriteLine((cond ? "PASS " : "FAIL ") + name);
        if (!cond) failures++;
    }
    static void Advance(long ms) { fakeNow += ms; }
    static Bars MakeBars(params long[] times)
    {
        var b = new Bars();
        foreach (var t in times) b.Add(t, 100, 110, 90, 105, 1000);
        return b;
    }
    static VLBarsSubscriptionManager NewManager(List<(string, Dictionary<string, object>)> frames)
    {
        return new VLBarsSubscriptionManager((t, p) => frames.Add((t, p)), s => { }, s => { });
    }
    static void Subscribe(VLBarsSubscriptionManager m, string tf = "1m")
    {
        m.HandleBarsSubscribe(new Dictionary<string, object>
        {
            { "symbol", "MNQ" },
            { "timeframes", new List<object> { tf } },
            { "bars_back", 500 }
        });
    }

    static void SetFeeds(params (string name, NinjaTrader.Cbi.ConnectionStatus st)[] feeds)
    {
        NinjaTrader.Cbi.Connection.Connections.Clear();
        foreach (var f in feeds)
            NinjaTrader.Cbi.Connection.Connections.Add(new NinjaTrader.Cbi.Connection
            {
                Options = new NinjaTrader.Cbi.ConnectOptions { Name = f.name }, PriceStatus = f.st
            });
    }
    static NinjaTrader.Cbi.Connection Feed(string name)
    {
        return NinjaTrader.Cbi.Connection.Connections.First(c => c.Options.Name == name);
    }
    // A status transition as NT8 raises it: the list changes, then the event.
    static void Status(VLBarsSubscriptionManager m, string name, NinjaTrader.Cbi.ConnectionStatus st)
    {
        var c = Feed(name);
        var prev = c.PriceStatus;
        c.PriceStatus = st;
        m.OnDataConnectionStatusChanged(name, st.ToString(), prev.ToString());
    }
    static void ResetNT8()
    {
        SetFeeds(("lucid", NinjaTrader.Cbi.ConnectionStatus.Connected));
        TradingHours.Current = new TradingHours();
        TradingHours.ThrowOnGet = false;
        NinjaTrader.Cbi.Instrument.ServingForTest = null;
    }
    static void SubscribeTfs(VLBarsSubscriptionManager m, string sym, int barsBack, params string[] tfs)
    {
        var l = new List<object>();
        foreach (var t in tfs) l.Add(t);
        m.HandleBarsSubscribe(new Dictionary<string, object> { { "symbol", sym }, { "timeframes", l }, { "bars_back", barsBack } });
    }
    static string W(long held, string st = "Connected", int sessions = 1)
    {
        long r;
        return VLBarsRequestGate.WaitingFor(new List<VLGateConnection> { new VLGateConnection("lucid", st, held) }, null, sessions, VLBarsRequestGate.ConnectedStableMs, out r);
    }

    static void GatePins()
    {
        // The gate pins run on the PRODUCTION stability window (the S-pins above
        // predate it and ran with 0).
        VLBarsSubscriptionManager.StableMsOverrideForTest = -1;
        var C = NinjaTrader.Cbi.ConnectionStatus.Connected;
        var CING = NinjaTrader.Cbi.ConnectionStatus.Connecting;
        var LOST = NinjaTrader.Cbi.ConnectionStatus.ConnectionLost;
        var DISC = NinjaTrader.Cbi.ConnectionStatus.Disconnected;
        long STABLE = VLBarsRequestGate.ConnectedStableMs;
        long rin;

        // ---- G0: the pure decision ----
        Check(STABLE == 30000, "G0 the stability window is 30 s");
        string w = W(-1, "Connecting");
        Check(w != null && w.Contains("PriceStatus=Connected") && w.Contains("lucid=Connecting"), "G0 Connecting feed: WAIT, naming the feed and its status (" + w + ")");
        Check(W(STABLE) == null, "G0 Connected and held 30 s + loaded hours: READY");
        w = W(STABLE - 1);
        Check(w != null && w.Contains("29s of the 30s"), "G0 Connected for 29.999 s: WAIT (" + w + ")");
        w = W(0);
        Check(w != null, "G0 Connected this very instant (the 13:18:20 shape): WAIT");
        VLBarsRequestGate.WaitingFor(new List<VLGateConnection> { new VLGateConnection("lucid", "Connected", 12000) }, null, 1, STABLE, out rin);
        Check(rin == STABLE - 12000, "G0 waiting only on the window: retry when it completes (" + rin + " ms)");
        w = W(STABLE, "Connected", 0);
        Check(w != null && w.Contains("trading-hours") && w.Contains("0 sessions"), "G0 held but 0 trading-hours sessions: WAIT (" + w + ")");
        w = W(STABLE, "Connected", -1);
        Check(w != null && w.Contains("unreadable"), "G0 trading hours unreadable: WAIT (" + w + ")");
        w = VLBarsRequestGate.WaitingFor(new List<VLGateConnection>(), null, 1, STABLE, out rin);
        Check(w != null && w.Contains("no connection"), "G0 no connection at all: WAIT (" + w + ")");
        Check(VLBarsRequestGate.WaitingFor(null, null, 1, STABLE, out rin) != null, "G0 null connection list: WAIT");
        Check(VLBarsRequestGate.WaitingFor(new List<VLGateConnection> { new VLGateConnection("a", "ConnectionLost"), new VLGateConnection("b", "Disconnected") }, null, 1, STABLE, out rin) != null, "G0 lost + disconnected: WAIT");
        // the SERVING connection, never "any"
        var two = new List<VLGateConnection> { new VLGateConnection("lucid ", "Connected", 600000), new VLGateConnection("tardeify", "Connecting") };
        w = VLBarsRequestGate.WaitingFor(two, new List<string> { "tardeify" }, 1, STABLE, out rin);
        Check(w != null && w.Contains("serving") && w.Contains("tardeify"), "G0 the serving connection Connecting while another is Connected for 10 min: WAIT (" + w + ")");
        Check(VLBarsRequestGate.WaitingFor(two, new List<string> { "lucid " }, 1, STABLE, out rin) == null, "G0 the serving connection ('lucid ', trailing space) held: READY while another Connects");
        w = VLBarsRequestGate.WaitingFor(two, null, 1, STABLE, out rin);
        Check(w != null && w.Contains("every price connection"), "G0 serving unread: EVERY price connection must hold (" + w + ")");
        w = VLBarsRequestGate.WaitingFor(two, new List<string> { "playback" }, 1, STABLE, out rin);
        Check(w != null, "G0 a serving name not in the list: falls back to every price connection (WAIT)");
        var withOff = new List<VLGateConnection> { new VLGateConnection("lucid", "Connected", STABLE), new VLGateConnection("orders-only", "Disconnected") };
        Check(VLBarsRequestGate.WaitingFor(withOff, null, 1, STABLE, out rin) == null, "G0 fallback ignores a connection whose price feed is off (Disconnected)");
        Check(VLBarsRequestGate.RetryDelayMs(0) == 2000 && VLBarsRequestGate.RetryDelayMs(1) == 4000 && VLBarsRequestGate.RetryDelayMs(4) == 32000
              && VLBarsRequestGate.RetryDelayMs(5) == 60000 && VLBarsRequestGate.RetryDelayMs(1000) == 60000 && VLBarsRequestGate.RetryDelayMs(-3) == 2000,
              "G0 backoff 2s,4s,..,32s then 60s for ever (bounded)");

        // ---- G1: the 2026-12-05 13:18:18 incident replay ----
        ResetNT8();
        SetFeeds(("lucid", CING));
        var frames = new List<(string, Dictionary<string, object>)>();
        var logs = new List<string>();
        var m = new VLBarsSubscriptionManager((t, p) => frames.Add((t, p)), s => logs.Add("I " + s), s => logs.Add("W " + s));
        int created0 = NinjaTrader.Data.BarsRequest.Created.Count;
        SubscribeTfs(m, "MNQ", 2000, "1m", "3m", "5m", "1d", "1w");
        Check(NinjaTrader.Data.BarsRequest.Created.Count == created0, "G1 subscribe while 'lucid' Connecting: NO BarsRequest is made");
        Check(frames.Count == 0, "G1 nothing is sent to Go yet (no instrument_info / subscribed)");
        Check(m.PendingSubscribeCountForTest() == 1, "G1 the subscribe is QUEUED");
        Check(logs.Any(l => l.Contains("deferred") && l.Contains("waiting for") && l.Contains("lucid=Connecting")), "G1 the log names what it waits for");
        Check(m.LastGateRetryDelayMsForTest == 2000, "G1 a retry is scheduled (2s)");
        m.GateRetryTickForTest(); // still Connecting
        Check(NinjaTrader.Data.BarsRequest.Created.Count == created0 && m.PendingSubscribeCountForTest() == 1, "G1 retry while still Connecting: still nothing requested, still queued");
        Check(m.LastGateRetryDelayMsForTest == 4000, "G1 backoff grows (4s)");
        Status(m, "lucid", C);
        Check(m.LastGateRetryDelayMsForTest == STABLE + 250, "G1 Connected: the retry is set for the end of the 30 s window (" + m.LastGateRetryDelayMsForTest + ")");
        m.GateRetryTickForTest(); // 0 ms after Connected — the 13:18:20 crash instant
        Check(NinjaTrader.Data.BarsRequest.Created.Count == created0, "G1 0 s after Connected: STILL nothing requested (the crash came 19 ms after the hours push)");
        Advance(29_000);
        m.GateRetryTickForTest();
        Check(NinjaTrader.Data.BarsRequest.Created.Count == created0 && m.PendingSubscribeCountForTest() == 1, "G1 29 s after Connected: still queued");
        Advance(1_250);
        m.GateRetryTickForTest();
        Check(NinjaTrader.Data.BarsRequest.Created.Count == created0 + 5, "G1 held 30 s: the queued subscribe RUNS (5 BarsRequests)");
        Check(frames.Any(f => f.Item1 == "subscribed") && frames.Any(f => f.Item1 == "instrument_info"), "G1 subscribed + instrument_info sent when it runs");
        Check(m.PendingSubscribeCountForTest() == 0, "G1 queue drained");
        m.DisposeAll();

        // ---- G9: the trading-hours push lands 1.3 s BEFORE Connected (15:09 run) ----
        ResetNT8();
        SetFeeds(("lucid", CING));
        TradingHours.Current = new TradingHours(); // hours ALREADY loaded while still Connecting
        var m9 = new VLBarsSubscriptionManager((t, p) => { }, s => { }, s => { });
        Advance(1_300);
        Status(m9, "lucid", C);
        Advance(19);
        int c9 = NinjaTrader.Data.BarsRequest.Created.Count;
        SubscribeTfs(m9, "MNQ", 2000, "1m");
        Check(NinjaTrader.Data.BarsRequest.Created.Count == c9, "G9 hours loaded + Connected 19 ms ago: NO request (the -a gate would have asked here)");
        Advance(STABLE);
        m9.GateRetryTickForTest();
        Check(NinjaTrader.Data.BarsRequest.Created.Count == c9 + 1, "G9 held 30 s: runs");
        m9.DisposeAll();

        // ---- G10: the SERVING connection (two price connections on this box) ----
        ResetNT8();
        SetFeeds(("lucid ", C), ("tardeify", CING));
        NinjaTrader.Cbi.Instrument.ServingForTest = ins => Feed("tardeify");
        var m10 = new VLBarsSubscriptionManager((t, p) => { }, s => { }, s => { });
        Advance(STABLE * 4); // 'lucid ' has been Connected for 2 min
        int c10 = NinjaTrader.Data.BarsRequest.Created.Count;
        SubscribeTfs(m10, "MNQ", 2000, "1m");
        Check(NinjaTrader.Data.BarsRequest.Created.Count == c10, "G10 MNQ served by 'tardeify' (Connecting) while 'lucid ' is Connected 2 min: NO request");
        Status(m10, "tardeify", C);
        Advance(STABLE + 1);
        m10.GateRetryTickForTest();
        Check(NinjaTrader.Data.BarsRequest.Created.Count == c10 + 1, "G10 'tardeify' held 30 s: runs");
        m10.DisposeAll();
        // serving unread → every price connection: one Connecting holds it
        ResetNT8();
        SetFeeds(("lucid ", C), ("tardeify", LOST));
        var m10b = new VLBarsSubscriptionManager((t, p) => { }, s => { }, s => { });
        Advance(STABLE * 4);
        int c10b = NinjaTrader.Data.BarsRequest.Created.Count;
        SubscribeTfs(m10b, "MNQ", 2000, "1m");
        Check(NinjaTrader.Data.BarsRequest.Created.Count == c10b, "G10 serving connection unread + 'tardeify' ConnectionLost: NO request (every price connection)");
        Status(m10b, "tardeify", DISC);
        m10b.GateRetryTickForTest();
        Check(NinjaTrader.Data.BarsRequest.Created.Count == c10b + 1, "G10 serving unread + the other feed's price OFF (Disconnected): 'lucid ' held → runs");
        m10b.DisposeAll();

        // ---- G11: a reconnect is a NEW 30 s window (the clock resets on Connected) ----
        ResetNT8();
        var m11 = new VLBarsSubscriptionManager((t, p) => { }, s => { }, s => { });
        Advance(STABLE * 2);
        SubscribeTfs(m11, "MNQ", 2000, "1m");
        int c11 = NinjaTrader.Data.BarsRequest.Created.Count;
        Check(m11.SampleEntriesForTest().Count == 1, "G11 held 60 s since the AddOn started: the subscribe ran");
        Status(m11, "lucid", LOST);
        Advance(5_000);
        Status(m11, "lucid", C);
        Check(m11.ConnectedForMsForTest("lucid") == 0, "G11 the Connected transition restarted the clock (0 ms)");
        m11.OnConnectionReconnected(); // the TCP client's recreate on the fresh Connected
        Check(NinjaTrader.Data.BarsRequest.Created.Count == c11 && m11.PendingRecreateForTest(), "G11 rebuild 0 s after the reconnect: deferred, live entry kept");
        Advance(STABLE + 250);
        m11.GateRetryTickForTest();
        Check(NinjaTrader.Data.BarsRequest.Created.Count == c11 + 1 && !m11.PendingRecreateForTest(), "G11 held 30 s after the reconnect: the rebuild runs once");
        // a repeated Connected event WITHOUT a drop does not restart the clock
        Advance(10_000);
        m11.OnDataConnectionStatusChanged("lucid", "Connected", "Connected");
        Check(m11.ConnectedForMsForTest("lucid") >= STABLE, "G11 Connected -> Connected (no drop) keeps the clock");
        m11.DisposeAll();

        // ---- G12: the AddOn's own start counts as the window's start ----
        ResetNT8();
        var m12 = new VLBarsSubscriptionManager((t, p) => { }, s => { }, s => { });
        int c12 = NinjaTrader.Data.BarsRequest.Created.Count;
        SubscribeTfs(m12, "MNQ", 2000, "1m");
        Check(NinjaTrader.Data.BarsRequest.Created.Count == c12 && m12.LastGateRetryDelayMsForTest == STABLE + 250, "G12 NT8 Connected before the AddOn started: the first request waits 30 s from the AddOn start");
        Advance(STABLE + 250);
        m12.GateRetryTickForTest();
        Check(NinjaTrader.Data.BarsRequest.Created.Count == c12 + 1, "G12 30 s after the AddOn start: runs");
        m12.DisposeAll();

        // ---- G2: held but the trading-hours template not loaded yet ----
        ResetNT8();
        TradingHours.Current = new TradingHours { Sessions = new List<Session>() };
        frames.Clear();
        var m2 = new VLBarsSubscriptionManager((t, p) => frames.Add((t, p)), s => { }, s => { });
        Advance(STABLE);
        int c2 = NinjaTrader.Data.BarsRequest.Created.Count;
        SubscribeTfs(m2, "MNQ", 2000, "1m");
        Check(NinjaTrader.Data.BarsRequest.Created.Count == c2 && m2.PendingSubscribeCountForTest() == 1, "G2 0 trading-hours sessions: queued, nothing requested");
        TradingHours.ThrowOnGet = true;
        m2.GateRetryTickForTest();
        Check(NinjaTrader.Data.BarsRequest.Created.Count == c2, "G2 TradingHours.Get throwing: still waits (never ready on an unread value)");
        TradingHours.ThrowOnGet = false;
        TradingHours.Current = new TradingHours();
        m2.GateRetryTickForTest();
        Check(NinjaTrader.Data.BarsRequest.Created.Count == c2 + 1 && m2.PendingSubscribeCountForTest() == 0, "G2 template loaded: the subscribe runs");
        m2.DisposeAll();

        // ---- G3: queued subscribes merge; G4: unsubscribe withdraws ----
        ResetNT8();
        SetFeeds(("lucid", LOST));
        var m3 = new VLBarsSubscriptionManager((t, p) => { }, s => { }, s => { });
        SubscribeTfs(m3, "MNQ", 500, "1m");
        SubscribeTfs(m3, "MNQ", 2000, "5m", "1m");
        SubscribeTfs(m3, "ES", 2000, "1m");
        var q = m3.PendingSubscribeForTest("MNQ");
        var qt = (List<object>)q["timeframes"];
        Check(m3.PendingSubscribeCountForTest() == 2, "G3 one queue entry per symbol (MNQ, ES)");
        Check(qt.Count == 2 && qt.Contains("1m") && qt.Contains("5m") && Convert.ToInt64(q["bars_back"]) == 2000, "G3 merge: union of timeframes and the DEEPER bars_back");
        m3.HandleBarsUnsubscribe(new Dictionary<string, object> { { "symbol", "ES" } });
        Check(m3.PendingSubscribeCountForTest() == 1 && m3.PendingSubscribeForTest("ES") == null, "G4 unsubscribe withdraws the queued subscribe");
        m3.HandleBarsUnsubscribe(new Dictionary<string, object> { { "symbol", "MNQ" }, { "timeframes", new List<object> { "5m" } } });
        var qt2 = (List<object>)m3.PendingSubscribeForTest("MNQ")["timeframes"];
        Check(qt2.Count == 1 && (string)qt2[0] == "1m", "G4 unsubscribe of one timeframe trims the queued one");
        m3.DisposeAll();

        // ---- G5: a rebuild while the feed is down is deferred, live entries kept ----
        ResetNT8();
        frames.Clear();
        var m5b = new VLBarsSubscriptionManager((t, p) => frames.Add((t, p)), s => { }, s => { });
        Advance(STABLE);
        SubscribeTfs(m5b, "MNQ", 2000, "1m");
        var r5b = NinjaTrader.Data.BarsRequest.Created.Last();
        r5b.Bars = MakeBars(fakeNow - 60_000);
        r5b.FireRequest();
        int c5 = NinjaTrader.Data.BarsRequest.Created.Count;
        Status(m5b, "lucid", CING);
        m5b.OnConnectionReconnected();
        Check(NinjaTrader.Data.BarsRequest.Created.Count == c5, "G5 rebuild while Connecting: NO new BarsRequest");
        Check(m5b.SampleEntriesForTest().Count == 1 && m5b.PendingRecreateForTest(), "G5 the live entry is KEPT and the rebuild is queued");
        // ---- G6: the watchdog's fast guard while the feed is down asks nothing ----
        for (int i = 0; i < 3; i++) { Advance(20_001); m5b.TickForTest(); }
        Check(NinjaTrader.Data.BarsRequest.Created.Count == c5, "G6 watchdog recreates while Connecting: still NO BarsRequest");
        Status(m5b, "lucid", C);
        m5b.GateRetryTickForTest();
        Check(NinjaTrader.Data.BarsRequest.Created.Count == c5, "G6 0 s after Connected: the rebuild still waits");
        Advance(STABLE + 250);
        m5b.GateRetryTickForTest();
        Check(NinjaTrader.Data.BarsRequest.Created.Count == c5 + 1 && !m5b.PendingRecreateForTest(), "G5 held 30 s: the queued rebuild runs once");
        m5b.DisposeAll();

        // ---- G8: a template that never loads stops blocking 2 min after Connected ----
        ResetNT8();
        long rg;
        Check(VLBarsRequestGate.WaitingFor(new List<VLGateConnection> { new VLGateConnection("lucid", "Connected", VLBarsRequestGate.TradingHoursGraceMs) }, null, -1, STABLE, out rg) == null,
              "G8 pure: unreadable template + Connected 2 min: READY (instrument hours, as before the gate)");
        Check(VLBarsRequestGate.WaitingFor(new List<VLGateConnection> { new VLGateConnection("lucid", "Connecting") }, null, -1, STABLE, out rg) != null,
              "G8 pure: the grace never lifts the connection rule");
        TradingHours.ThrowOnGet = true;
        var m8 = new VLBarsSubscriptionManager((t, p) => { }, s => { }, s => { });
        int c8 = NinjaTrader.Data.BarsRequest.Created.Count;
        SubscribeTfs(m8, "MNQ", 2000, "1m");
        Check(NinjaTrader.Data.BarsRequest.Created.Count == c8, "G8 template unreadable just after the AddOn start: waits");
        Advance(60_000);
        m8.GateRetryTickForTest();
        Check(NinjaTrader.Data.BarsRequest.Created.Count == c8, "G8 still waits 60s after Connected");
        Advance(61_000);
        m8.GateRetryTickForTest();
        Check(NinjaTrader.Data.BarsRequest.Created.Count == c8 + 1, "G8 121s after Connected: the subscribe runs on the instrument's hours");
        m8.DisposeAll();
        ResetNT8();

        // ---- G7: nothing queued -> a status change schedules nothing ----
        ResetNT8();
        var m7 = new VLBarsSubscriptionManager((t, p) => { }, s => { }, s => { });
        m7.OnDataConnectionStatusChanged("lucid", "Connected", "Connecting");
        Check(m7.LastGateRetryDelayMsForTest == -1, "G7 nothing queued: a status change schedules no retry");
        m7.DisposeAll();
        ResetNT8();
    }

    // ---- K: CONTRACT ROLL (AddOn 2026-12-07-a) — every rebuild names its contract,
    // and the bars follow NT8's front month. Before this wave the reconnect rebuild
    // sent NO subscribed ACK, so Go never learned the feed had moved; and nothing
    // moved the feed when NT8's front month did (orders resolve it at send time).
    static string S(Dictionary<string, object> d, string k) { object v; return d != null && d.TryGetValue(k, out v) ? v as string : null; }
    static long Lg(Dictionary<string, object> d, string k) { object v; return d != null && d.TryGetValue(k, out v) && v is long l ? l : -1; }
    static void RollPins()
    {
        VLBarsSubscriptionManager.StableMsOverrideForTest = 0;
        ResetNT8();
        VLInstrumentLookup.FrontMonthSuffixForTest = "12-26";
        VLInstrumentLookup.NextRollKnownForTest = true;
        var frames = new List<(string, Dictionary<string, object>)>();
        var logs = new List<string>();
        var m = new VLBarsSubscriptionManager((t, p) => frames.Add((t, p)), s => logs.Add("I " + s), s => logs.Add("W " + s));
        Func<List<Dictionary<string, object>>> acks = () => frames.Where(f => f.Item1 == "subscribed").Select(f => f.Item2).ToList();
        SubscribeTfs(m, "MNQ", 500, "1m", "5m");
        Check(acks().Count == 1 && S(acks()[0], "resolved_contract") == "MNQ 12-26", "K1 bars_subscribe: ONE subscribed ACK naming MNQ 12-26");
        Check(acks().Count == 1 && S(acks()[0], "front_month") == "MNQ 12-26" && S(acks()[0], "next_contract") == "MNQ 03-27"
              && Lg(acks()[0], "next_roll_at_ms") == 1797228000000L && S(acks()[0], "next_roll_date") == "2026-12-14",
              "K1 the ACK carries front_month + NT8's next roll (MNQ 03-27 @ 2026-12-14)");
        Check(m.SubscribedContract("MNQ") == "MNQ 12-26" && m.SubscribedContract("mnq") == "MNQ 12-26" && m.SubscribedContract("ES") == "",
              "K1 SubscribedContract names the bars contract (\"\" when not subscribed)");
        Check(m.SubscribedSymbols().Count == 1 && m.SubscribedSymbols()[0] == "MNQ", "K1 SubscribedSymbols = [MNQ] (two timeframes, one symbol)");

        // K2 — the reconnect rebuild (OnConnectionReconnected — also the watchdog's and
        // the fast guard's recreate) now sends the ACK: ONE per symbol.
        m.OnConnectionReconnected();
        Check(acks().Count == 2 && S(acks()[1], "resolved_contract") == "MNQ 12-26", "K2 reconnect rebuild sends ONE subscribed ACK per symbol (same contract)");

        // K3 — NT8 rolls: the front month is now March. The watchdog sees it and rebuilds;
        // the rebuild's ACK names March; bar frames name March.
        VLInstrumentLookup.FrontMonthSuffixForTest = "03-27";
        Advance(61_000);
        int created = NinjaTrader.Data.BarsRequest.Created.Count;
        m.TickForTest();
        Check(NinjaTrader.Data.BarsRequest.Created.Count == created + 2, "K3 front month moved: the watchdog rebuilt both subscriptions");
        Check(acks().Count == 3 && S(acks()[2], "resolved_contract") == "MNQ 03-27", "K3 the rebuild's ACK names MNQ 03-27");
        Check(m.SubscribedContract("MNQ") == "MNQ 03-27", "K3 the bars are on MNQ 03-27");
        Check(logs.Any(l => l.StartsWith("W ") && l.Contains("CONTRACT ROLL") && l.Contains("MNQ 12-26") && l.Contains("MNQ 03-27")), "K3 the move is WARNed with both names");
        var req = NinjaTrader.Data.BarsRequest.Created[NinjaTrader.Data.BarsRequest.Created.Count - 1];
        req.Bars = MakeBars(fakeNow - 120_000, fakeNow - 60_000);
        req.FireRequest();
        var hist = frames.LastOrDefault(f => f.Item1 == "bars_historical");
        Check(hist.Item2 != null && S(hist.Item2, "contract") == "MNQ 03-27", "K3 bar frames after the rebuild name MNQ 03-27");

        // K4 — front unchanged: the roll check does NOT rebuild, and it runs at most once a minute.
        int acksBefore = acks().Count;
        Advance(61_000);
        Check(!m.CheckFrontMonthRoll(fakeNow) && acks().Count == acksBefore, "K4 front month unchanged: no rebuild, no ACK");
        VLInstrumentLookup.FrontMonthSuffixForTest = "06-27";
        Advance(10_000);
        Check(!m.CheckFrontMonthRoll(fakeNow), "K4 within 60 s of the last check: not re-checked");
        Advance(51_000);
        Check(m.CheckFrontMonthRoll(fakeNow), "K4 a minute later the move is seen");
        m.DisposeAll();

        // K5 — NT8 cannot name a next roll: the ACK OMITS the fields (never a guess).
        ResetNT8();
        VLInstrumentLookup.FrontMonthSuffixForTest = "12-26";
        VLInstrumentLookup.NextRollKnownForTest = false;
        var f5 = new List<(string, Dictionary<string, object>)>();
        var m5 = new VLBarsSubscriptionManager((t, p) => f5.Add((t, p)), s => { }, s => { });
        SubscribeTfs(m5, "MNQ", 500, "1m");
        var a5 = f5.First(f => f.Item1 == "subscribed").Item2;
        Check(!a5.ContainsKey("next_contract") && !a5.ContainsKey("next_roll_at_ms") && S(a5, "front_month") == "MNQ 12-26", "K5 next roll unknown: fields omitted, front_month still sent");
        m5.DisposeAll();
        VLInstrumentLookup.NextRollKnownForTest = true;
        VLInstrumentLookup.FrontMonthSuffixForTest = "12-26";

        // K6 — audit-fix review P1 (2026-12-08): a roll rebuild must NOT carry the
        // December dedup cursor onto the March request. The Go roll listener purges the
        // ring on the ACK and counts on "the AddOn's post-subscribe replay" to refill it;
        // a carried cursor dropped every March bar older than the last December bar
        // (reviewer: Dec seed 120, March replay 121 -> EMITTED 3). A same-contract
        // rebuild keeps the cursor (no duplicates to Go).
        ResetNT8();
        VLInstrumentLookup.FrontMonthSuffixForTest = "12-26";
        var f6 = new List<(string, Dictionary<string, object>)>();
        var m6 = new VLBarsSubscriptionManager((t, p) => f6.Add((t, p)), s => { }, s => { });
        SubscribeTfs(m6, "MNQ", 500, "1m");
        long t0 = fakeNow - 200 * 60_000L;
        long[] dec = new long[120]; for (int i = 0; i < 120; i++) dec[i] = t0 + i * 60_000L;
        var rq = NinjaTrader.Data.BarsRequest.Created[NinjaTrader.Data.BarsRequest.Created.Count - 1];
        rq.Bars = MakeBars(dec); rq.FireRequest();
        Func<int> lastHistCount = () => { var h = f6.LastOrDefault(f => f.Item1 == "bars_historical"); return h.Item2 == null ? 0 : ((List<object>)h.Item2["bars"]).Count; };
        Check(lastHistCount() == 120, "K6 December seed: 120 bars emitted");
        // same-contract rebuild: the cursor is kept — a replay of the same 120 + 1 new emits ONE
        m6.OnConnectionReconnected();
        long[] dec2 = new long[121]; for (int i = 0; i < 121; i++) dec2[i] = t0 + i * 60_000L;
        rq = NinjaTrader.Data.BarsRequest.Created[NinjaTrader.Data.BarsRequest.Created.Count - 1];
        int h6 = f6.Count(f => f.Item1 == "bars_historical");
        rq.Bars = MakeBars(dec2); rq.FireRequest();
        Check(f6.Count(f => f.Item1 == "bars_historical") == h6 + 1 && lastHistCount() == 1,
              "K6 same-contract rebuild keeps the dedup cursor: replay of 120 seen + 1 new emits ONE");
        // roll: NT8's front month is March; the watchdog rebuilds; the March replay overlaps
        // the December times and EVERY offered March bar must reach Go.
        VLInstrumentLookup.FrontMonthSuffixForTest = "03-27";
        Advance(61_000);
        m6.TickForTest();
        Check(m6.SubscribedContract("MNQ") == "MNQ 03-27", "K6 roll rebuild: the bars are on MNQ 03-27");
        long[] mar = new long[121]; for (int i = 0; i < 121; i++) mar[i] = t0 + (i + 2) * 60_000L;
        rq = NinjaTrader.Data.BarsRequest.Created[NinjaTrader.Data.BarsRequest.Created.Count - 1];
        rq.Bars = MakeBars(mar); rq.FireRequest();
        var h6m = f6.LastOrDefault(f => f.Item1 == "bars_historical");
        Check(h6m.Item2 != null && S(h6m.Item2, "contract") == "MNQ 03-27" && lastHistCount() == 121,
              "K6 roll rebuild: every offered March bar is emitted (121 of 121; the December cursor is NOT carried)");
        m6.DisposeAll();
        VLInstrumentLookup.FrontMonthSuffixForTest = "12-26";

        // K7 — audit-fix R3 F3 (2026-12-08-a): Thu 12-10, NT8 refuses its rolling name
        // and Resolve's DATE-RULE fallback names MNQ 03-27 while NT8's own front month
        // is still December. That is NOT a roll: no rebuild, no ACK, the bars stay on
        // December (one WARN). The ACK names its source so Go can tell.
        ResetNT8();
        VLInstrumentLookup.FrontMonthSuffixForTest = "12-26";
        VLInstrumentLookup.HowForTest = "rolling->MNQ 12-26";
        var f7 = new List<(string, Dictionary<string, object>)>();
        var l7 = new List<string>();
        var m7 = new VLBarsSubscriptionManager((t, p) => f7.Add((t, p)), s => l7.Add("I " + s), s => l7.Add("W " + s));
        SubscribeTfs(m7, "MNQ", 500, "1m");
        Func<int> acks7 = () => f7.Count(f => f.Item1 == "subscribed");
        Check(acks7() == 1 && S(f7.First(f => f.Item1 == "subscribed").Item2, "front_source") == "rolling->MNQ 12-26",
              "K7 the ACK carries front_source (NT8's own front month)");
        VLInstrumentLookup.FrontMonthSuffixForTest = "03-27";
        VLInstrumentLookup.HowForTest = "date-rule-fallback";
        Advance(61_000);
        int created7 = NinjaTrader.Data.BarsRequest.Created.Count;
        Check(!m7.CheckFrontMonthRoll(fakeNow), "K7 a DATE-RULE fallback naming MNQ 03-27 is not a roll: CheckFrontMonthRoll does not rebuild");
        Check(NinjaTrader.Data.BarsRequest.Created.Count == created7 && acks7() == 1 && m7.SubscribedContract("MNQ") == "MNQ 12-26",
              "K7 no rebuild, no ACK, the bars stay on MNQ 12-26");
        Check(l7.Count(l => l.StartsWith("W ") && l.Contains("DATE-RULE FALLBACK")) == 1, "K7 said once (WARN names the fallback)");
        Advance(61_000);
        Check(!m7.CheckFrontMonthRoll(fakeNow) && l7.Count(l => l.Contains("DATE-RULE FALLBACK")) == 1, "K7 a minute later: still no roll, not re-said");
        // NT8's own table now names March (Mon 12-14 ~10:30 CT): the roll happens.
        VLInstrumentLookup.HowForTest = "rolling->MNQ 03-27";
        Advance(61_000);
        Check(m7.CheckFrontMonthRoll(fakeNow) && m7.SubscribedContract("MNQ") == "MNQ 03-27" && acks7() == 2
              && S(f7.Last(f => f.Item1 == "subscribed").Item2, "front_source") == "rolling->MNQ 03-27",
              "K7 NT8's own front month moves: rebuild, ACK names MNQ 03-27 with its source");
        m7.DisposeAll();
        VLInstrumentLookup.FrontMonthSuffixForTest = "12-26";
        VLInstrumentLookup.HowForTest = "rolling->stub";

        // K8 — audit-fix R4 G1 (AddOn 2026-12-08-b): Fri 12-11, Resolve's DATE-RULE
        // fallback names MNQ 03-27 (NT8's own switch is Mon 12-14). A data-connection
        // reconnect (OnConnectionReconnected — also the stall watchdog and the fast
        // guard) and a Go re-subscribe (bars_subscribe) both used to re-resolve through
        // Resolve and move the bars to March early; Go then purged its ring. Now an
        // entry that already names a contract re-opens THAT contract (ResolveNamed)
        // unless NT8's own table named the new one.
        ResetNT8();
        VLInstrumentLookup.FrontMonthSuffixForTest = "12-26";
        VLInstrumentLookup.HowForTest = "rolling->MNQ 12-26";
        var f8 = new List<(string, Dictionary<string, object>)>();
        var l8 = new List<string>();
        var m8 = new VLBarsSubscriptionManager((t, p) => f8.Add((t, p)), s => l8.Add("I " + s), s => l8.Add("W " + s));
        SubscribeTfs(m8, "MNQ", 500, "1m", "5m");
        Func<string> lastAck8 = () => S(f8.Last(f => f.Item1 == "subscribed").Item2, "resolved_contract");
        Check(m8.SubscribedContract("MNQ") == "MNQ 12-26" && lastAck8() == "MNQ 12-26", "K8 subscribed on MNQ 12-26 (NT8's table)");
        VLInstrumentLookup.FrontMonthSuffixForTest = "03-27";
        VLInstrumentLookup.HowForTest = "date-rule-fallback";
        int created8 = NinjaTrader.Data.BarsRequest.Created.Count;
        m8.OnConnectionReconnected();
        Check(NinjaTrader.Data.BarsRequest.Created.Count == created8 + 2, "K8 the reconnect rebuilt both timeframes");
        Check(m8.SubscribedContract("MNQ") == "MNQ 12-26" && lastAck8() == "MNQ 12-26",
              "K8 a reconnect on the DATE-RULE fallback keeps the bars on the already-named MNQ 12-26 (was: moved to MNQ 03-27 early)");
        SubscribeTfs(m8, "MNQ", 500, "1m", "5m");
        Check(m8.SubscribedContract("MNQ") == "MNQ 12-26" && lastAck8() == "MNQ 12-26",
              "K8 a Go re-subscribe on the fallback keeps MNQ 12-26 too (bars_subscribe path)");
        Check(l8.Any(l => l.StartsWith("W ") && l.Contains("DATE-RULE FALLBACK") && l.Contains("MNQ 12-26")), "K8 said (WARN names the fallback and the kept contract)");
        // NT8's own table names March (Mon 12-14 ~10:30 CT): a reconnect now moves the bars.
        VLInstrumentLookup.HowForTest = "rolling->MNQ 03-27";
        m8.OnConnectionReconnected();
        Check(m8.SubscribedContract("MNQ") == "MNQ 03-27" && lastAck8() == "MNQ 03-27", "K8 NT8's own front month: the reconnect moves the bars to MNQ 03-27");
        m8.DisposeAll();

        // K9 — audit-fix R4 G3 (AddOn 2026-12-08-b): the `subscribed` ACK goes out BEFORE
        // the symbol's Subscribe/Request calls. NT8 runs the historical callback on its
        // own threads; with the ACK after the loop, the new contract's replay could
        // reach Go before the ACK naming it (Go then judged it against the old
        // contract). The stub fires the callback inside Request — the earliest NT8 can.
        ResetNT8();
        VLInstrumentLookup.FrontMonthSuffixForTest = "12-26";
        VLInstrumentLookup.HowForTest = "rolling->MNQ 12-26";
        var f9 = new List<(string, Dictionary<string, object>)>();
        var m9 = new VLBarsSubscriptionManager((t, p) => f9.Add((t, p)), s => { }, s => { });
        long t9 = fakeNow - 50 * 60_000L;
        NinjaTrader.Data.BarsRequest.FireOnRequestBarsForTest = () => MakeBars(t9, t9 + 60_000L, t9 + 120_000L);
        SubscribeTfs(m9, "MNQ", 500, "1m", "5m");
        int ack9 = f9.FindIndex(f => f.Item1 == "subscribed");
        int hist9 = f9.FindIndex(f => f.Item1 == "bars_historical");
        Check(ack9 >= 0 && hist9 > ack9, "K9 bars_subscribe: the ACK precedes the symbol's first historical replay (ack@" + ack9 + " hist@" + hist9 + ")");
        int mark9 = f9.Count;
        VLInstrumentLookup.FrontMonthSuffixForTest = "03-27";
        VLInstrumentLookup.HowForTest = "rolling->MNQ 03-27";
        m9.OnConnectionReconnected();
        int rack9 = f9.FindIndex(mark9, f => f.Item1 == "subscribed" && S(f.Item2, "resolved_contract") == "MNQ 03-27");
        int rhist9 = f9.FindIndex(mark9, f => f.Item1 == "bars_historical" && S(f.Item2, "contract") == "MNQ 03-27");
        Check(rack9 >= 0 && rhist9 > rack9, "K9 roll rebuild: the ACK naming MNQ 03-27 precedes the MNQ 03-27 replay (ack@" + rack9 + " hist@" + rhist9 + ")");
        Check(f9.Skip(mark9).Count(f => f.Item1 == "bars_historical") == 2 && m9.SubscribedContract("MNQ") == "MNQ 03-27", "K9 both timeframes replayed on MNQ 03-27");
        NinjaTrader.Data.BarsRequest.FireOnRequestBarsForTest = null;
        m9.DisposeAll();
        VLInstrumentLookup.FrontMonthSuffixForTest = "12-26";
        VLInstrumentLookup.HowForTest = "rolling->stub";
    }

    static int Main()
    {
        VLBarsSubscriptionManager.ClockMs = () => fakeNow;
        VLBarsSubscriptionManager.DisableWatchdogTimerForTest = true; // deterministic ticks only, no 15s background timer
        // The S-pins predate the CONNECTED GATE's 30 s stability window (2026-12-05-b);
        // GatePins runs the production window.
        VLBarsSubscriptionManager.StableMsOverrideForTest = 0;
        var frames = new List<(string, Dictionary<string, object>)>();

        // ---- S1: raw-empty seed - readiness + no false ARRIVAL ----
        var m1 = NewManager(frames);
        Subscribe(m1);
        var r1 = NinjaTrader.Data.BarsRequest.Created.Last();
        long t0 = fakeNow;
        r1.Bars = new Bars();
        r1.FireRequest();
        m1.GetFeedFreshness(out long t, out long a, out string p, out string tf, out string s);
        Check(t == 0 && a == 0, "S1 empty seed: no false freshness/arrival (t==0 && a==0)");
        Advance(10_000);
        int bu = frames.Count(f => f.Item1 == "bar_update");
        r1.Bars = MakeBars(fakeNow);
        r1.FireUpdate(0, 0);
        Check(frames.Count(f => f.Item1 == "bar_update") > bu, "S1 empty seed readiness: later live bar emits");
        m1.GetFeedFreshness(out t, out a, out p, out tf, out s);
        Check(a == fakeNow, "S1 live bar arrival stamped exactly at controlled clock");

        // ---- S2: normal + delayed/fresh market honesty + dedup recovery (arrival unchanged) ----
        frames.Clear();
        var m2 = NewManager(frames);
        Subscribe(m2);
        var r2 = NinjaTrader.Data.BarsRequest.Created.Last();
        fakeNow = 1_700_000_000_000L;
        long delayed = fakeNow - 600_000;
        r2.Bars = MakeBars(delayed);
        r2.FireRequest();
        m2.GetFeedFreshness(out t, out a, out p, out tf, out s);
        Check(t == delayed && a == fakeNow, "S2 delayed bar: market t honest + arrival = seed time");
        Check(tf == "1m" && s == "MNQ", "S2 sample identified (symbol+timeframe)");
        Advance(1000);
        long fresh = fakeNow;
        r2.Bars = MakeBars(delayed, fresh);
        r2.FireUpdate(1, 1);
        m2.GetFeedFreshness(out t, out a, out p, out tf, out s);
        Check(t == fresh && a == fakeNow, "S2 fresh bar: market t advances + arrival updates");
        Advance(1000);
        long arrivalBeforeDedup = fakeNow - 1000; // the fresh bar's arrival
        int hist = frames.Count(f => f.Item1 == "bars_historical");
        r2.Bars = MakeBars(delayed);
        r2.FireRequest();
        Check(frames.Count(f => f.Item1 == "bars_historical") == hist, "S2 dedup seed: no new historical");
        m2.GetFeedFreshness(out t, out a, out p, out tf, out s);
        Check(t == fresh, "S2 dedup seed: freshness not refreshed");
        Check(a == arrivalBeforeDedup, "S2 dedup seed: ARRIVAL unchanged (not falsely refreshed)");
        bu = frames.Count(f => f.Item1 == "bar_update");
        Advance(1000);
        long fresh2 = fakeNow;
        r2.Bars = MakeBars(delayed, fresh, fresh2);
        r2.FireUpdate(2, 2);
        Check(frames.Count(f => f.Item1 == "bar_update") > bu, "S2 dedup seed recovery: later live bar emits");

        // ---- S3: dedup-ALL FIRST seed (HistoricalSent still false) ----
        frames.Clear();
        var m3 = NewManager(frames);
        Subscribe(m3);
        var r3 = NinjaTrader.Data.BarsRequest.Created.Last();
        r3.Bars = MakeBars(0); // t=0 <= watermark 0 -> dedup-all on the FIRST seed
        r3.FireRequest();
        Check(!frames.Any(f => f.Item1 == "bars_historical"), "S3 dedup-first seed: emits no historical");
        bu = frames.Count(f => f.Item1 == "bar_update");
        r3.Bars = MakeBars(0, fakeNow);
        r3.FireUpdate(1, 1);
        Check(frames.Count(f => f.Item1 == "bar_update") > bu, "S3 dedup-first seed readiness: later live bar emits");

        // ---- S4: REAL OnConnectionReconnected path (the incident path) ----
        frames.Clear();
        var m4 = NewManager(frames);
        Subscribe(m4);
        var r4a = NinjaTrader.Data.BarsRequest.Created.Last();
        fakeNow = 1_700_000_000_000L;
        long bar1 = fakeNow - 60_000;
        r4a.Bars = MakeBars(bar1);
        r4a.FireRequest();
        Check(frames.Any(f => f.Item1 == "bars_historical"), "S4 normal seed emits");
        m4.GetFeedFreshness(out t, out long a0, out p, out tf, out s);
        int createdBefore = NinjaTrader.Data.BarsRequest.Created.Count;
        Advance(2000);
        m4.OnConnectionReconnected(); // new BarsRequest, watermark PRESERVED = bar1
        Check(NinjaTrader.Data.BarsRequest.Created.Count > createdBefore, "S4 reconnect creates a new BarsRequest");
        var r4b = NinjaTrader.Data.BarsRequest.Created.Last();
        int hist4 = frames.Count(f => f.Item1 == "bars_historical");
        r4b.Bars = MakeBars(bar1); // delayed feed re-returns the SAME old bar
        r4b.FireRequest();
        Check(frames.Count(f => f.Item1 == "bars_historical") == hist4, "S4 reconnect dedup-empty: no duplicate historical");
        m4.GetFeedFreshness(out t, out a, out p, out tf, out s);
        Check(a == 0 && t == 0, "S4 reconnect dedup-empty: fresh entry carries NO false arrival/freshness");
        bu = frames.Count(f => f.Item1 == "bar_update");
        Advance(1000);
        long newbar = fakeNow;
        r4b.Bars = MakeBars(bar1, newbar);
        r4b.FireUpdate(1, 1);
        Check(frames.Count(f => f.Item1 == "bar_update") > bu, "S4 reconnect recovery: later live bar emits after dedup-empty seed");

        // ---- S5: watchdog - dead empty seed eligible for BOUNDED recovery ----
        frames.Clear();
        var m5 = NewManager(frames);
        fakeNow = 1_700_000_000_000L; // BEFORE subscribe so SubscribedAtUtcMs is deterministic
        Subscribe(m5);
        var r5 = NinjaTrader.Data.BarsRequest.Created.Last();
        r5.Bars = new Bars();
        r5.FireRequest(); // empty seed: HistoricalSent=true, LiveUpdateSeen=false
        int recreates = 0;
        for (int i = 0; i < 4; i++)
        {
            Advance(20_001); // past FAST_STALL_MS
            int before = NinjaTrader.Data.BarsRequest.Created.Count;
            m5.TickForTest();
            if (NinjaTrader.Data.BarsRequest.Created.Count > before)
            {
                recreates++;
                // Complete the RECREATED request with EMPTY history so it is
                // seeded (HistoricalSent=true, LiveUpdateSeen=false) and the
                // watchdog counts it dead on the next tick — the cap must then
                // stop the loop, not a skipped unseeded entry.
                var rn = NinjaTrader.Data.BarsRequest.Created.Last();
                rn.Bars = new Bars();
                rn.FireRequest();
            }
        }
        Check(recreates == 3, "S5 fast-guard reaches EXACTLY 3 recreates (no 4th after cap)");

        // ---- S6: watchdog - minArrival backstop independent of oldest market-time entry ----
        frames.Clear();
        var m6 = NewManager(frames);
        fakeNow = 1_700_000_000_000L; // T0, BEFORE subscribe
        Subscribe(m6, "5m"); // entry B
        var r6b = NinjaTrader.Data.BarsRequest.Created.Last();
        long bMarket = fakeNow; // B's newest market time (LATER than A's)
        r6b.Bars = MakeBars(bMarket - 1000);
        r6b.FireRequest();
        r6b.Bars = MakeBars(bMarket - 1000, bMarket);
        r6b.FireUpdate(1, 1); // B live: market = T0, arrival = T0 (OLD arrival)
        long bArrival = fakeNow;
        Advance(4_500_001); // 75 min+ → T1
        Subscribe(m6, "1m"); // entry A
        var r6a = NinjaTrader.Data.BarsRequest.Created.Last();
        long aMarket = 1_700_000_000_000L - 3_600_000; // A market STRICTLY OLDER than B (T0-60min)
        r6a.Bars = MakeBars(aMarket - 1000);
        r6a.FireRequest();
        r6a.Bars = MakeBars(aMarket - 1000, aMarket);
        r6a.FireUpdate(1, 1); // A live: market = T0-60min (OLDEST), arrival = T1 (LATER)

        // Assert the ordering BEFORE ticking: A has the oldest MARKET, B has the
        // oldest ARRIVAL. The backstop must key on B's arrival, not A's.
        var samples = m6.SampleEntriesForTest();
        var aEntry = samples.First(x => x.Key == "MNQ|1M");
        var bEntry = samples.First(x => x.Key == "MNQ|5M");
        Check(aEntry.MarketMs < bEntry.MarketMs, "S6 setup: A (1m) has the OLDEST market time");
        Check(bEntry.ArrivalMs < aEntry.ArrivalMs, "S6 setup: B (5m) has the OLDEST arrival");

        int beforeBackstop = NinjaTrader.Data.BarsRequest.Created.Count;
        m6.TickForTest();
        Check(NinjaTrader.Data.BarsRequest.Created.Count > beforeBackstop,
              "S6 backstop: minArrival (not oldest-market arrival) drives the 75-min recreate");

        // ================================================================
        // CONNECTED GATE (AddOn 2026-12-05-a) — fix/nt8-autostart-1205
        // ================================================================
        GatePins();
        RollPins();

        Console.WriteLine(failures == 0 ? "ALL PASS" : failures + " FAILURE(S)");
        return failures == 0 ? 0 : 1;
    }
}
