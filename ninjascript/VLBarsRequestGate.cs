// VLBarsRequestGate.cs — the "is NT8 ready to serve a bars request" decision
// (fix/nt8-autostart-1205, AddOn 2026-12-05-a).
//
// INCIDENT 2026-12-05 13:18:20 CT (Update v2026.11.30.1). The updater restarted
// NT8; at 13:18:18 the AddOn connected to the bot and the bot's bars_subscribe
// arrived at once, so VLBarsSubscriptionManager opened MNQ/ES BarsRequests with
// barsBack=2000 while NT8's only data connection ("lucid", Tradovate) was still
// Connecting and NT8's history server was still loading the trading-hours
// templates (HdsClient.ProcessStartupInfo ... TradingHours=4 at 13:18:20.400).
// Twenty milliseconds later NT8 crashed — an UNHANDLED
// ArgumentOutOfRangeException in NinjaTrader.Data.SessionIterator.GetNextSession
// <- BarsSeries.CountTradingDays <- RequestBarsBackSeriesRec, on an NT8
// thread-pool callback. The exception is thrown inside NinjaTrader's own code,
// on its own thread: no try/catch of ours can reach it. The only defence is to
// not ask until NinjaTrader can answer.
//
// THE RULE. A bars request (live subscription, its reconnect rebuild, a history
// pull) may be made only when BOTH hold:
//   1. at least one NT8 connection reports PriceStatus == Connected (a price feed
//      is up — not Connecting, not ConnectionLost, not Disconnected);
//   2. the trading-hours template the request uses is loaded: it resolves and
//      has at least one session (an empty session list is exactly the list
//      SessionIterator.GetNextSession indexed into).
// Anything else is WAIT, with a reason naming what is missing, and the caller
// queues the request and retries on the next connection-status change or on a
// bounded backoff.
//
// This class is PURE — no NinjaTrader types — so the C# harness pins it without
// the NT8 DLLs (the same shape as VLRealAccountAuth).

using System;
using System.Collections.Generic;
using System.Text;

namespace NinjaTrader.NinjaScript.AddOns
{
    /// <summary>One NT8 connection as the gate reads it: its name and its
    /// PriceStatus rendered as the enum name ("Connected", "Connecting", ...).</summary>
    public sealed class VLGateConnection
    {
        public string Name;
        public string PriceStatus;
        public VLGateConnection(string name, string priceStatus) { Name = name; PriceStatus = priceStatus; }
    }

    public static class VLBarsRequestGate
    {
        /// <summary>The PriceStatus a data feed must report before any bars request.</summary>
        public const string Connected = "Connected";

        /// <summary>First retry after a wait (also the settle delay after a status
        /// change: NT8 raises Connected before every subscriber has run).</summary>
        public const int RetryFirstMs = 2000;
        /// <summary>The backoff ceiling: a long outage is re-checked once a minute.</summary>
        public const int RetryMaxMs = 60000;

        /// <summary>
        /// WaitingFor returns null when a bars request may be made NOW, else what it
        /// waits for (logged verbatim). tradingHoursSessions is the session count of
        /// the template the request will use; a negative value means the template
        /// could not be read at all.
        /// </summary>
        public static string WaitingFor(IList<VLGateConnection> connections, int tradingHoursSessions)
        {
            return WaitingFor(connections, tradingHoursSessions, false);
        }

        /// <summary>How long a data connection must have read Connected before a
        /// trading-hours template that STILL cannot be read stops blocking: an NT8
        /// without the "CME US Index Futures ETH" template must not lose its bars
        /// for ever — the request then uses the instrument's own hours, exactly as
        /// before this gate. NT8's history server finishes loading the templates
        /// while the connection is still Connecting (13:18:20.400 on 2026-12-05),
        /// so two minutes after Connected is far past that window.</summary>
        public const long TradingHoursGraceMs = 120000;

        /// <summary>
        /// WaitingFor with the grace: connectedLongEnough = a data connection has read
        /// Connected for at least TradingHoursGraceMs. Then an unreadable or empty
        /// template no longer blocks (the connection rule still does).
        /// </summary>
        public static string WaitingFor(IList<VLGateConnection> connections, int tradingHoursSessions, bool connectedLongEnough)
        {
            var missing = new List<string>();
            bool anyConnected = false;
            var seen = new StringBuilder();
            if (connections != null)
            {
                foreach (var c in connections)
                {
                    if (c == null) continue;
                    string st = string.IsNullOrEmpty(c.PriceStatus) ? "unknown" : c.PriceStatus;
                    if (seen.Length > 0) seen.Append(", ");
                    seen.Append(string.IsNullOrEmpty(c.Name) ? "?" : c.Name).Append('=').Append(st);
                    if (string.Equals(st, Connected, StringComparison.Ordinal)) anyConnected = true;
                }
            }
            if (!anyConnected)
            {
                missing.Add("a data connection with PriceStatus=Connected (now: "
                            + (seen.Length > 0 ? seen.ToString() : "no connection") + ")");
            }
            bool graced = anyConnected && connectedLongEnough;
            if (tradingHoursSessions < 0 && !graced)
                missing.Add("the trading-hours template (unreadable)");
            else if (tradingHoursSessions == 0 && !graced)
                missing.Add("the trading-hours template to load (0 sessions)");
            if (missing.Count == 0) return null;
            return string.Join(" and ", missing);
        }

        /// <summary>
        /// RetryDelayMs is the bounded backoff for the attempt-th retry (0-based):
        /// 2s, 4s, 8s, 16s, 32s, then 60s for ever. Never 0, never above RetryMaxMs.
        /// </summary>
        public static int RetryDelayMs(int attempt)
        {
            if (attempt < 0) attempt = 0;
            long d = RetryFirstMs;
            for (int i = 0; i < attempt && d < RetryMaxMs; i++) d *= 2;
            if (d > RetryMaxMs) d = RetryMaxMs;
            return (int)d;
        }
    }
}
