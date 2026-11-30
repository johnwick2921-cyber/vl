// VLRealAccountAuth.cs — pure, NT8-free set of owner-confirmed REAL accounts
// (2026-11-29). Same namespace as the AddOn; no NinjaTrader types, so the
// deploy/addon/harness/realauth pins run against this exact file.
//
// The Go bot sends real_account_auth {seq, accounts:[{account, trader_id,
// entries, max_qty}]} on every connect and on every change; the FULL set
// replaces this one and an empty list revokes every entry right. A new (or
// restarted) AddOn holds NOTHING, so it is SIM-only until Go re-sends — fail
// closed. Exits are never revoked: an account dropped from the list is kept
// EXITS-ONLY while the AddOn still sees a position or a working order on it.
//
// Seq (review P2-1, 2026-11-29): an OLDER seq is refused only on the SAME TCP
// connection. Each new connection calls ResetSeqFloor() — the floor only, the
// map is kept so retained exit rights survive — because a restarted bot (NT8
// kept running) starts its own seq and its first set, incl. a Stop
// (entries=false), must be accepted.
//
// Every guard that uses this set does so BESIDE the existing session-account
// check (IsSessionAccount), never instead of it.
using System;
using System.Collections.Generic;

namespace NinjaTrader.NinjaScript.AddOns
{
    internal sealed class VLRealAccountAuthEntry
    {
        public string Account;
        public string TraderId;
        public bool Entries;
        public int MaxQty;
        // Retained: dropped from Go's list but still holding — exits only.
        public bool Retained;
    }

    internal sealed class VLRealAccountAuth
    {
        private readonly object lk = new object();
        private readonly Dictionary<string, VLRealAccountAuthEntry> map =
            new Dictionary<string, VLRealAccountAuthEntry>(StringComparer.Ordinal);
        private long seq;

        public long Seq { get { lock (lk) { return seq; } } }

        // TryParse reads the payload STRICTLY: seq > 0, accounts a list, every
        // entry with a non-empty account and trader_id, entries a bool, max_qty a
        // whole number, no duplicate account. Anything else is refused whole.
        public static bool TryParse(Dictionary<string, object> p, out long seqOut,
                                    out List<VLRealAccountAuthEntry> entries, out string err)
        {
            seqOut = 0; entries = new List<VLRealAccountAuthEntry>(); err = null;
            if (p == null) { err = "empty payload"; return false; }
            object sv;
            if (!p.TryGetValue("seq", out sv) || !(sv is long) || (long)sv <= 0)
            { err = "seq missing or not a positive integer"; return false; }
            seqOut = (long)sv;
            object av;
            if (!p.TryGetValue("accounts", out av) || !(av is List<object>))
            { err = "accounts missing or not a list"; return false; }
            var seen = new HashSet<string>(StringComparer.Ordinal);
            foreach (var o in (List<object>)av)
            {
                var d = o as Dictionary<string, object>;
                if (d == null) { err = "account entry is not an object"; return false; }
                object v;
                string acct = d.TryGetValue("account", out v) ? v as string : null;
                string tid = d.TryGetValue("trader_id", out v) ? v as string : null;
                if (string.IsNullOrEmpty(acct)) { err = "account name missing"; return false; }
                if (string.IsNullOrEmpty(tid)) { err = "trader_id missing for " + acct; return false; }
                if (!d.TryGetValue("entries", out v) || !(v is bool)) { err = "entries not a bool for " + acct; return false; }
                bool ent = (bool)v;
                int maxQty = 0;
                if (d.TryGetValue("max_qty", out v) && v != null)
                {
                    if (!(v is long)) { err = "max_qty not a whole number for " + acct; return false; }
                    long mq = (long)v;
                    maxQty = mq < 0 ? 0 : (mq > 1000 ? 1000 : (int)mq);
                }
                if (!seen.Add(acct)) { err = "duplicate account " + acct; return false; }
                entries.Add(new VLRealAccountAuthEntry { Account = acct, TraderId = tid, Entries = ent, MaxQty = maxQty });
            }
            return true;
        }

        // Replace installs Go's set. A seq OLDER than the one held is refused
        // (returns null, nothing changes). An account dropped from the list is
        // kept exits-only while isHolding(name) is true. Returns the names of the
        // set Go sent — the ack.
        public List<string> Replace(long newSeq, List<VLRealAccountAuthEntry> entries, Func<string, bool> isHolding)
        {
            lock (lk)
            {
                if (newSeq < seq) return null;
                var next = new Dictionary<string, VLRealAccountAuthEntry>(StringComparer.Ordinal);
                var acked = new List<string>();
                if (entries != null)
                    foreach (var e in entries)
                    {
                        next[e.Account] = new VLRealAccountAuthEntry
                        { Account = e.Account, TraderId = e.TraderId, Entries = e.Entries, MaxQty = e.MaxQty };
                        acked.Add(e.Account);
                    }
                foreach (var kv in map)
                {
                    if (next.ContainsKey(kv.Key)) continue;
                    bool holding = false;
                    try { holding = isHolding != null && isHolding(kv.Key); } catch { holding = true; } // unknown = keep exits
                    if (holding)
                        next[kv.Key] = new VLRealAccountAuthEntry
                        { Account = kv.Key, TraderId = kv.Value.TraderId, Entries = false, MaxQty = 0, Retained = true };
                }
                map.Clear();
                foreach (var kv in next) map[kv.Key] = kv.Value;
                seq = newSeq;
                acked.Sort(StringComparer.Ordinal);
                return acked;
            }
        }

        // ResetSeqFloor is called on each NEW TCP connection: the next set from
        // the (possibly restarted) bot is accepted whatever its seq. ONLY the
        // floor is reset — the map (incl. retained exit rights) is kept until
        // the bot's set replaces it.
        public void ResetSeqFloor()
        {
            lock (lk) { seq = 0; }
        }

        // ShouldCancelRestingEntry: a RESTING entry order on a non-SIM account
        // that no longer has the entry right (exits only, revoked, retained,
        // never listed) must be cancelled at once — it could fill after Stop.
        // SIM is never touched. Entries only: the caller never cancels a stop,
        // a target or any bracket leg.
        public bool ShouldCancelRestingEntry(string accountName, bool isSim)
        {
            if (isSim) return false;
            return !AllowsEntry(accountName);
        }

        // CheckProtectiveStop is the REDUCE-ONLY rule for a standalone
        // protective stop on a real account (review P2-3): NT8 must show a
        // position on the stop's side, the stop's qty may not exceed the held
        // qty, and qty + the qty of the stops already working on that
        // account/instrument may not exceed it either (a stop larger than what
        // is left unprotected would open the opposite side when it triggers). A
        // needed stop — held above the working stops, qty within the uncovered
        // part — always passes. null = allowed, else the reason.
        public static string CheckProtectiveStop(int qty, int heldQty, bool heldSameSide, int workingStopQty)
        {
            if (qty < 1)
                return "qty " + qty + " is not a whole number of contracts >= 1";
            if (!heldSameSide || heldQty <= 0)
                return "REAL account holds no position on the stop's side (reduce-only)";
            if (qty > heldQty)
                return "qty " + qty + " is over the held " + heldQty + " (reduce-only)";
            if (workingStopQty < 0) workingStopQty = 0;
            if (qty + workingStopQty > heldQty)
                return "qty " + qty + " + working stop qty " + workingStopQty + " is over the held "
                       + heldQty + " — the position is already protected (reduce-only)";
            return null;
        }

        public bool AllowsEntry(string name)
        {
            if (string.IsNullOrEmpty(name)) return false;
            lock (lk)
            {
                VLRealAccountAuthEntry e;
                return map.TryGetValue(name, out e) && e.Entries && !e.Retained && e.MaxQty >= 1;
            }
        }

        // Any listed account (confirmed, exits-only or retained) may be exited.
        public bool AllowsExit(string name) { return Contains(name); }

        public bool Contains(string name)
        {
            if (string.IsNullOrEmpty(name)) return false;
            lock (lk) { return map.ContainsKey(name); }
        }

        public int MaxQty(string name)
        {
            if (string.IsNullOrEmpty(name)) return 0;
            lock (lk)
            {
                VLRealAccountAuthEntry e;
                return map.TryGetValue(name, out e) ? e.MaxQty : 0;
            }
        }

        public List<string> Names()
        {
            lock (lk)
            {
                var l = new List<string>(map.Keys);
                l.Sort(StringComparer.Ordinal);
                return l;
            }
        }

        // CheckEntry is the AddOn's SECOND WALL for a real entry, run right before
        // the order is created: authorised with entries on, a stop present,
        // 1 ≤ qty ≤ max_qty, the account flat, and (final review P3-2) no working
        // entry order already resting on it. null = allowed, else the reason.
        // ---- ORDER IDENTITY (final review P2-2 / P3-2, 2026-11-29) ----
        // After an NT8/AddOn restart workingEntries is EMPTY, so the AddOn finds
        // a resting entry in the account's own Orders. These pure predicates say
        // which order that may be. An ENTRY carries the signal id as its Name,
        // an entry action (Buy / SellShort) and NO OCO group; every bracket leg
        // and exit carries a suffixed name and/or the "<signal>-exit" OCO group,
        // so it can never be mistaken for an entry and is never cancelled here.

        // The AddOn's bracket / exit order-name suffixes (SubmitBracketOnEntryFill,
        // the split legs, the D5 protective stop, the limit exit).
        private static readonly string[] ExitNameSuffixes = { "-sl", "-tp", "-sl2", "-tp2", "-sl3", "-tp3", "-lx" };

        public static bool IsExitOrderName(string name)
        {
            if (string.IsNullOrEmpty(name)) return false;
            foreach (var sfx in ExitNameSuffixes)
                if (name.EndsWith(sfx, StringComparison.Ordinal)) return true;
            return false;
        }

        // IsEntryOrderToCancel: the order a cancel_order for signalId may
        // withdraw — non-terminal, an entry action, no OCO group, Name exactly
        // the signal id, and the signal id itself not a bracket/exit name (a
        // cancel naming "<id>-sl" never reaches a stop).
        public static bool IsEntryOrderToCancel(string orderName, string signalId, string oco, bool entryAction, bool terminal)
        {
            if (terminal || !entryAction) return false;
            if (string.IsNullOrEmpty(signalId) || !string.Equals(orderName, signalId, StringComparison.Ordinal)) return false;
            if (IsExitOrderName(signalId)) return false;
            return string.IsNullOrEmpty(oco);
        }

        // IsBotSignalName: every Go entry is sent under uuid.NewString()
        // (trader/ninjatrader/tcp_trader.go) — the 36-char "D" form. A bracket
        // name ("<uuid>-sl") is not one.
        public static bool IsBotSignalName(string name)
        {
            Guid g;
            return !string.IsNullOrEmpty(name) && Guid.TryParseExact(name, "D", out g);
        }

        // IsRestingBotEntry: with NO signal id to match (the lost-entry-right
        // sweep after a restart), only the BOT's own resting entry is cancelled
        // — never the owner's manual order on that account, never a bracket leg.
        public static bool IsRestingBotEntry(string orderName, string oco, bool entryAction, bool terminal)
        {
            if (terminal || !entryAction || !string.IsNullOrEmpty(oco)) return false;
            return IsBotSignalName(orderName);
        }

        // IsWorkingEntryOrder (P3-2, the second wall): any non-terminal
        // entry-shaped order on the account — the owner's own included (fail
        // closed: a real entry never joins another resting entry). Bracket legs
        // and exits do not count.
        public static bool IsWorkingEntryOrder(string orderName, string oco, bool entryAction, bool terminal)
        {
            if (terminal || !entryAction || !string.IsNullOrEmpty(oco)) return false;
            return !IsExitOrderName(orderName);
        }

        public string CheckEntry(string name, int qty, double stopLoss, bool accountFlat, bool workingEntry)
        {
            lock (lk)
            {
                VLRealAccountAuthEntry e;
                if (string.IsNullOrEmpty(name) || !map.TryGetValue(name, out e))
                    return "real account '" + name + "' is not authorised by the bot (real_account_auth)";
                if (!e.Entries || e.Retained)
                    return "real account '" + name + "' is exits only";
                if (qty < 1)
                    return "qty " + qty + " is not a whole number of contracts >= 1";
                if (qty > e.MaxQty)
                    return "qty " + qty + " is over max_qty " + e.MaxQty + " (refused, never resized)";
                if (!(stopLoss > 0.0))
                    return "a real entry must carry a stop (stop_loss=" + stopLoss + ")";
                if (!accountFlat)
                    return "real account '" + name + "' is not flat (a real entry never adds to or flips a position)";
                if (workingEntry)
                    return "real account '" + name + "' already has a working entry order (one resting entry at a time — a second could fill on top)";
                return null;
            }
        }
    }
}
