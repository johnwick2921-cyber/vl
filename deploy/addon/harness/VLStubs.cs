// Stub resolution services so HandleBarsSubscribe resolves without the real NT8 DB.
using System;
using NinjaTrader.Cbi;

namespace NinjaTrader.NinjaScript.AddOns
{
    public static class VLContractResolver
    {
        public static string ResolveFrontMonthContract(string symbol) { return symbol; }
    }

    public static class VLInstrumentLookup
    {
        // CONTRACT ROLL harness (2026-12-07-a): the month NT8's front month resolves
        // to (NT8 moves it on its rollover date) and its next-roll answer.
        public static string FrontMonthSuffixForTest = "12-26";
        public static bool NextRollKnownForTest = true;
        // audit-fix R3 F3: how Resolve says it found the front month ("rolling->…" =
        // NT8's own table; "date-rule-fallback" = the AddOn's date rule).
        public static string HowForTest = "rolling->stub";
        public static Instrument Resolve(string symbol, Action<string> logWarn, out string how)
        {
            how = HowForTest;
            return new Instrument
            {
                FullName = symbol + " " + FrontMonthSuffixForTest,
                MasterInstrument = new MasterInstrument { Name = symbol, PointValue = 2.0, TickSize = 0.25 }
            };
        }
        // audit-fix R4 G1: an EXPLICIT contract name ("MNQ 12-26") — the
        // already-named contract a reconnect / re-subscribe keeps on the fallback.
        public static int ResolveNamedCalls = 0;
        public static Instrument ResolveNamed(string contractName, Action<string> logWarn)
        {
            ResolveNamedCalls++;
            if (string.IsNullOrEmpty(contractName)) return null;
            string n = contractName.Trim();
            int sp = n.IndexOf(' ');
            string root = sp > 0 ? n.Substring(0, sp) : n;
            return new Instrument
            {
                FullName = n,
                MasterInstrument = new MasterInstrument { Name = root, PointValue = 2.0, TickSize = 0.25 }
            };
        }
        public static string ContractName(Instrument instrument) { return instrument.FullName; }
        public static bool NextRoll(Instrument instrument, out string nextContract, out long rollAtMs, out string rollDate)
        {
            nextContract = ""; rollAtMs = 0; rollDate = "";
            if (!NextRollKnownForTest || instrument == null) return false;
            nextContract = instrument.MasterInstrument.Name + " 03-27";
            rollAtMs = 1797228000000L; // 2026-12-14 00:00 CT
            rollDate = "2026-12-14";
            return true;
        }
    }
}
