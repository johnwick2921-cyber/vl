// CONTRACT ROLL (AddOn 2026-12-07-a, fix/contract-roll-1207) — pins on the
// PRODUCTION ninjascript/VLContractRoll.cs: the entry refusal, the exit / close /
// protective-stop contract choice, the front-month-move trigger and the reading
// of NT8's rollover table (the MNQ rows below are NT8's own table, read from
// NinjaTrader.sqlite MasterInstruments.UserData on 2026-12-07).
// Run (Windows .NET 9 SDK, from WSL), building into a temp dir:
//   dotnet.exe run --project <win path>\ContractRollHarness.csproj -c Release
using System;
using System.Collections.Generic;
using NinjaTrader.NinjaScript.AddOns;

static class Program
{
    static int _pass = 0, _fail = 0;

    static int Main()
    {
        // ---- E: ENTRY — frame contract, NT8 front month, this AddOn's bars ----
        Eq("E1 all agree: place", null, VLContractRoll.EntryRefusal("MNQ 12-26", "MNQ 12-26", "MNQ 12-26"));
        Has("E2 NT8 rolled, bot still on Dec: refuse", "front month is MNQ 03-27", VLContractRoll.EntryRefusal("MNQ 12-26", "MNQ 03-27", "MNQ 12-26"));
        Has("E3 older Go (no contract), NT8 rolled, bars still Dec: refuse", "bars are on MNQ 12-26", VLContractRoll.EntryRefusal("", "MNQ 03-27", "MNQ 12-26"));
        Eq("E4 older Go, no bars subscription here, front known: place (back-compat)", null, VLContractRoll.EntryRefusal("", "MNQ 12-26", ""));
        Eq("E4b older Go (null contract), bars agree: place", null, VLContractRoll.EntryRefusal(null, "MNQ 12-26", "MNQ 12-26"));
        Has("E5 bot already on Mar, this AddOn's bars still Dec: refuse", "bars are on MNQ 12-26", VLContractRoll.EntryRefusal("MNQ 03-27", "MNQ 03-27", "MNQ 12-26"));
        Has("E6 front month unresolved: refuse", "unresolved", VLContractRoll.EntryRefusal("MNQ 12-26", "", "MNQ 12-26"));
        Has("E7 bot on Mar, NT8 still Dec: refuse", "front month is MNQ 12-26", VLContractRoll.EntryRefusal("MNQ 03-27", "MNQ 12-26", "MNQ 12-26"));
        Eq("E8 case/space-insensitive names", null, VLContractRoll.EntryRefusal(" mnq 12-26", "MNQ 12-26", "MNQ 12-26 "));

        // ---- C: CLOSE — what the account holds, never the front month ----
        Eq("C1 Dec held after NT8 rolled to Mar: close Dec", "MNQ 12-26", J(VLContractRoll.CloseContracts(L("MNQ 12-26"), L(), "MNQ 03-27")));
        Eq("C2 flat, a Dec working order: close (cancel) Dec", "MNQ 12-26", J(VLContractRoll.CloseContracts(L(), L("MNQ 12-26"), "MNQ 03-27")));
        Eq("C3 nothing held or working: front month (legacy)", "MNQ 03-27", J(VLContractRoll.CloseContracts(L(), L(), "MNQ 03-27")));
        Eq("C4 Dec AND Mar held: both, held order", "MNQ 12-26,MNQ 03-27", J(VLContractRoll.CloseContracts(L("MNQ 12-26", "MNQ 03-27"), L("MNQ 03-27"), "MNQ 03-27")));
        Eq("C5 duplicates collapse", "MNQ 12-26", J(VLContractRoll.CloseContracts(L("MNQ 12-26", "mnq 12-26"), L("MNQ 12-26"), "MNQ 12-26")));
        Eq("C6 nothing and no front: empty (caller refuses loudly)", "", J(VLContractRoll.CloseContracts(L(), L(), "")));
        Eq("L1 limit exit on the one held contract", "MNQ 12-26", VLContractRoll.LimitExitContract(L("MNQ 12-26")));
        Eq("L2 two held months: no limit (market flatten of both)", "", VLContractRoll.LimitExitContract(L("MNQ 12-26", "MNQ 03-27")));

        // ---- S: PROTECTIVE STOP — on the held contract and side ----
        var dec = new DateTime(2026, 12, 1); var mar = new DateTime(2027, 3, 1);
        string why;
        Eq("S1 Dec long held, NT8 on Mar: stop on Dec", "MNQ 12-26",
           VLContractRoll.ProtectiveStopContract(new List<VLHeldContract> { new VLHeldContract("MNQ 12-26", true, 5, dec) }, true, 5, "MNQ 03-27", out why));
        Eq("S2 nothing held: front month (legacy)", "MNQ 03-27",
           VLContractRoll.ProtectiveStopContract(new List<VLHeldContract>(), true, 5, "MNQ 03-27", out why));
        Eq("S3 held only on the opposite side: none", "",
           VLContractRoll.ProtectiveStopContract(new List<VLHeldContract> { new VLHeldContract("MNQ 12-26", false, 5, dec) }, true, 5, "MNQ 03-27", out why));
        Has("S3 says why", "opposite side", why);
        var two = new List<VLHeldContract> { new VLHeldContract("MNQ 12-26", true, 2, dec), new VLHeldContract("MNQ 03-27", true, 1, mar) };
        Eq("S4 two long months, qty 1 matches Mar", "MNQ 03-27", VLContractRoll.ProtectiveStopContract(two, true, 1, "MNQ 03-27", out why));
        Eq("S5 two long months, no qty match: the older (Dec)", "MNQ 12-26", VLContractRoll.ProtectiveStopContract(two, true, 5, "MNQ 03-27", out why));
        Eq("S6 short held, short stop wanted", "MNQ 12-26",
           VLContractRoll.ProtectiveStopContract(new List<VLHeldContract> { new VLHeldContract("MNQ 12-26", false, 3, dec) }, false, 3, "MNQ 03-27", out why));
        // audit-fix R3 F6: a FAILED positions read (null) is not "nothing held" —
        // the stop for a December position must never go on March.
        Eq("S7 positions read FAILED: no stop on the front month", "",
           VLContractRoll.ProtectiveStopContract(null, true, 5, "MNQ 03-27", out why));
        Has("S7 says the read failed and Go retries", "could not be read", why);
        Eq("C7 positions read FAILED: close refused (not the front month)", "", J(VLContractRoll.CloseContractsOrRefuse(null, L(), "MNQ 03-27", out why)));
        Has("C7 says why", "could not be read", why);
        Eq("C8 nothing held, working-order read FAILED: refused", "", J(VLContractRoll.CloseContractsOrRefuse(L(), null, "MNQ 03-27", out why)));
        Has("C8 says why", "working orders could not be read", why);
        Eq("C9 Dec held, working-order read FAILED: close the held Dec", "MNQ 12-26", J(VLContractRoll.CloseContractsOrRefuse(L("MNQ 12-26"), null, "MNQ 03-27", out why)));
        Eq("C10 reads OK, nothing held/working: front month (legacy)", "MNQ 03-27", J(VLContractRoll.CloseContractsOrRefuse(L(), L(), "MNQ 03-27", out why)));

        // ---- F: front-month move (the watchdog rebuild trigger) ----
        Eq("F1 moved", true, VLContractRoll.FrontMonthMoved("MNQ 12-26", "MNQ 03-27"));
        Eq("F2 same", false, VLContractRoll.FrontMonthMoved("MNQ 12-26", "MNQ 12-26"));
        Eq("F3 front unknown: no rebuild", false, VLContractRoll.FrontMonthMoved("MNQ 12-26", null));
        Eq("F4 nothing subscribed: no rebuild", false, VLContractRoll.FrontMonthMoved("", "MNQ 03-27"));
        // audit-fix R3 F3: only NT8's OWN front month triggers the rebuild.
        Eq("F5 NT8's table moved: roll", true, VLContractRoll.RollTrigger("MNQ 12-26", "MNQ 03-27", "rolling->MNQ 03-27"));
        Eq("F6 date-rule fallback names March on Thu 12-10: NOT a roll", false, VLContractRoll.RollTrigger("MNQ 12-26", "MNQ 03-27", "date-rule-fallback"));
        Eq("F7 unknown source: NOT a roll", false, VLContractRoll.RollTrigger("MNQ 12-26", "MNQ 03-27", null));
        Eq("F8 bare 'rolling' is NT8's", true, VLContractRoll.FromNT8Table("rolling"));

        // ---- R: NT8's rollover table (MNQ rows from NinjaTrader.sqlite, 2026-12-07) ----
        var rows = new List<VLRolloverRow>
        {
            new VLRolloverRow(new DateTime(2026, 6, 1),  new DateTime(2026, 3, 16)),
            new VLRolloverRow(new DateTime(2026, 9, 1),  new DateTime(2026, 6, 12)),
            new VLRolloverRow(new DateTime(2026, 12, 1), new DateTime(2026, 9, 14)),
            new VLRolloverRow(new DateTime(2027, 6, 1),  new DateTime(2027, 3, 9)),   // out of order on purpose
            new VLRolloverRow(new DateTime(2027, 3, 1),  new DateTime(2026, 12, 14)),
        };
        VLRolloverRow next;
        Eq("R1 front Dec 26: next is Mar 27", true, VLContractRoll.NextRollover(rows, dec, out next));
        Eq("R1 next contract", "MNQ 03-27", VLContractRoll.ContractNameFor("MNQ", next.ContractMonth));
        Eq("R1 NT8 switch date 2026-12-14", "2026-12-14", next.Date.ToString("yyyy-MM-dd"));
        Eq("R2 front Mar 27: next is Jun 27 on 2027-03-09", true, VLContractRoll.NextRollover(rows, mar, out next) && next.Date == new DateTime(2027, 3, 9));
        Eq("R3 no later month: false", false, VLContractRoll.NextRollover(rows, new DateTime(2027, 6, 1), out next));
        Eq("R4 empty table: false", false, VLContractRoll.NextRollover(new List<VLRolloverRow>(), dec, out next));
        Eq("N1 name", "MNQ 03-27", VLContractRoll.ContractNameFor("MNQ", new DateTime(2027, 3, 1)));
        TimeZoneInfo ct = null;
        try { ct = TimeZoneInfo.FindSystemTimeZoneById("Central Standard Time"); } catch { }
        if (ct == null) { try { ct = TimeZoneInfo.FindSystemTimeZoneById("America/Chicago"); } catch { } }
        Eq("T1 2026-12-14 local midnight CT = 06:00Z", 1797228000000L, VLContractRoll.RollDateEpochMs(new DateTime(2026, 12, 14), ct));
        Eq("T2 2026-06-12 local midnight CDT = 05:00Z", 1781240400000L, VLContractRoll.RollDateEpochMs(new DateTime(2026, 6, 12), ct));

        // ---- B: audit-fix R3 F2 — modify_bracket on RESTORED orders (no in-memory
        // bracket after a restart). Short 5 as 2/1/2, leg 1 filled: the book holds legs 2
        // and 3 (GTC, restored), each pair in its own OCO group. ----
        const string bsig = "ab0a0471";
        var book = new List<VLOrderRow>
        {
            new VLOrderRow(bsig + "-sl2", bsig + "-exit2", true),  // 0
            new VLOrderRow(bsig + "-tp2", bsig + "-exit2", true),  // 1
            new VLOrderRow(bsig + "-sl3", bsig + "-exit3", true),  // 2
            new VLOrderRow(bsig + "-tp3", bsig + "-exit3", true),  // 3
            new VLOrderRow(bsig + "-tp",  bsig + "-exit",  false), // 4 leg 1's TP, filled (terminal)
            new VLOrderRow("16a2f7d8-sl", "16a2f7d8-exit", true),// 5 another position's stop
        };
        var bsl = new List<int>(); var btp = new List<int>();
        Eq("B1 leg 2 TP through the market: allowed", null, VLBracketRecovery.SelectRestoredLegOrders(book, bsig, 2, false, true, bsl, btp));
        Eq("B1 exactly leg 2's TP changes (the runner's -sl3/-tp3 untouched)", "1|", string.Join(",", btp) + "|" + string.Join(",", bsl));
        bsl.Clear(); btp.Clear();
        Eq("B2 leg 3 stop move: exactly -sl3", null, VLBracketRecovery.SelectRestoredLegOrders(book, bsig, 3, true, false, bsl, btp));
        Eq("B2 rows", "|2", string.Join(",", btp) + "|" + string.Join(",", bsl));
        bsl.Clear(); btp.Clear();
        Has("B3 leg 1 (filled, nothing live): refused", "no live order", VLBracketRecovery.SelectRestoredLegOrders(book, bsig, 1, false, true, bsl, btp));
        var noPartner = new List<VLOrderRow> { new VLOrderRow(bsig + "-tp2", bsig + "-exit2", true), new VLOrderRow(bsig + "-sl2", bsig + "-exit2", false) };
        bsl.Clear(); btp.Clear();
        Has("B4 TP with its stop NOT live: refused (the stop would outlive the leg)", "SAME OCO group", VLBracketRecovery.SelectRestoredLegOrders(noPartner, bsig, 2, false, true, bsl, btp));
        var otherOco = new List<VLOrderRow> { new VLOrderRow(bsig + "-tp2", "x", true), new VLOrderRow(bsig + "-sl2", "y", true) };
        bsl.Clear(); btp.Clear();
        Has("B5 TP and stop in different OCO groups: refused", "SAME OCO group", VLBracketRecovery.SelectRestoredLegOrders(otherOco, bsig, 2, false, true, bsl, btp));
        var dup = new List<VLOrderRow> { new VLOrderRow(bsig + "-tp2", "g", true), new VLOrderRow(bsig + "-tp2", "g", true), new VLOrderRow(bsig + "-sl2", "g", true) };
        bsl.Clear(); btp.Clear();
        Has("B6 two live orders of one name: refused", "ambiguous", VLBracketRecovery.SelectRestoredLegOrders(dup, bsig, 2, false, true, bsl, btp));
        bsl.Clear(); btp.Clear();
        Eq("B7 leg 0 (single bracket -sl/-tp): allowed", null, VLBracketRecovery.SelectRestoredLegOrders(
            new List<VLOrderRow> { new VLOrderRow(bsig + "-sl", "e", true), new VLOrderRow(bsig + "-tp", "e", true) }, bsig, 0, false, true, bsl, btp));
        Eq("B7 only the TP", "1|", string.Join(",", btp) + "|" + string.Join(",", bsl));
        bsl.Clear(); btp.Clear();
        Has("B8 another signal's orders never match", "no live order", VLBracketRecovery.SelectRestoredLegOrders(book, "16a2f7d8x", 1, true, true, bsl, btp));
        // B9/B10 — audit-fix R4 G7 (reviewer mutant O4, leg 0 visiting only leg 1, survived
        // B1-B8): leg 0 = EVERY leg. A 3-pair book restored after a restart, each pair in
        // its own OCO group; a new stop for leg 0 moves all three stops.
        var three = new List<VLOrderRow>
        {
            new VLOrderRow(bsig + "-sl",  bsig + "-exit",  true), // 0
            new VLOrderRow(bsig + "-tp",  bsig + "-exit",  true), // 1
            new VLOrderRow(bsig + "-sl2", bsig + "-exit2", true), // 2
            new VLOrderRow(bsig + "-tp2", bsig + "-exit2", true), // 3
            new VLOrderRow(bsig + "-sl3", bsig + "-exit3", true), // 4
            new VLOrderRow(bsig + "-tp3", bsig + "-exit3", true), // 5
        };
        bsl.Clear(); btp.Clear();
        Eq("B9 leg 0 new stop over three restored pairs: allowed", null, VLBracketRecovery.SelectRestoredLegOrders(three, bsig, 0, true, false, bsl, btp));
        Eq("B9 all three stops selected (-sl, -sl2, -sl3), no TP", "|0,2,4", string.Join(",", btp) + "|" + string.Join(",", bsl));
        // B10: leg 0 TP re-price with leg 2's stop MISSING (filled/cancelled): refused —
        // leg 2's TP would stand without its OCO partner.
        var noSl2 = new List<VLOrderRow>
        {
            new VLOrderRow(bsig + "-sl",  bsig + "-exit",  true),
            new VLOrderRow(bsig + "-tp",  bsig + "-exit",  true),
            new VLOrderRow(bsig + "-sl2", bsig + "-exit2", false),
            new VLOrderRow(bsig + "-tp2", bsig + "-exit2", true),
            new VLOrderRow(bsig + "-sl3", bsig + "-exit3", true),
            new VLOrderRow(bsig + "-tp3", bsig + "-exit3", true),
        };
        bsl.Clear(); btp.Clear();
        Has("B10 leg 0 TP re-price, leg 2's stop missing: refused", "leg 2 of " + bsig, VLBracketRecovery.SelectRestoredLegOrders(noSl2, bsig, 0, false, true, bsl, btp));

        // ---- H: audit-fix R4 G2 — which orders make an account worth hooking after a restart ----
        Eq("H1 -sl", true, VLBracketRecovery.IsVLExitOrderName("ab0a0471-sl"));
        Eq("H2 -tp3", true, VLBracketRecovery.IsVLExitOrderName("ab0a0471-tp3"));
        Eq("H3 -sl2", true, VLBracketRecovery.IsVLExitOrderName("ab0a0471-sl2"));
        Eq("H4 an entry (no suffix) is not an exit", false, VLBracketRecovery.IsVLExitOrderName("ab0a0471"));
        Eq("H5 a Flatten's Close is not a bracket exit", false, VLBracketRecovery.IsVLExitOrderName("Close"));
        Eq("H6 a bare suffix names nothing", false, VLBracketRecovery.IsVLExitOrderName("-sl"));
        Eq("H7 null", false, VLBracketRecovery.IsVLExitOrderName(null));
        Eq("H8 a limit exit (-lx) is not a bracket order", false, VLBracketRecovery.IsVLExitOrderName("ab0a0471-lx"));

        // ---- F: audit-fix R4 G5 — the receipt's leg-wide cumulative exit fills ----
        var legBook = new List<VLLegFill>
        {
            new VLLegFill(bsig + "-tp", 1),   // TP part-filled 1, then cancelled by the stop's fill (OCO)
            new VLLegFill(bsig + "-sl", 2),   // the stop, cut to 2 by OCO, Filled 2 (this event)
            new VLLegFill(bsig + "-sl2", 1),  // another leg: never counted
            new VLLegFill("16a2f7d8-tp", 3),  // another signal: never counted
        };
        Eq("F1 TP part 1 + stop Filled 2: the leg's exits are 3", 3, VLBracketRecovery.LegFilledQty(legBook, bsig + "-sl"));
        Eq("F2 the same from the TP's side", 3, VLBracketRecovery.LegFilledQty(legBook, bsig + "-tp"));
        Eq("F3 leg 2's own orders only", 1, VLBracketRecovery.LegFilledQty(legBook, bsig + "-sl2"));
        Eq("F4 TP Filled 1 of 3, stop live with nothing filled: 1", 1, VLBracketRecovery.LegFilledQty(
            new List<VLLegFill> { new VLLegFill(bsig + "-tp3", 1), new VLLegFill(bsig + "-sl3", 0) }, bsig + "-tp3"));
        Eq("F5 not a bracket exit (a Flatten's Close): 0 — the receipt omits the field", 0, VLBracketRecovery.LegFilledQty(legBook, "Close"));

        // ---- R: audit-fix R4 G1 — a (re)subscribe keeps the ALREADY-named contract unless
        // NT8's own table named the new one (the date-rule fallback never moves the bars) ----
        Eq("R1 fallback, bars on Dec: keep Dec", true, VLContractRoll.KeepNamedContract("MNQ 12-26", "date-rule-fallback"));
        Eq("R2 NT8's table (rolling->…): take it", false, VLContractRoll.KeepNamedContract("MNQ 12-26", "rolling->MNQ 03-27"));
        Eq("R3 nothing named yet: take what Resolve gave", false, VLContractRoll.KeepNamedContract("", "date-rule-fallback"));
        Eq("R4 an unknown source is not NT8's table: keep", true, VLContractRoll.KeepNamedContract("MNQ 12-26", null));

        // ---- W: the wire — an OLDER parser reads a new frame; the new field is just a key ----
        var sig = (Dictionary<string, object>)new JsonParser("{\"type\":\"signal\",\"payload\":{\"symbol\":\"MNQ\",\"side\":\"long\",\"quantity\":1,\"contract\":\"MNQ 12-26\"}}").Parse();
        var pl = (Dictionary<string, object>)sig["payload"];
        Eq("W1 contract parsed as a plain string", "MNQ 12-26", pl["contract"] as string);
        var old = (Dictionary<string, object>)new JsonParser("{\"type\":\"signal\",\"payload\":{\"symbol\":\"MNQ\",\"side\":\"long\",\"quantity\":1}}").Parse();
        Eq("W2 an older Go frame has no contract key", false, ((Dictionary<string, object>)old["payload"]).ContainsKey("contract"));

        Console.WriteLine($"PASS {_pass} FAIL {_fail}");
        return _fail == 0 ? 0 : 1;
    }

    static List<string> L(params string[] s) => new List<string>(s);
    static string J(List<string> l) => string.Join(",", l);
    static void Eq<T>(string name, T want, T got)
    {
        bool ok = EqualityComparer<T>.Default.Equals(want, got);
        if (ok) _pass++; else _fail++;
        Console.WriteLine((ok ? "PASS " : "FAIL ") + name + (ok ? "" : $" — want [{want}] got [{got}]"));
    }
    static void Has(string name, string want, string got)
    {
        bool ok = got != null && got.IndexOf(want, StringComparison.Ordinal) >= 0;
        if (ok) _pass++; else _fail++;
        Console.WriteLine((ok ? "PASS " : "FAIL ") + name + (ok ? "" : $" — want contains [{want}] got [{got ?? "<null>"}]"));
    }
}
