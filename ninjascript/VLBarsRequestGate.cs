// VLBarsRequestGate.cs — the "is NT8 ready to serve a bars request" decision
// (fix/nt8-autostart-1205, AddOn 2026-12-05-a; rules revised in 2026-12-05-b,
// review round 2).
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
// THE RULE (2026-12-05-b, review round 2). A bars request (live subscription,
// its reconnect rebuild, a history pull) may be made only when ALL hold:
//   1. the data connection that SERVES the instrument
//      (Instrument.GetMarketDataConnection(), NinjaTrader.Core public instance
//      method) reports PriceStatus == Connected — not merely "some connection":
//      this box has two price connections ("lucid ", "tardeify"), and one
//      Connected does not make the other one's instrument servable. When the
//      serving connection cannot be read (null, a throw, a connection not in
//      Connection.Connections), EVERY price connection (PriceStatus not
//      Disconnected) must hold rule 1 and 2 instead;
//   2. it has been Connected CONTINUOUSLY for ConnectedStableMs (30 s), counted
//      from the AddOn's start or from its last transition into Connected. The
//      2026-12-05 13:18:20 crash came 19 ms after HdsClient.ProcessStartupInfo
//      pushed the trading-hours updates (trace.20261205.00001 ~147-175), and
//      those are NOT ordered after Connected (the 15:09 run: they arrived 1.3 s
//      BEFORE "lucid" read Connected) — "Connected" alone is no proof NT8's
//      session tables are settled; 30 s of continuous Connected is;
//   3. the trading-hours template the request uses is loaded: it resolves and
//      has at least one session (an empty session list is exactly the list
//      SessionIterator.GetNextSession indexed into) — or rule 1 has held for
//      TradingHoursGraceMs (the template never loads on that NT8: the request
//      then uses the instrument's own hours, as before the gate).
// Anything else is WAIT, with a reason naming what is missing, and the caller
// queues the request and retries on the next connection-status change, when the
// stability window completes, or on a bounded backoff.
//
// THE COUNT FORM STAYS (evaluated, not switched). The crash stack is
// RequestBarsBackSeriesRec -> BarsSeries.CountTradingDays ->
// SessionIterator.GetNextSession: the barsBack (count) constructor makes NT8
// convert a bar COUNT into a lookback in trading days over the session template.
// The BarsRequest(instrument, from, to) form (VLHistoryPull) would skip that
// conversion, but it hands Go a DIFFERENT window: a calendar span holds a
// variable bar count (weekends, holidays, the 16:00-17:00 break, early closes),
// so a from/to window either delivers fewer than barsBack bars (Go sees less
// history than today: refused) or must over-fetch by an unknown margin and trim
// — and whether NT8's from/to path itself never walks the session iterator is
// not provable from the public API. So the count form stays, behind rules 1-3.
//
// This class is PURE — no NinjaTrader types — so the C# harness pins it without
// the NT8 DLLs (the same shape as VLRealAccountAuth).

using System;
using System.Collections.Generic;
using System.Text;

namespace NinjaTrader.NinjaScript.AddOns
{
    /// <summary>One NT8 connection as the gate reads it: its name, its
    /// PriceStatus rendered as the enum name ("Connected", "Connecting", ...),
    /// and how long it has been Connected without a break (-1 = not Connected
    /// or unknown).</summary>
    public sealed class VLGateConnection
    {
        public string Name;
        public string PriceStatus;
        public long ConnectedForMs;
        public VLGateConnection(string name, string priceStatus) : this(name, priceStatus, -1) { }
        public VLGateConnection(string name, string priceStatus, long connectedForMs)
        {
            Name = name; PriceStatus = priceStatus; ConnectedForMs = connectedForMs;
        }
    }

    public static class VLBarsRequestGate
    {
        /// <summary>The PriceStatus a data feed must report before any bars request.</summary>
        public const string Connected = "Connected";
        /// <summary>A connection whose price feed is off reads this; it serves no
        /// instrument, so the all-price-connections fallback leaves it out.</summary>
        public const string Disconnected = "Disconnected";

        /// <summary>How long the serving data connection must have been Connected
        /// WITHOUT A BREAK (since the AddOn started, or since its last transition
        /// into Connected) before any bars request (2026-12-05-b).</summary>
        public const long ConnectedStableMs = 30000;

        /// <summary>First retry after a wait (also the settle delay after a status
        /// change: NT8 raises Connected before every subscriber has run).</summary>
        public const int RetryFirstMs = 2000;
        /// <summary>The backoff ceiling: a long outage is re-checked once a minute.</summary>
        public const int RetryMaxMs = 60000;

        /// <summary>How long the serving data connection must have read Connected
        /// before a trading-hours template that STILL cannot be read stops
        /// blocking: an NT8 without the "CME US Index Futures ETH" template must not
        /// lose its bars for ever — the request then uses the instrument's own
        /// hours, exactly as before this gate.</summary>
        public const long TradingHoursGraceMs = 120000;

        /// <summary>
        /// WaitingFor returns null when a bars request may be made NOW, else what it
        /// waits for (logged verbatim).
        ///   connections: every NT8 connection (name, PriceStatus, ConnectedForMs);
        ///   servingNames: the connection(s) serving the requested instrument(s), or
        ///     null/empty when that could not be read (then every price connection
        ///     must qualify);
        ///   tradingHoursSessions: the session count of the template the request
        ///     uses (negative = the template could not be read at all);
        ///   stableMs: the continuous-Connected window (ConnectedStableMs in
        ///     production);
        ///   retryInMs: when waiting ONLY for the window to complete, how long until
        ///     it does (0 otherwise) — the caller retries then, not on the backoff.
        /// </summary>
        public static string WaitingFor(IList<VLGateConnection> connections, IList<string> servingNames,
                                        int tradingHoursSessions, long stableMs, out long retryInMs)
        {
            retryInMs = 0;
            var missing = new List<string>();
            var all = new List<VLGateConnection>();
            var seen = new StringBuilder();
            if (connections != null)
            {
                foreach (var c in connections)
                {
                    if (c == null) continue;
                    all.Add(c);
                    if (seen.Length > 0) seen.Append(", ");
                    seen.Append(string.IsNullOrEmpty(c.Name) ? "?" : c.Name).Append('=').Append(StatusOf(c));
                }
            }
            // The connections that must qualify: the serving one(s) when every
            // named one is in the list, else every price connection.
            var required = new List<VLGateConnection>();
            bool servingKnown = servingNames != null && servingNames.Count > 0;
            if (servingKnown)
            {
                foreach (var n in servingNames)
                {
                    VLGateConnection hit = null;
                    foreach (var c in all) if (string.Equals(c.Name, n, StringComparison.Ordinal)) { hit = c; break; }
                    if (hit == null) { servingKnown = false; break; }
                    if (!required.Contains(hit)) required.Add(hit);
                }
            }
            if (!servingKnown)
            {
                required.Clear();
                foreach (var c in all) if (!string.Equals(StatusOf(c), Disconnected, StringComparison.Ordinal)) required.Add(c);
            }
            string scope = servingKnown ? "the data connection serving the instrument" : "every price connection (the serving connection is unread)";
            if (required.Count == 0)
            {
                missing.Add("a data connection with PriceStatus=Connected (now: "
                            + (seen.Length > 0 ? seen.ToString() : "no connection") + ")");
            }
            bool allConnected = required.Count > 0, allStable = required.Count > 0, allGraced = required.Count > 0;
            long longestWait = 0;
            foreach (var c in required)
            {
                string st = StatusOf(c);
                string name = string.IsNullOrEmpty(c.Name) ? "?" : c.Name;
                if (!string.Equals(st, Connected, StringComparison.Ordinal))
                {
                    allConnected = false; allStable = false; allGraced = false;
                    missing.Add(scope + ": " + name + " to read PriceStatus=Connected (now: " + seen + ")");
                    continue;
                }
                long held = c.ConnectedForMs < 0 ? 0 : c.ConnectedForMs;
                if (held < stableMs)
                {
                    allStable = false;
                    long left = stableMs - held;
                    if (left > longestWait) longestWait = left;
                    missing.Add(scope + ": " + name + " Connected for " + (held / 1000) + "s of the "
                                + (stableMs / 1000) + "s it must hold without a break");
                }
                if (held < TradingHoursGraceMs) allGraced = false;
            }
            bool graced = allConnected && allGraced;
            if (tradingHoursSessions < 0 && !graced)
                missing.Add("the trading-hours template (unreadable)");
            else if (tradingHoursSessions == 0 && !graced)
                missing.Add("the trading-hours template to load (0 sessions)");
            if (missing.Count == 0) return null;
            // Waiting ONLY on the window: the caller retries right when it completes.
            if (allConnected && !allStable && longestWait > 0 && (tradingHoursSessions > 0 || graced))
                retryInMs = longestWait;
            return string.Join(" and ", missing);
        }

        private static string StatusOf(VLGateConnection c)
        {
            return string.IsNullOrEmpty(c.PriceStatus) ? "unknown" : c.PriceStatus;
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
