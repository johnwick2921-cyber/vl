// Real NT8 account (2026-11-29) — pins on the PRODUCTION ninjascript/VLRealAccountAuth.cs.
// Run (Windows .NET 9 SDK, from WSL), building into a temp dir:
//   dotnet.exe run --project <win path>\RealAuthHarness.csproj -c Release
using System;
using System.Collections.Generic;
using NinjaTrader.NinjaScript.AddOns;

static class Program
{
    static int _pass = 0, _fail = 0;

    static Dictionary<string, object> Json(string s) => (Dictionary<string, object>)new JsonParser(s).Parse();

    static int Main()
    {
        Func<string, bool> holdsNothing = n => false;

        // ---- fail closed: a new (restarted) AddOn holds nothing ----
        var a = new VLRealAccountAuth();
        Eq("empty: no entry", false, a.AllowsEntry("LTE1"));
        Eq("empty: no exit", false, a.AllowsExit("LTE1"));
        Eq("empty: not streamed", false, a.Contains("LTE1"));

        // ---- parse + replace ----
        long seq; List<VLRealAccountAuthEntry> list; string err;
        bool ok = VLRealAccountAuth.TryParse(Json("{\"seq\":3,\"accounts\":[{\"account\":\"LTE1\",\"trader_id\":\"t1\",\"entries\":true,\"max_qty\":1}]}"), out seq, out list, out err);
        Eq("parse ok", true, ok);
        Eq("parse seq", 3L, seq);
        var acked = a.Replace(seq, list, holdsNothing);
        Eq("ack names the set", "LTE1", string.Join(",", acked));
        Eq("entry allowed", true, a.AllowsEntry("LTE1"));
        Eq("exit allowed", true, a.AllowsExit("LTE1"));
        Eq("streamed", true, a.Contains("LTE1"));
        Eq("max qty", 1, a.MaxQty("LTE1"));
        Eq("other account: no entry", false, a.AllowsEntry("LTE2"));
        Eq("case matters (exact name)", false, a.AllowsEntry("lte1"));

        // ---- the second wall ----
        Eq("wall ok", null, a.CheckEntry("LTE1", 1, 29000.0, true));
        Has("wall: no stop", "stop", a.CheckEntry("LTE1", 1, 0.0, true));
        Has("wall: qty over max_qty", "max_qty", a.CheckEntry("LTE1", 2, 29000.0, true));
        Has("wall: qty zero", "qty", a.CheckEntry("LTE1", 0, 29000.0, true));
        Has("wall: account not flat", "flat", a.CheckEntry("LTE1", 1, 29000.0, false));
        Has("wall: not authorised", "not authorised", a.CheckEntry("LTE2", 1, 29000.0, true));

        // ---- exits only ----
        VLRealAccountAuth.TryParse(Json("{\"seq\":4,\"accounts\":[{\"account\":\"LTE1\",\"trader_id\":\"t1\",\"entries\":false,\"max_qty\":1}]}"), out seq, out list, out err);
        a.Replace(seq, list, holdsNothing);
        Eq("exits only: no entry", false, a.AllowsEntry("LTE1"));
        Eq("exits only: exit", true, a.AllowsExit("LTE1"));
        Has("exits only: wall refuses", "exits only", a.CheckEntry("LTE1", 1, 29000.0, true));

        // ---- revoke (empty list): exits kept while the account still holds ----
        VLRealAccountAuth.TryParse(Json("{\"seq\":5,\"accounts\":[]}"), out seq, out list, out err);
        acked = a.Replace(seq, list, n => n == "LTE1");
        Eq("revoke ack is the sent set (empty)", "", string.Join(",", acked));
        Eq("revoke while holding: exit kept", true, a.AllowsExit("LTE1"));
        Eq("revoke while holding: still streamed", true, a.Contains("LTE1"));
        Eq("revoke while holding: no entry", false, a.AllowsEntry("LTE1"));
        VLRealAccountAuth.TryParse(Json("{\"seq\":6,\"accounts\":[]}"), out seq, out list, out err);
        a.Replace(seq, list, holdsNothing);
        Eq("revoke when flat: exit gone", false, a.AllowsExit("LTE1"));
        Eq("revoke when flat: not streamed", false, a.Contains("LTE1"));

        // ---- on the SAME connection an older seq never replaces a newer set (a new
        //      connection resets the floor: see the restarted-bot pins below) ----
        VLRealAccountAuth.TryParse(Json("{\"seq\":9,\"accounts\":[{\"account\":\"LTE1\",\"trader_id\":\"t1\",\"entries\":true,\"max_qty\":1}]}"), out seq, out list, out err);
        a.Replace(seq, list, holdsNothing);
        VLRealAccountAuth.TryParse(Json("{\"seq\":8,\"accounts\":[]}"), out seq, out list, out err);
        var stale = a.Replace(seq, list, holdsNothing);
        Eq("stale seq refused (null ack)", true, stale == null);
        Eq("stale seq: set unchanged", true, a.AllowsEntry("LTE1"));

        // ---- malformed payloads are refused and change nothing ----
        Eq("no seq", false, VLRealAccountAuth.TryParse(Json("{\"accounts\":[]}"), out seq, out list, out err));
        Eq("no accounts", false, VLRealAccountAuth.TryParse(Json("{\"seq\":1}"), out seq, out list, out err));
        Eq("empty name", false, VLRealAccountAuth.TryParse(Json("{\"seq\":1,\"accounts\":[{\"account\":\"\",\"trader_id\":\"t\",\"entries\":true,\"max_qty\":1}]}"), out seq, out list, out err));
        Eq("no trader", false, VLRealAccountAuth.TryParse(Json("{\"seq\":1,\"accounts\":[{\"account\":\"X\",\"entries\":true,\"max_qty\":1}]}"), out seq, out list, out err));
        Eq("duplicate account", false, VLRealAccountAuth.TryParse(Json("{\"seq\":1,\"accounts\":[{\"account\":\"X\",\"trader_id\":\"t\",\"entries\":true,\"max_qty\":1},{\"account\":\"X\",\"trader_id\":\"u\",\"entries\":true,\"max_qty\":1}]}"), out seq, out list, out err));
        Eq("entries not a bool", false, VLRealAccountAuth.TryParse(Json("{\"seq\":1,\"accounts\":[{\"account\":\"X\",\"trader_id\":\"t\",\"entries\":\"yes\",\"max_qty\":1}]}"), out seq, out list, out err));
        Eq("max_qty 0 → no entries", true, VLRealAccountAuth.TryParse(Json("{\"seq\":10,\"accounts\":[{\"account\":\"X\",\"trader_id\":\"t\",\"entries\":true,\"max_qty\":0}]}"), out seq, out list, out err));
        var b = new VLRealAccountAuth();
        b.Replace(seq, list, holdsNothing);
        Eq("max_qty 0 → entry refused", false, b.AllowsEntry("X"));

        // ---- P2-1 (review 2026-11-29): a RESTARTED BOT (NT8 kept running) ----
        // The old bot process sent a large seq; the new process starts its own
        // seq. Each new TCP connection resets ONLY the seq floor: the new
        // process's set (incl. entries=false = Stop) is accepted and acked, and
        // the map is kept so retained exit rights survive the reconnect.
        var r = new VLRealAccountAuth();
        VLRealAccountAuth.TryParse(Json("{\"seq\":1800000000000000000,\"accounts\":[{\"account\":\"LTE1\",\"trader_id\":\"t1\",\"entries\":true,\"max_qty\":1}]}"), out seq, out list, out err);
        Eq("clock-seeded seq parses as a whole number", 1800000000000000000L, seq);
        r.Replace(seq, list, holdsNothing);
        Eq("old process: entries on", true, r.AllowsEntry("LTE1"));
        VLRealAccountAuth.TryParse(Json("{\"seq\":7,\"accounts\":[{\"account\":\"LTE1\",\"trader_id\":\"t1\",\"entries\":false,\"max_qty\":1}]}"), out seq, out list, out err);
        Eq("same connection: an older seq is still refused", true, r.Replace(seq, list, holdsNothing) == null);
        r.ResetSeqFloor(); // a new TCP connection
        Eq("reset keeps the map (exits) until Go re-sends", true, r.AllowsExit("LTE1"));
        var ack2 = r.Replace(seq, list, holdsNothing);
        Eq("new connection: the restarted bot's LOWER seq is accepted (acked)", true, ack2 != null && string.Join(",", ack2) == "LTE1");
        Eq("new connection: Stop (entries=false) reaches the AddOn", false, r.AllowsEntry("LTE1"));
        Eq("new connection: exits kept", true, r.AllowsExit("LTE1"));
        Eq("new connection: the seq floor is the new process's", 7L, r.Seq);
        var q = new VLRealAccountAuth();
        VLRealAccountAuth.TryParse(Json("{\"seq\":900,\"accounts\":[{\"account\":\"LTE1\",\"trader_id\":\"t1\",\"entries\":true,\"max_qty\":1}]}"), out seq, out list, out err);
        q.Replace(seq, list, holdsNothing);
        q.ResetSeqFloor();
        VLRealAccountAuth.TryParse(Json("{\"seq\":2,\"accounts\":[]}"), out seq, out list, out err);
        Eq("new connection: revoke accepted", true, q.Replace(seq, list, n => n == "LTE1") != null);
        Eq("retained exit rights survive the reconnect while holding", true, q.AllowsExit("LTE1"));
        Eq("retained: no entry", false, q.AllowsEntry("LTE1"));

        // ---- P2-2: entries off → the AddOn cancels that account's RESTING entries ----
        Eq("cancel: real account, entries off", true, q.ShouldCancelRestingEntry("LTE1", false));
        Eq("cancel: real account not in the set", true, q.ShouldCancelRestingEntry("LTE9", false));
        Eq("cancel: SIM entries are never touched", false, q.ShouldCancelRestingEntry("Sim101", true));
        var e1 = new VLRealAccountAuth();
        VLRealAccountAuth.TryParse(Json("{\"seq\":1,\"accounts\":[{\"account\":\"LTE1\",\"trader_id\":\"t1\",\"entries\":true,\"max_qty\":1}]}"), out seq, out list, out err);
        e1.Replace(seq, list, holdsNothing);
        Eq("cancel: entries on → resting entry kept", false, e1.ShouldCancelRestingEntry("LTE1", false));

        // ---- P2-3: protective stop on a real account is REDUCE-ONLY ----
        Eq("stop: qty = held, nothing working", null, VLRealAccountAuth.CheckProtectiveStop(1, 1, true, 0));
        Has("stop: qty over held", "reduce-only", VLRealAccountAuth.CheckProtectiveStop(2, 1, true, 0));
        Has("stop: no position", "no position", VLRealAccountAuth.CheckProtectiveStop(1, 0, true, 0));
        Has("stop: wrong side", "no position", VLRealAccountAuth.CheckProtectiveStop(1, 1, false, 0));
        Has("stop: already covered by a working stop", "reduce-only", VLRealAccountAuth.CheckProtectiveStop(1, 1, true, 1));
        Has("stop: qty + working over held", "reduce-only", VLRealAccountAuth.CheckProtectiveStop(2, 2, true, 1));
        Eq("stop: needed stop for the uncovered part passes", null, VLRealAccountAuth.CheckProtectiveStop(1, 2, true, 1));
        Eq("stop: needed stop for the whole position passes", null, VLRealAccountAuth.CheckProtectiveStop(2, 2, true, 0));
        Has("stop: zero qty", "qty", VLRealAccountAuth.CheckProtectiveStop(0, 1, true, 0));

        Console.WriteLine($"pins: {_pass} PASS, {_fail} FAIL");
        return _fail == 0 ? 0 : 1;
    }

    static void Eq<T>(string name, T want, T got)
    {
        bool ok = EqualityComparer<T>.Default.Equals(want, got);
        Report(name, ok, ok ? "" : $"want {want} got {got}");
    }

    static void Has(string name, string want, string got)
    {
        bool ok = got != null && got.IndexOf(want, StringComparison.OrdinalIgnoreCase) >= 0;
        Report(name, ok, ok ? "" : $"want reason containing '{want}', got '{got}'");
    }

    static void Report(string name, bool ok, string why)
    {
        if (ok) { _pass++; Console.WriteLine("PASS " + name); }
        else { _fail++; Console.WriteLine("FAIL " + name + " — " + why); }
    }
}
