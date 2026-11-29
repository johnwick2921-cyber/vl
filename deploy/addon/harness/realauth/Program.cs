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

        // ---- an older seq never replaces a newer set ----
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
