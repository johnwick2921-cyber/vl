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
        public static Instrument Resolve(string symbol, Action<string> logWarn, out string how)
        {
            how = "stub";
            return new Instrument
            {
                FullName = symbol + " " + FrontMonthSuffixForTest,
                MasterInstrument = new MasterInstrument { Name = symbol, PointValue = 2.0, TickSize = 0.25 }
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
