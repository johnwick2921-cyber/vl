// VLContractRoll.cs — the PURE decisions of the contract-roll wave (AddOn
// 2026-12-07-a, fix/contract-roll-1207). No NT8 API: the AddOn reads NT8 and
// hands this class names, dates and quantities; the callback harness
// (deploy/addon/harness/contractroll) runs these exact rules.
//
// WHY (live audit 2026-12-07, P1-A). NT8 resolves the ORDER contract at send
// time (VLInstrumentLookup.Resolve -> MasterInstrument.GetNextExpiry(Now)),
// but the bars feed changes contract only when its subscriptions are rebuilt,
// and the Go bot learned a roll only from a bars_subscribe ACK (the reconnect
// rebuild sent none). Across NT8's rollover (MNQ 03-27 becomes front on
// 2026-12-14 per NT8's own RolloverCollection) orders would have gone to March
// while every price the bot read was December — a stop ~250-290 points off,
// and a December position closed by flattening March instead.
//
// THE RULES (fail closed; an exit is never blocked):
//   1. ENTRY: placed only when the contract the order frame names (the bars
//      contract the Go bot trades), NT8's current front month and this AddOn's
//      own bars subscription all name the SAME contract. An absent frame field
//      (an older Go) skips only that comparison; the front month must still
//      match the bars this AddOn feeds.
//   2. EXITS / CLOSES / PROTECTIVE STOPS: resolved from what the account
//      ACTUALLY holds — never from the front month. A December position is
//      closed and protected on December after NT8 has rolled. The front month
//      is used only when the account holds nothing of the root (a close of an
//      already-flat account still cancels the front month's working orders).
//   3. A REBUILD names its contract: every rebuild sends the `subscribed` ACK,
//      and the watchdog rebuilds when NT8's front month moves away from the
//      contract the subscriptions are on.
//   4. NEXT ROLL: the contract after the one NT8 trades now, with the date
//      NT8's own rollover table says it becomes front (RolloverCollection) —
//      reported to Go, whose pre-roll gate stops NEW entries before it.

#region Using declarations
using System;
using System.Collections.Generic;
using System.Globalization;
#endregion

namespace NinjaTrader.NinjaScript.AddOns
{
    /// <summary>One row of NT8's rollover table (NinjaTrader.Cbi.Rollover):
    /// the contract month and the date NT8 makes it the front month.</summary>
    public struct VLRolloverRow
    {
        public DateTime ContractMonth;
        public DateTime Date;
        public VLRolloverRow(DateTime contractMonth, DateTime date)
        {
            ContractMonth = contractMonth;
            Date = date;
        }
    }

    /// <summary>One non-flat position an account holds on the root.</summary>
    public sealed class VLHeldContract
    {
        public string Contract;   // "MNQ 12-26"
        public bool   Long;       // MarketPosition.Long
        public int    Quantity;   // > 0
        public DateTime Expiry;   // the instrument's expiry (contract month)
        public VLHeldContract(string contract, bool isLong, int quantity, DateTime expiry)
        {
            Contract = contract;
            Long = isLong;
            Quantity = quantity;
            Expiry = expiry;
        }
    }

    public static class VLContractRoll
    {
        /// <summary>Same reports whether two contract names are the same contract
        /// (exact, case-insensitive, whitespace-trimmed). Empty is never the same.</summary>
        public static bool Same(string a, string b)
        {
            if (string.IsNullOrEmpty(a) || string.IsNullOrEmpty(b)) return false;
            return string.Equals(a.Trim(), b.Trim(), StringComparison.OrdinalIgnoreCase);
        }

        /// <summary>
        /// EntryRefusal: null = the entry may be placed on <paramref name="frontMonth"/>;
        /// else the reason it is REFUSED. frameContract = the order frame's
        /// `contract` ("" from an older Go); barsContract = the contract this AddOn's
        /// bars subscription for the symbol is on ("" = not subscribed here).
        /// </summary>
        public static string EntryRefusal(string frameContract, string frontMonth, string barsContract)
        {
            if (string.IsNullOrEmpty(frontMonth))
                return "NT8's front month for the symbol is unresolved";
            if (!string.IsNullOrEmpty(frameContract) && !Same(frameContract, frontMonth))
                return "the order names " + frameContract + " (the bot's bars contract) but NT8's front month is "
                       + frontMonth + " — contract roll in progress; entries wait until bars and orders agree";
            if (!string.IsNullOrEmpty(barsContract) && !Same(barsContract, frontMonth))
                return "this AddOn's bars are on " + barsContract + " but NT8's front month is " + frontMonth
                       + " — contract roll in progress; the bars rebuild moves the feed, then entries resume";
            return null;
        }

        /// <summary>
        /// CloseContracts: the contracts a close acts on — every contract of the
        /// root the account HOLDS, then every contract it has working orders on
        /// (in that order, no duplicates). Nothing held and nothing working: the
        /// front month (legacy behaviour; flattening a flat contract only cancels).
        /// Empty when even the front month is unknown.
        /// </summary>
        public static List<string> CloseContracts(IList<string> held, IList<string> working, string frontMonth)
        {
            string why;
            return CloseContractsOrRefuse(held ?? new List<string>(), working ?? new List<string>(), frontMonth, out why);
        }

        /// <summary>
        /// CloseContractsOrRefuse (audit-fix R3 F6, AddOn 2026-12-08-a): CloseContracts
        /// where a FAILED read is null, never empty. held == null (the account's
        /// positions could not be read) refuses: a failed read is not "nothing held",
        /// and the front-month fallback would close (cancel) March while December is
        /// open. working == null refuses only when nothing is held (with a held
        /// contract the close acts on it; its Flatten also cancels its orders).
        /// Empty list + why = refused (Go's close retries).
        /// </summary>
        public static List<string> CloseContractsOrRefuse(IList<string> held, IList<string> working, string frontMonth, out string why)
        {
            why = null;
            if (held == null)
            {
                why = "the account's positions could not be read — a failed read is not 'nothing held'; the close is refused rather than aimed at the front month (Go retries)";
                return new List<string>();
            }
            if (working == null && held.Count == 0)
            {
                why = "nothing is held but the account's working orders could not be read — the close is refused rather than aimed at the front month (Go retries)";
                return new List<string>();
            }
            var outList = new List<string>();
            AddUnique(outList, held);
            AddUnique(outList, working);
            if (outList.Count == 0 && !string.IsNullOrEmpty(frontMonth)) outList.Add(frontMonth.Trim());
            return outList;
        }

        private static void AddUnique(List<string> dst, IList<string> src)
        {
            if (src == null) return;
            foreach (var s in src)
            {
                if (string.IsNullOrEmpty(s)) continue;
                bool dup = false;
                foreach (var d in dst) if (Same(d, s)) { dup = true; break; }
                if (!dup) dst.Add(s.Trim());
            }
        }

        /// <summary>
        /// LimitExitContract: the ONE contract a limit exit may be placed on — the
        /// single held contract. Two or more held contracts (December AND March)
        /// = "" (the caller takes the market flatten of every held contract: a limit
        /// is never sized against a guess).
        /// </summary>
        public static string LimitExitContract(IList<string> held)
        {
            var u = new List<string>();
            AddUnique(u, held);
            return u.Count == 1 ? u[0] : "";
        }

        /// <summary>
        /// ProtectiveStopContract: the contract a standalone protective stop goes on.
        /// The held contract on the position's side; when two months are held on
        /// that side, the one whose quantity equals the request, else the OLDER
        /// month (the one that straddled the roll). Nothing held on the root at all:
        /// the front month (legacy). Something held but only on the OTHER side: ""
        /// with why — a stop there would add to a position, never protect one.
        /// </summary>
        public static string ProtectiveStopContract(IList<VLHeldContract> held, bool wantLong, int qty, string frontMonth, out string why)
        {
            why = null;
            // audit-fix R3 F6: null = the positions read FAILED. That is not "nothing
            // held": a stop for a December position must never go on March. Refused;
            // the protection reconciler retries.
            if (held == null)
            {
                why = "the account's positions could not be read — refused (the reconciler retries); a failed read is never treated as 'nothing held', so no stop goes on the front month";
                return "";
            }
            if (held.Count == 0)
            {
                if (string.IsNullOrEmpty(frontMonth)) { why = "nothing held and NT8's front month is unresolved"; return ""; }
                return frontMonth.Trim();
            }
            var side = new List<VLHeldContract>();
            foreach (var h in held) if (h != null && h.Quantity > 0 && h.Long == wantLong && !string.IsNullOrEmpty(h.Contract)) side.Add(h);
            if (side.Count == 0)
            {
                why = "the account holds the root only on the opposite side — a " + (wantLong ? "LONG" : "SHORT")
                      + " protective stop would open or add, never protect";
                return "";
            }
            if (side.Count == 1) return side[0].Contract.Trim();
            VLHeldContract exact = null;
            int exactCount = 0;
            foreach (var h in side) if (h.Quantity == qty) { exact = h; exactCount++; }
            if (exactCount == 1) return exact.Contract.Trim();
            VLHeldContract oldest = side[0];
            foreach (var h in side) if (h.Expiry < oldest.Expiry) oldest = h;
            return oldest.Contract.Trim();
        }

        /// <summary>FrontMonthMoved: the subscriptions are on <paramref name="subscribed"/>
        /// and NT8's front month is now a DIFFERENT, known contract — rebuild.</summary>
        public static bool FrontMonthMoved(string subscribed, string front)
        {
            if (string.IsNullOrEmpty(subscribed) || string.IsNullOrEmpty(front)) return false;
            return !Same(subscribed, front);
        }

        /// <summary>FromNT8Table (audit-fix R3 F3, AddOn 2026-12-08-a): true when
        /// VLInstrumentLookup.Resolve named the contract from NT8's OWN front month
        /// (its rolling name + MasterInstrument rollover expiry: how = "rolling" or
        /// "rolling->MNQ 03-27"); false for the date-rule fallback ("date-rule-fallback",
        /// expiry minus 8 days) or anything else.</summary>
        public static bool FromNT8Table(string how)
        {
            return !string.IsNullOrEmpty(how) && how.Trim().StartsWith("rolling", StringComparison.OrdinalIgnoreCase);
        }

        /// <summary>RollTrigger (audit-fix R3 F3): the watchdog rebuilds onto a new
        /// front month ONLY when NT8's own table named it. The date-rule fallback names
        /// MNQ 03-27 from Thu 12-10 while NT8 switches on Mon 12-14; acting on it moved
        /// the bars early and Go held every entry until a restart.</summary>
        public static bool RollTrigger(string subscribed, string front, string how)
        {
            return FromNT8Table(how) && FrontMonthMoved(subscribed, front);
        }

        /// <summary>KeepNamedContract (audit-fix R4 G1, AddOn 2026-12-08-b): a
        /// (re)subscribe re-opens the contract the bars ALREADY name when Resolve did not
        /// get the front month from NT8's own table — the date-rule fallback never moves
        /// the bars (a reconnect between Thu 12-10 and NT8's Mon 12-14 switch kept moving
        /// them to MNQ 03-27 early). Nothing named yet: take what Resolve gave.</summary>
        public static bool KeepNamedContract(string named, string how)
        {
            return !string.IsNullOrEmpty(named) && named.Trim().Length > 0 && !FromNT8Table(how);
        }

        /// <summary>
        /// NextRollover: the row of NT8's rollover table for the FIRST contract month
        /// after the one NT8 trades now (<paramref name="frontContractMonth"/>) — the
        /// date NT8 says that next contract becomes front. Keyed on the contract
        /// month, NOT on "date after now": if the table's date has passed and NT8 has
        /// not switched yet, the switch is still pending and must still be reported.
        /// false when the table has no later month.
        /// </summary>
        public static bool NextRollover(IList<VLRolloverRow> rows, DateTime frontContractMonth, out VLRolloverRow next)
        {
            next = default(VLRolloverRow);
            if (rows == null) return false;
            int front = frontContractMonth.Year * 12 + frontContractMonth.Month;
            bool found = false;
            int best = int.MaxValue;
            foreach (var r in rows)
            {
                int m = r.ContractMonth.Year * 12 + r.ContractMonth.Month;
                if (m <= front) continue;
                if (m < best) { best = m; next = r; found = true; }
            }
            return found;
        }

        /// <summary>ContractNameFor renders NT8's qualified name for a root and a
        /// contract month ("MNQ 03-27") — the same format VLInstrumentLookup uses.</summary>
        public static string ContractNameFor(string root, DateTime contractMonth)
        {
            return string.Format(CultureInfo.InvariantCulture, "{0} {1:D2}-{2:D2}", root, contractMonth.Month, contractMonth.Year % 100);
        }

        /// <summary>RollDateEpochMs: NT8's rollover Date is a calendar date with no
        /// zone; NT8 compares it with DateTime.Now, i.e. the NT8 PC's LOCAL clock. The
        /// instant sent to Go is that local midnight in UTC epoch ms.</summary>
        public static long RollDateEpochMs(DateTime rolloverDate, TimeZoneInfo local)
        {
            var d = DateTime.SpecifyKind(rolloverDate.Date, DateTimeKind.Unspecified);
            DateTime utc;
            try { utc = TimeZoneInfo.ConvertTimeToUtc(d, local ?? TimeZoneInfo.Local); }
            catch (ArgumentException) { utc = TimeZoneInfo.ConvertTimeToUtc(d.AddHours(1), local ?? TimeZoneInfo.Local); }
            return (long)(utc - new DateTime(1970, 1, 1, 0, 0, 0, DateTimeKind.Utc)).TotalMilliseconds;
        }
    }

    /// <summary>One order of an account's book, as the bracket recovery reads it.</summary>
    public sealed class VLOrderRow
    {
        public string Name;
        public string Oco;
        public bool   Live;   // working/accepted at the exchange (not terminal, not dying)
        public VLOrderRow(string name, string oco, bool live)
        {
            Name = name;
            Oco = oco;
            Live = live;
        }
    }

    /// <summary>One of a leg's own exit orders as the receipt's leg-fill count reads it
    /// (audit-fix R4 G5): its name and NT8's cumulative Filled.</summary>
    public sealed class VLLegFill
    {
        public string Name;
        public int    Filled;
        public VLLegFill(string name, int filled)
        {
            Name = name;
            Filled = filled;
        }
    }

    /// <summary>
    /// VLBracketRecovery (audit-fix R3 F2, AddOn 2026-12-08-a) — modify_bracket after an
    /// AddOn/NT8 restart. The in-memory placedBrackets map is empty after a restart while
    /// NT8 restores the GTC -slN/-tpN orders; every modify_bracket was then refused, so a
    /// 3-pair mentor plan whose break-even was through the market never got its leg exit
    /// (the leg's own TP re-priced through the market) and kept its original stop. The
    /// recovery finds the leg's OWN orders in the named account's book by their exact
    /// names and changes ONLY those. A TP may be re-priced only when the leg's own stop
    /// stands in the SAME OCO group — NT8 then cancels that stop when the TP fills;
    /// without the partner the leg's stop would stay working after its contracts left
    /// and could later fill into the runner. Never more than the leg: no other order is
    /// selected, nothing is closed or submitted.
    /// </summary>
    public static class VLBracketRecovery
    {
        static readonly string[] SlSuffix = { "", "-sl", "-sl2", "-sl3" };
        static readonly string[] TpSuffix = { "", "-tp", "-tp2", "-tp3" };

        /// <summary>null = change the rows at slIdx (new stop) and tpIdx (new TP);
        /// else why nothing may be changed. leg 0 = every leg (1..3).</summary>
        public static string SelectRestoredLegOrders(IList<VLOrderRow> rows, string signalId, int leg,
                                                     bool changeSl, bool changeTp, List<int> slIdx, List<int> tpIdx)
        {
            if (rows == null || string.IsNullOrEmpty(signalId)) return "no orders or no signal id";
            if (leg < 0 || leg > 3) return "leg " + leg + " is not 0, 1, 2 or 3";
            if (!changeSl && !changeTp) return "nothing to change";
            int from = leg == 0 ? 1 : leg, to = leg == 0 ? 3 : leg;
            for (int l = from; l <= to; l++)
            {
                int sl = -1, tp = -1;
                string why = FindLive(rows, signalId + SlSuffix[l], out sl);
                if (why != null) return why;
                why = FindLive(rows, signalId + TpSuffix[l], out tp);
                if (why != null) return why;
                if (changeTp && tp >= 0)
                {
                    string oco = rows[tp].Oco ?? "";
                    if (sl < 0 || oco.Length == 0 || !string.Equals(oco, rows[sl].Oco ?? "", StringComparison.Ordinal))
                        return "leg " + l + " of " + signalId + ": its TP stands but its own stop is not live in the SAME OCO group"
                               + " — a TP re-priced through the market would leave the leg's stop working after its contracts left (refused)";
                    tpIdx.Add(tp);
                }
                if (changeSl && sl >= 0) slIdx.Add(sl);
            }
            if (slIdx.Count == 0 && tpIdx.Count == 0)
                return "no live order of " + signalId + " leg " + leg + " in the account's book";
            return null;
        }

        /// <summary>IsVLExitOrderName (audit-fix R4 G2): an order the AddOn placed as a
        /// bracket exit — "&lt;signal&gt;-sl", "-sl2", "-sl3", "-tp", "-tp2", "-tp3" — the
        /// names OnOrderUpdate turns into a position_close receipt. An account holding a
        /// live one must have OnOrderUpdate hooked after a restart.</summary>
        public static bool IsVLExitOrderName(string name)
        {
            if (string.IsNullOrEmpty(name)) return false;
            foreach (var suf in new[] { "-sl", "-sl2", "-sl3", "-tp", "-tp2", "-tp3" })
                if (name.Length > suf.Length && name.EndsWith(suf, StringComparison.Ordinal)) return true;
            return false;
        }

        /// <summary>LegFilledQty (audit-fix R4 G5): the CUMULATIVE exit fills of the leg
        /// the filled order belongs to — every row named like it or its OCO partner
        /// ("&lt;sig&gt;-slN" / "&lt;sig&gt;-tpN"), partial and cancelled ones included. 0 when the
        /// name is not a bracket exit (the receipt then omits the field).</summary>
        public static int LegFilledQty(IList<VLLegFill> rows, string filledOrderName)
        {
            if (rows == null || string.IsNullOrEmpty(filledOrderName)) return 0;
            string sig = null, n = null;
            foreach (var suf in new[] { "3", "2", "" })
            {
                foreach (var kind in new[] { "-sl", "-tp" })
                {
                    string full = kind + suf;
                    if (filledOrderName.Length > full.Length && filledOrderName.EndsWith(full, StringComparison.Ordinal))
                    {
                        sig = filledOrderName.Substring(0, filledOrderName.Length - full.Length);
                        n = suf;
                        break;
                    }
                }
                if (sig != null) break;
            }
            if (sig == null) return 0;
            string sl = sig + "-sl" + n, tp = sig + "-tp" + n;
            int sum = 0;
            foreach (var r in rows)
            {
                if (r == null || r.Filled <= 0) continue;
                if (string.Equals(r.Name, sl, StringComparison.Ordinal) || string.Equals(r.Name, tp, StringComparison.Ordinal)) sum += r.Filled;
            }
            return sum;
        }

        static string FindLive(IList<VLOrderRow> rows, string name, out int idx)
        {
            idx = -1;
            for (int i = 0; i < rows.Count; i++)
            {
                var r = rows[i];
                if (r == null || !r.Live || !string.Equals(r.Name, name, StringComparison.Ordinal)) continue;
                if (idx >= 0) return "two live orders are named " + name + " — ambiguous, nothing changed";
                idx = i;
            }
            return null;
        }
    }
}
