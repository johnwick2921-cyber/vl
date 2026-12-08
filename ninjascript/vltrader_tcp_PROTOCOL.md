# VLTrader TCP Wire Protocol

This is the local C#-side copy of the wire protocol. The authoritative implementation is `provider/ninjatrader/tcp_server.go` in the Go repo; any drift between this doc and the Go impl is a bug — file an issue.

Spec source: `docs/superpowers/plans/2026-05-22-nq-databento-ninjatrader.md` lines 4343-4447.

## Transport

- TCP loopback by default: `127.0.0.1:36974` (note: NOT NinjaTrader's ATI port 36973). The Go side's listen address is overridden by `NT_TCP_LISTEN_ADDR`; the C# AddOn's target is `Documents\NinjaTrader 8\VL\connect.json` (`{host, port, connect_key}`) — absent, it connects to `127.0.0.1:36974` with no key.
- Single concurrent client: NT8 AddOn → Go server. A second client is rejected.
- Connection is opened by the C# AddOn at NT8 startup; reconnects with exponential backoff 5s→60s (jittered, capped) on disconnect.

## Framing

Each frame on the TCP stream is:

1. 4-byte **big-endian** unsigned 32-bit length prefix.
2. UTF-8 JSON payload of exactly `length` bytes.

Maximum frame size: **1 MB (1,048,576 bytes)**. Oversized frames are a protocol error — the receiving side closes the connection.

## Envelope

Every JSON body has the same outer shape:

```json
{
  "type": "signal" | "fill" | "heartbeat" | "ack" | "bars_subscribe" | "bars_historical" | "bar_update" | "bars_unsubscribe",
  "payload": { }
}
```

## Message types

### 1. `signal` (Go server → C# AddOn)

Outgoing trade signal. Each numeric field is tick-rounded by the Go side before emission (see `trader/ninjatrader/tick_rounding.go`).

```json
{
  "type": "signal",
  "payload": {
    "symbol": "MNQ",
    "side": "long",
    "quantity": 1,
    "entry": 21500.25,
    "stop_loss": 21450.0,
    "take_profit": 21550.0,
    "signal_id": "uuid-v4-string",
    "timestamp": "2026-05-26T18:00:00Z"
  }
}
```

**Field semantics:**

- `symbol`: NT8 instrument symbol (e.g. `MNQ`, `NQ`, `ES`, `MES`).
- `side`: `long` (buy) or `short` (sell short).
- `quantity`: number of contracts.
- `entry`: market entry reference (NT8 uses market orders; this is the AI's planned entry — used only for slippage attribution in the fill frame).
- `stop_loss`: stop price (tick-rounded).
- `take_profit`: limit price (tick-rounded).
- `signal_id`: UUID. Used as the OCO group ID and as the fill correlation key.
- `timestamp`: RFC3339 UTC. The AddOn rejects signals older than 60 seconds as stale.

### 1b. `close_position` (Go server → C# AddOn)

Flatten a held position on the account the frame names. Historical behavior:
immediate market flatten + working-order cancel. **4.3 (limit-then-market,
on when the bot's env sets `EOD_FLAT_LIMIT_TICKS` > 0; default 0):** `limit_price > 0`
submits a LIMIT exit at that price instead — the Go side owns the timing and
sends the market fallback as a later `close_position` frame WITHOUT
`limit_price`, whose Flatten cancels the resting limit.

**Contract (AddOn `2026-12-07-a`):** the close acts on every contract of the
root the account HOLDS or WORKS (see "Exits act on the HELD contract" below),
and that flatten is **side-agnostic**: with a December long and a March short
both open, one `close_position` for either side flattens both. Be flat across
NT8's rollover; no bot position is meant to straddle it.

```json
{
  "type": "close_position",
  "payload": {
    "symbol": "MNQ",
    "side": "long",
    "quantity": 1,
    "limit_price": 0,
    "signal_id": "uuid-v4-string",
    "account": "Sim101",
    "trader_id": "hoang",
    "seq": 42
  }
}
```

**Field semantics:**

- `limit_price` (4.3): 0/absent = market flatten (historical, byte-identical
  framing). `> 0` = submit a LIMIT exit at this price. The order is named
  `<signal_id>-lx`; its fill routes to `position_close` with reason `"limit"`
  and cancels the still-live SL/TP bracket legs (`CancelBracketsFor`) so they
  can never re-enter the now-flat position.
- `account` — **the routing (AddOn build `2026-10-14-a`, release #24).** Go
  stamps the trader's BOUND account on every close (`tcp_trader.go`
  `sendCloseAt`). When it is non-empty the AddOn resolves THAT account by name
  (`FindAccountByName`, the same resolver the `signal` path uses) and acts on
  it ONLY. If no account of that name exists, the close is **refused**: a WARN
  in the NT8 log plus a `position_close_rejected` frame carrying the named
  account. It never falls back to another account. The SIM guard still
  applies: a non-SIM resolved account is refused the same way.
  - Empty/absent `account` (legacy, a pre-P5.4 single-trader Go): the
    per-(root, account) owner map recorded at entry fill, else the AddOn's
    active account. Two or more accounts holding the root = ambiguous =
    **refused**.
  - Builds before `2026-10-14-a` ignored this field and flattened a root-keyed
    map (last fill on ANY account wins), then the active account. That was the
    cross-account flatten (AUDIT-CHECKLIST: "a frame field the receiver never
    reads").
  - Every close logs `close_position <root> → account=<name> (from
    payload|map|active) side=… qty=… holds=…` in the NT8 log.
- **Market close = full flatten of the instrument on the named account.**
  `Account.Flatten` closes the whole position on that contract AND cancels
  every working order for it on that account: bracket legs AND resting entry
  orders. Go learns of those cancels from the next `order_update` /
  `order_snapshot`.
  - KNOWN LIMIT: `quantity` is NOT honoured on the market path. No Go path
    sends a smaller market close and expects the rest to stay open. The swing
    hold-close sizes to its own fill, but one open position per instrument per
    trader is enforced (`entry_gate.go` leg 7, `oneLiveArmGuard`, the mentor
    never-add sweep), so that fill is the account's whole position.
  - The chat `execute_trade` close (`agent/trade.go`) can carry a nonzero
    quantity, and its tool schema says 0 = close all. It still flattens the
    whole position, and it is refused outright while two traders share the
    instrument (`resolveCMETrader`).
- **Limit exit size (`2026-10-14-a`).** The limit is sized to the WHOLE
  position the resolved account holds on the contract; a smaller frame
  `quantity` is logged and ignored. Go sends `quantity` 0 here
  (`flattenPosition`). Older builds turned 0 into ONE contract, so a 5-lot got a
  1-lot limit and that fill cancelled the bracket of the 4 still open. A flat
  account, a held side that disagrees with the frame `side`, or an unreadable
  position skips the limit and takes the market flatten. A limit is never
  sized from a guess and never opens or adds to a position.
- All other fields unchanged (identity stamp, SIM-only guard). No field was
  added for this build.

### 2. `fill` (C# AddOn → Go server)

Outgoing fill notification.

```json
{
  "type": "fill",
  "payload": {
    "signal_id": "matching-uuid",
    "fill_price": 21500.5,
    "fill_time": "2026-05-26T18:00:01Z",
    "side": "long",
    "quantity": 1,
    "slippage_ticks": 1.0,
    "status": "filled"
  }
}
```

**Field semantics:**

- `signal_id`: matches the originating signal's `signal_id`.
- `fill_price`: actual average fill price.
- `fill_time`: RFC3339 UTC.
- `slippage_ticks`: `(fill_price - entry) / tick_size`, signed (positive = paid more than planned for a long, less than planned for a short).
- `status`: `filled`, `rejected`, or `partial`. Rejected fills indicate NT8 refused the order; the Go side does NOT retry — manual operator intervention is required.
- `status: "duplicate_ignored"` (FIX-DOUBLE-ENTRY, 2026-09-26): the AddOn's
  seen-signal dedupe answered a REPLAYED entry frame — the same `signal_id`
  already arrived and was submitted (or is still tracked). No order was placed
  for this frame. The Go side treats this as ALREADY HANDLED: no pending
  drop, no cached fill, no reject, no re-arm. The original entry's own
  fill/order_update owns the state. A pre-dedupe AddOn never emits this
  status, and the Go guard does not depend on it. The seen set is TTL-bounded
  (10 min, never cleared on fill) and HARD-capped (oldest-first eviction past
  the cap, logged with a WARN).
- `symbol` (P5.2, protocol v2): the order's instrument root (e.g. `"MNQ"`), for multi-symbol attribution. EMPTY/absent = legacy (pre-v2) AddOn → the Go side attributes the fill to the trader's primary symbol. The Go fill consumer REJECTS (warn + drop) a non-empty symbol that doesn't match the trader's instrument — the split-brain defense.
- `account` (Phase 4): the NT8 account the fill executed on.

### 2b. `hello` (bidirectional) — P5.2, protocol v2

The C# AddOn sends `hello` as the FIRST frame on every (re)connect; the Go server replies with its own `hello`.

```json
{ "type": "hello", "payload": { "protocol_version": 3, "source": "vltrader-addon" } }
```

**Semantics:**

- `protocol_version`: the peer's wire generation (`ProtocolVersion` in `tcp_framing.go` == `PROTOCOL_VERSION` in `VLTraderTCPClient.cs`; current = 3). Bump ONLY with a lockstep C#+Go ship.
- Go server on MISMATCH: logs `PROTOCOL VERSION MISMATCH — refusing connection` and CLOSES (never silently misparses). The AddOn's reconnect loop will retry + log its own mismatch warning from the server's reply.
- Go server on a connection that NEVER sends hello: with `NT_CONNECT_KEY` set the connection is CLOSED after 10 s (a silent peer must not squat the single client slot, and any non-hello frame before auth is closed). With NO key it is tolerated as a LEGACY (pre-v2) AddOn with a one-time warning — so the lockstep deploy window (new Go, not-yet-F5'd C#) cannot brick the bar feed.
- `source`: `"vltrader-addon"` or `"vl-go"` (diagnostics only).

### 3. `heartbeat` (bidirectional)

Empty payload. Sent every 30 seconds by both sides.

```json
{ "type": "heartbeat", "payload": {} }
```

### 4. `ack` (bidirectional)

```json
{ "type": "ack", "payload": { "acks": "heartbeat" } }
```

Or for a specific signal:

```json
{ "type": "ack", "payload": { "acks": "uuid-v4-string" } }
```

### 5. `bars_subscribe` (Go server → C# AddOn) — Plan 4.4 Stage 1

Request native multi-timeframe bar subscriptions for a single NT8 instrument.
For each timeframe the C# AddOn opens one `BarsRequest` against NT8's data
engine, emits one `bars_historical` frame on the initial load, then streams
`bar_update` frames as ticks arrive.

```json
{
  "type": "bars_subscribe",
  "payload": {
    "symbol": "MNQ",
    "timeframes": ["1m", "5m", "15m", "1h"],
    "bars_back": 500
  }
}
```

**Field semantics:**

- `symbol`: NT8 instrument symbol (e.g. `MNQ`). The AddOn resolves it via
  `Instrument.GetInstrument(symbol)` exactly like the signal path.
- `timeframes`: list of timeframe strings the engine wants. Valid values mirror
  `store/strategy.go::normalizeTimeframe`: `1m, 3m, 5m, 15m, 30m, 1h, 2h, 4h,
  6h, 8h, 12h, 1d, 3d, 1w`. The AddOn maps each to a `BarsPeriod` and opens a
  separate `BarsRequest`. Unknown values are skipped with a log warn.
- `bars_back`: number of historical bars to load on initial subscription
  (default 500 if omitted). Same value used for every requested timeframe.

Re-subscribing to a `(symbol, timeframe)` that already has an active
subscription is idempotent — the second `bars_subscribe` returns immediately
without re-opening the `BarsRequest`.

### 6. `bars_historical` (C# AddOn → Go server) — Plan 4.4 Stage 1

Sent ONCE per `(symbol, timeframe)` when the initial `BarsRequest` completes.
Carries the full historical batch in a single frame (bounded by the 1 MB
envelope ceiling — at ~80 bytes per bar that's ~13k bars headroom, more than
the engine ever requests).

```json
{
  "type": "bars_historical",
  "payload": {
    "symbol": "MNQ",
    "timeframe": "1m",
    "bars": [
      { "t": 1748352000000, "o": 21500.25, "h": 21501.00, "l": 21500.00, "c": 21500.75, "v": 42 },
      { "t": 1748352060000, "o": 21500.75, "h": 21501.25, "l": 21500.50, "c": 21501.00, "v": 38 }
    ]
  }
}
```

**Field semantics:**

- `symbol`, `timeframe`: echo the originating `bars_subscribe` keys.
- `bars`: ordered ascending by time, each bar is a compact 6-field object:
  - `t`: Unix epoch milliseconds, **UTC**. The C# side converts NT8's
    local-time `bars.GetTime(i)` to UTC using
    `bars.TradingHours.TimeZoneInfo` before emit. Charts + indicators on the
    Go side assume UTC; mis-timezoned bars are the #1 cause of off-by-an-hour
    bugs.
  - `o, h, l, c`: bar OHLC, double-precision.
  - `v`: volume, may be a `double` for tick-volume instruments — emitted as
    JSON number, no special encoding.

### 7. `bar_update` (C# AddOn → Go server) — Plan 4.4 Stage 1

Streaming updates from `BarsRequest.Update`. **The `bars` field is an array
even when only one bar changed** — a single tick can update multiple bar
indices when crossing minute boundaries with high-frequency feeds, and the
NT8 contract is to walk `MinIndex..MaxIndex`. Always emit every bar in that
range, in ascending order.

```json
{
  "type": "bar_update",
  "payload": {
    "symbol": "MNQ",
    "timeframe": "1m",
    "bars": [
      { "t": 1748352120000, "o": 21501.00, "h": 21501.50, "l": 21500.75, "c": 21501.25, "v": 17 }
    ]
  }
}
```

**Field semantics:** identical to `bars_historical`. The Go side dedupes
by `(symbol, timeframe, t)` and treats a later frame for the same `t` as an
update-in-progress.

**`final` + `emitted_at` (W-PICTURE-HTF, 2026-09-20, ADDITIVE):** the AddOn
marks forming bars `final:false`. NT8 never re-emits the just-closed bar, so
at the boundary the AddOn re-emits the previous bar ONCE with `final:true` —
its proof the bar CLOSED. `emitted_at` is the AddOn's emission clock (ms,
UTC) for every bar. A bar once `final:true` is never re-emitted as forming.
The Go side's deterministic two-picture evaluator consumes only final-marked
bars, and the mode stays UNAVAILABLE below build `2026-09-20-p1` (proven by
receipt of `build_id` on the heartbeat, same rule as every capability floor).
Old Go ignores the new fields; old AddOns never send them (zero = unproven).

### 8. `bars_unsubscribe` (Go server → C# AddOn) — Plan 4.4 Stage 1

Tear down one or more `(symbol, timeframe)` subscriptions cleanly.

```json
{
  "type": "bars_unsubscribe",
  "payload": {
    "symbol": "MNQ",
    "timeframes": ["1m", "5m"]
  }
}
```

Omitting `timeframes` (empty or missing) is equivalent to "all timeframes
for this symbol." The AddOn disposes the affected `BarsRequest`s, stops
emitting `bar_update` frames for them, and removes them from its
subscription registry.

### 8b. `bars_history_request` / `bars_history_data` / `bars_history_error` — HISTORY IMPORT (wave 101)

The live `bars_subscribe` path resolves the PLATFORM's front month and can
never ask for an expired contract. These three frames are the named-contract
channel: a one-off pull of `"MNQ 09-23"` over an explicit `[from, to)` window,
answered in chunks. It never touches the live subscription state.

```json
// Go server → C# AddOn
{ "type": "bars_history_request",
  "payload": {
    "request_id": "imp-3f9a…",     // caller-chosen correlation id
    "symbol":      "MNQ",
    "contract":    "MNQ 09-23",    // EXPLICIT name — never a date rule
    "timeframe":   "1m",           // 1m 3m 5m 15m 30m 1h 2h 4h 6h 8h 12h 1d
    "from_ms":     1700000000000,  // first bar open, epoch ms UTC (0 = contract start)
    "to_ms":       1710000000000   // exclusive end (0 = contract end)
  } }

// C# AddOn → Go server, one chunk per ~8k bars, ascending by time,
// seq from 1, last=true terminates the stream.
{ "type": "bars_history_data",
  "payload": {
    "request_id": "imp-3f9a…",
    "symbol":      "MNQ",
    "contract":    "MNQ 09-23",    // the instrument's REAL ContractName — echoed
    "timeframe":   "1m",
    "seq": 2, "last": true,
    "bars": [ { "t": 1700000000000, "o": 21500.25, "h": 21501.0,
                "l": 21500.0, "c": 21500.75, "v": 42 } ]
  } }

// C# AddOn → Go server — a pull that cannot be served is ANSWERED, never silent.
{ "type": "bars_history_error",
  "payload": { "request_id": "imp-3f9a…", "contract": "MNQ 09-23",
               "reason": "unavailable: instrument MNQ 09-23 not found on this platform" } }
```

Rules the pull obeys: `MergePolicy.DoNotMerge` ALWAYS (a back-adjusted series is
a different price scale wearing the same label — the 09-10 replay damage);
`TradingHours` = CME US Index Futures ETH; the request is disposable and the
AddOn tears it down on completion or terminate. The Go importer writes only
through `store.ImportBars` (no upsert; collision = keep + count) with
`source=historical_import`, and refuses a data frame whose echoed contract
differs from the one it asked for.

### 9. `subscribed` / `unsubscribed` / `subscribe_error` (C# AddOn → Go server) — P5.3

Subscription lifecycle acks, sent by the AddOn in response to `bars_subscribe` / `bars_unsubscribe`:

```json
{ "type": "subscribed",      "payload": { "symbol": "NQ", "resolved_contract": "NQ 06-26" } }
{ "type": "unsubscribed",    "payload": { "symbol": "NQ", "removed": 14 } }
{ "type": "subscribe_error", "payload": { "symbol": "XYZ", "reason": "qualified contract 'XYZ 06-26' not found in NT8 (not loaded?)" } }
```

**Semantics:**

- `subscribed`: emitted after the BarsRequests open, with the resolved front-month (`instrument.FullName`). The Go side marks the symbol `subscribed` (visible via `GET /api/nt/symbols`).
- `unsubscribed`: emitted after `bars_unsubscribe` disposal; `removed` counts the disposed `(symbol|timeframe)` subscriptions (0 = wasn't subscribed).
- `subscribe_error`: a FAILED subscribe (instrument unresolved / not in NT8's DB) — surfaces Go-side instead of dying silently in the NT8 Output window.
- ADDITIVE: a pre-P5.3 AddOn never sends these (the Go state shows `pending`; bars still flow). A pre-P5.3 Go logs them as unknown frames (harmless warn) — ship Go before the AddOn F5, as with v2.

### 10. `move_stop` (Go server → C# AddOn) — auto-breakeven

Moves an OPEN position's resting stop-loss to a new price WITHOUT closing it.
Used by auto-breakeven (once the trade is +N points in profit → stop → entry).

```json
{ "type": "move_stop",
  "payload": { "symbol": "MNQ", "signal_id": "<entry uuid>",
               "new_stop_loss": 30352.00, "timestamp": "RFC3339" } }
```

- The AddOn finds the live bracket by `signal_id` and MODIFIES THE SAME resting
  stop order IN PLACE: `SlOrder.StopPriceChanged = new_stop_loss` →
  `account.Change(SlOrder)`. Same order object, same OCO group, no new order and no
  cancel → the take-profit and the OCO group are never disturbed.
- **Why not submit-new-then-cancel-old (the 2026-08-07 fix):** the old AddOn created
  a NEW `StopMarket` in the SAME OCO group and cancelled the old stop. NT8 OCO
  cancels the WHOLE group when any member is cancelled, so the take-profit AND the
  new stop both died → NAKED position. Proven live 2026-08-07 11:25:05 (signal
  `b846e082…`: `-tp` Cancelled + both `-sl` orders Cancelled). `account.Change`
  never issues a cancel, so no cascade is possible.
- Guards: only acts when the stop is in a changeable state (`Working`/`Accepted`);
  no-op if the bracket already exited or the stop is already at that price (½-tick
  idempotency); on a non-changeable stop or a `Change` exception it replies
  `ack: move_stop_error` (not success) so Go re-arms/retries next cycle. Success
  replies `ack: move_stop`.
- **Additive frame:** an OLD AddOn (pre-`move_stop`) logs "unknown frame type" and
  ignores it — the original stop keeps protecting the trade. Activating breakeven
  therefore REQUIRES the paired redeploy (cp `ninjascript/*.cs` → AddOns → F5 →
  clean NT8 restart).

### 11. `feed_status` (C# AddOn → Go server) — P0 feed freshness

Sent on every NT8 price-feed connection-status transition, and again ~1/min from
the AddOn freshness timer. Carries the connection status PLUS the truthful bar
freshness, so Go can tell "callbacks flowing but bars DELAYED" apart from "fresh".

```json
{ "type": "feed_status",
  "payload": { "price_status": "Connected", "time": "RFC3339",
               "last_bar_t_ms": 1729xxxxxxxxx, "last_bar_arrival_ms": 1729xxxxxxxxx,
               "last_bar_symbol": "MNQ", "last_bar_tf": "1m", "mode": "unknown", "provenance": "bar_update" } }
```

- `price_status` — the NT8 price-feed connection status (`Connected` | `ConnectionLost` |
  `Connecting` | `Disconnected`). Same as before; Go gates opens/closes on it.
- `last_bar_t_ms` — **market** open timestamp (Unix ms UTC) of the newest bar the
  AddOn emitted across all subscriptions. `0` = no bar yet. THIS is freshness.
- `last_bar_arrival_ms` — wall-clock Unix ms UTC when that newest bar was emitted
  (arrival/liveness). Distinct from freshness: delayed bars arrive late.
- `last_bar_symbol` / `last_bar_tf` — identify the sample (`MNQ` / `1m`). This
  frame is **diagnostic only**: it reports the SINGLE newest bar across ALL
  subscriptions, so a fresh ES bar can mask a stale MNQ bar. Admission/gating
  must use the Go side's own symbol-scoped bar cache, NEVER this unscoped max.
- `mode` — **ALWAYS `"unknown"`** in this build. No supported NT8 API exposes the
  market-data subscription mode (`Delayed` vs `Realtime`); it is NOT derived from
  the account type. Reserved for when a real API is proven. Broker mode and bar
  freshness are independent: a missing mode is broker-mode unknown, never candle
  freshness unknown.
- `provenance` — `"bar_update"` | `"bars_historical"` | `"none"` — where the
  newest bar came from.

Additive: an OLD Go build ignores the new keys (it only reads `price_status`
/ `time`); a NEW Go build treats an absent key as unknown.

## Failure modes
- **TCP disconnect**: the server holds the signal queue; on reconnect, it sends pending signals with their original timestamps. The C# AddOn may reject signals older than 60s as stale (emits a `status=rejected` fill).
- **Heartbeat timeout**: the server closes the connection after 60s without an ack; the C# AddOn reconnects with exponential backoff 5s→60s.
- **Invalid frame** (bad length, >1 MB, malformed JSON): the receiver logs a warning and closes the connection; the other side reconnects.
- **Order rejection by NT8**: the AddOn emits a fill frame with `status=rejected`; the Go side logs the rejection and does NOT retry.

## Cross-references

- Go-side authoritative implementation: `provider/ninjatrader/tcp_server.go`.
- Go-side framing codec: `provider/ninjatrader/tcp_framing.go` (length-prefix + JSON envelope shared with this AddOn).
- Architectural rationale: `docs/adr/ADR-001-csv-bridge-vs-tcp.md`.
- Plan 1.5 spec: `docs/superpowers/plans/2026-05-22-nq-databento-ninjatrader.md` lines 4343-4447.
- Plan 1 critical-file integrity guard: `docs/adr/ADR-007-plan1-critical-file-integrity.md` (Plan 1.5 is purely additive — none of the CSV bridge files are modified).
- Plan 4.4 deep spec: same plan doc, Plan 4.4 Deep Spec section. Defines `bars_subscribe`, `bars_historical`, `bar_update`, `bars_unsubscribe` envelopes consumed by the new C# `VLBarsSubscriptionManager`.
- Plan 4.4 Stage 1 C# implementation: `ninjascript/VLBarsSubscriptionManager.cs`. Isolates BarsRequest logic from the proven signal/fill/heartbeat path in `VLTraderTCPClient.cs` (which gains only a field, a constructor call, and two switch cases).

## order_snapshot (F12, 2026-09-03) — AddOn → Go

The BROKER's working-order book. Every other frame in this protocol is an
EVENT; `order_update` fires on a state change, so a Go-side restart loses the
picture until the next change happens — which on a quiet book may be never.
Cutover leg 4 therefore had to read the Go side's own `armed_orders` ledger and
call it the broker's book.

Emitted (a) every `ORDER_SNAPSHOT_INTERVAL_MS` (30 s, riding the heartbeat loop)
and (b) immediately after any order state change.

**ACCOUNT-SCOPED.** `Account.Orders` is an account collection and the AddOn holds
no persistent per-instrument handle, so one frame covers the account and every
order carries its own `symbol`. The Go side files the book per account and
filters by instrument. This is what keeps an EMPTY book representable: an account
with no working orders still emits `orders: []`. **"No orders" and "no answer"
are different claims** and leg 4 must be able to tell them apart.

```json
{"type":"order_snapshot","payload":{
  "account":"Sim101",
  "build_id":"2026-09-03-f12",
  "emitted_at_ms":1788480000000,
  "reason":"periodic|state_change",
  "orders":[
    {"order_id":"NT-1","name":"VL-S1-entry","action":"buy|sell",
     "type":"limit|stop|stop_limit|market","limit_price":29450.25,"stop_price":0,
     "quantity":1,"filled":0,"state":"Working","oco":"oco-1","symbol":"MNQ"}
  ]}}
```

Terminal orders (`Filled`, `Cancelled`, `Rejected`, `Expired`, `Unknown`) are
omitted by the AddOn — sending the whole history every 30 s would grow without
bound. The Go side filters again; **one definition of "working" lives in Go**
(`NT8Order.IsWorking`), so the two cannot drift on what the word means.

**STALENESS IS A SHARED CONSTANT.** The Go side calls a book older than
**2 × 30 s** stale (`trader.DefaultOrderSnapshotSecs`, env
`NT8_ORDER_SNAPSHOT_SECS`). The AddOn's `ORDER_SNAPSHOT_INTERVAL_MS` must match.
Changing one without the other changes what "stale" means on only one side.

**Age is measured against RECEIPT, not `emitted_at_ms`.** Those are two machines'
clocks, and a Windows-side skew must never make a stale book look fresh.

### build_id on `hello` and `heartbeat`

`hello` now carries `build_id` alongside `protocol_version` and `source`
(`omitempty` — an older AddOn's wire stays byte-identical), so the running DLL is
identifiable from the FIRST frame. `heartbeat` has carried it since E7.

**This is the only honest answer to "which DLL is NT8 running".** `VL_BUILD_ID` in
this repo is what we INTEND to be running; NT8 keeps executing whatever was last
compiled with F5. The Go boot line prints
`build_id=<received> expected=<source> match=yes|NO` and says **NO** until a frame
proves otherwise — a change to a distributed system is proven by a received
frame, never by a ledger write on the sending side.

### Go receive extension: placement truth (2026-09-07)

`fill` and `order_update` accept optional `reason` (JSON string). On an entry
rejection Go stores that text verbatim. The deployed `2026-09-07-h1` AddOn
**does not emit this field** for these frames; Go records
`reason unavailable (NT8 frame omitted reason)` when it is missing/blank.
The C# producer is explicitly deferred to the next owner-run AddOn wave.
This additive receive-only extension does not change the protocol version or
claim that h1 supplies rejection reasons.

### `order_update` cancel-report echo (2026-10-03-c1) — AddOn → Go

The cancel-report regime (`CANCEL_CONFIRM_REQUIRE_REPORT`, default OFF) settles
a cancel ONLY on a POSITIVE per-order terminal report. The `order_snapshot`
deliberately omits terminal orders (Filled/Cancelled/Rejected/Expired are
history — C# D3, 2026-09-07), so absence from a book cannot distinguish
"cancelled" from "never answered".

From build `2026-10-03-c1` the AddOn emits, on EVERY `cancel_order` receipt, an
`order_update` frame for the target order whose payload carries the new field:

| field | type | meaning |
|---|---|---|
| `cancel_report` | bool | `true` marks this frame as the cancel-request echo, as distinct from a state-change event |

The echo carries the order's CURRENT state (`state` field, unchanged semantics):
for an order still resting that is `working`/`accepted`; for one already
terminal it is `filled`/`cancelled`/`rejected`. The real terminal transition
follows via the normal `OnOrderUpdate` stream, which continues to emit
`state=cancelled` etc. The echo BYPASSES the per-order-name state dedupe — it
is the report the gate waits for, not a state-change event.

**Fail-closed by construction.** If the target order is not found in the
account's order collection (never placed, or purged), the AddOn emits NOTHING.
The Go side then records no report, the row stays `cancel_pending`, the slot
stays BUSY, and a timeout prints the owner-visible census WARN. An absence the
AddOn cannot explain is never dressed up as a report.

Go-side gates, all keyed on the build id (bytewise date-prefix floor, same rule
as every other capability):

- `MinAddonBuildCancelReport = "2026-10-03-c1"` (`provider/ninjatrader/tcp_framing.go`)
- an AddOn below the floor, while the regime is ON: no cancel confirms, no
  re-arm, no stop-entry placement — fail-closed, owner-visible WARN.
- the regime is OFF by default; with it OFF this frame is received and ignored
  (the field is additive), and the bot is byte-identical to today.


Entry `signal.timestamp` is UTC command creation time (RFC3339 with fractional
seconds), independent of the market bar close used to compose entry prices.
Go checks that payload timestamp before enqueue and again immediately before
writing, including reconnect/retry. Missing, invalid, future, or older-than-60s
payload clocks are refused with the measured age (or age unavailable) logged.
Retries retain the original timestamp. This does not make stale market data
fresh or bypass any existing data/entry gates.

The armed ledger registers `signal_id` and `place_pending` atomically before
sending. Only a received live entry `order_update` or fresh `order_snapshot` naming
that exact entry promotes to `working`;
a received entry rejection (`fill.status` or `order_update.state`) settles as
`rejected`. Protective-leg updates cannot promote or reject the entry row.
A local socket return is not broker acceptance. Unanswered placements retain
their pending state and slot; a queue-age refusal is logged, never presented as
an NT8 rejection or silently re-authorized as another placement.

## Installation maintenance hold (W-ONE-BUTTON M2, 2026-09-22) — build `2026-09-22-m2`

A partner update holds the whole installation (`data/updater/hold.json`) while it
drains. Go refuses new entries on every path first; these two frames are the
AddOn's half. **Additive; protocol version unchanged (3).**

### `maintenance` (Go server → C# AddOn)

```json
{ "type": "maintenance", "payload": { "held": true, "job_id": "upd-2026-09-22-01" } }
```

- Sent **only while a hold is present**: at accept (after the account allowlist,
  **before** the queued-signal flush), on change, and **re-sent every 5 s** so each
  ack carries a fresh census. When the hold clears, **one** `{"held": false}` goes to
  a connection that was told it was held. **With no hold file nothing is sent**, so
  the wire of an installation that never updates is byte-identical to before M2.
- `job_id` is omitted when released. A corrupt hold file is sent as held with no
  `job_id` (fail-closed).
- AddOn: while held, `HandleSignal` **refuses every new entry** with the existing
  `fill status=rejected` frame. It never touches protection, brackets on fill,
  part-fill amends, flatten, cancel or modify. A `maintenance` frame without a
  boolean `held` is treated as **held**. The AddOn resets to not-held on every
  (re)connect: a hold belongs to the connection it was sent on, and Go re-sends it
  at accept.

### `maintenance_ack` (C# AddOn → Go server)

```json
{ "type": "maintenance_ack", "payload": {
    "held": true, "job_id": "upd-2026-09-22-01", "queued_commands": 0,
    "build_id": "2026-09-23-m21",
    "connections": [ { "sim": true,  "connected": true,  "settled": true },
                     { "sim": false, "connected": false, "settled": true } ],
    "accounts":    [ { "sim": true, "positions": 0, "working": 0 } ] } }
```

- Sent in answer to **every** `maintenance` frame.
- **No names, ever.** Flags and counts only: this repo is public and Go logs the ack.
- `connections[]`: every connection in `Connection.Connections`. `sim` is true only
  when **every** account seen on that connection is a SIM account (`IsSimAccount`);
  a connection with no account seen reads **non-SIM** (fail-closed). `connected` is
  `Status == ConnectionStatus.Connected`. `settled` (M2.1) is `Status` being Connected
  or Disconnected; any other state (Connecting, ConnectionLost …) cannot vouch for
  the zeros reported for its accounts, and the gate fails on it. An ack without
  `settled` (an older build) reads false: fail-closed.
- `accounts[]`: every account in `Account.All`. `positions` counts non-flat
  positions. `working` counts orders **of any action** in any state except
  Filled / Cancelled / Rejected (Unknown counts as working): a resting exit can
  reverse a flat account, so exits and protection are counted too.
- `census_error` (with `connections` / `accounts` **absent**) when the AddOn could not
  take the census. It carries the exception type only, never the message, which could
  carry an account name. Go never reads an absent list as an empty one.
- `queued_commands`: the AddOn executes frames synchronously on its read thread, so
  when the ack is written every earlier frame has already run. The depth is **0 by
  construction**. A future asynchronous dispatcher must report its real depth.
- The census takes each NT8 collection under **its own** lock and counts outside it; it never
  holds one lock while taking another, because it runs on the read thread that also carries
  close and protective frames (M2.1).
- Go records the ack on the **current connection's record only**. A reconnect
  starts a fresh record, so connection N's ack is never reported for N+1.

**What Go's installation gate does with it (CTO ruling Q1):** it fails on
- no ack for the current connection, or a stale one;
- an ack for another job;
- a census error or an absent list;
- **any connected non-SIM connection**;
- **any position or working order on any account.**

An AddOn older than `2026-09-22-m2` never acks, so the gate reads `addon_ack: n/a` and **fails**.

### `hello` epoch fields (CTO ruling Q3)

`hello` (AddOn → Go) gains additive, `omitempty` fields that identify **this
activation**, so an update verifier can bind "the new build is running" to
evidence rather than to the hand-set `VL_BUILD_ID` (M1 finding F4):

| field | meaning |
|---|---|
| `nt8_pid` | `NinjaTrader.exe` process id |
| `nt8_start_ms` | that process's start time, Unix ms UTC |
| `assembly_mvid` | module version id of the loaded NinjaScript assembly; **changes on every compile** |
| `source_hash` | SHA-256 of `AddOns\VLTraderTCPClient.cs`, taken when the AddOn **activates** (`State.Active`), not at the first hello, so a copy made before the next F5 cannot change it (M2.1). Omitted when unreadable |
| `activation_nonce` | minted once per AddOn activation |

A value the AddOn cannot read is **left out**, never guessed. The Go reply sets none of them; its bytes are `{"protocol_version":3,"source":"vl-go"}`, pinned by `TestGoHelloReplyIsByteIdentical` (`provider/ninjatrader/maintenance_wire_test.go:270`). Go stores each connection's hello, together with
its `accept_seq`, monotonic accept time and `remote_port`, as that connection's record.
The verifier binds to that record, **never** to `FarSideBuildID()`. `VL_BUILD_ID` keeps
its ISO-date prefix, because the capability floors compare it bytewise.

### `connect_key` on `hello` (W-FRIEND-HOSTED)

`hello` (AddOn → Go) gains one additive, `omitempty` field for the friend-hosted
deploy (release #37): `connect_key` (string). The AddOn reads it from
`Documents\NinjaTrader 8\VL\connect.json` (`connect_key`); with the file absent
the field is omitted, keeping the wire byte-identical to today.

The Go server checks it only when `NT_CONNECT_KEY` is set in the friend's
`.env`. A hello that omits the key, or whose key does not match (compared with
`crypto/subtle.ConstantTimeCompare`), is refused **before** anything is accepted
— no hello reply, no allowlist flush, no queued signal, no bars subscribe — and
the refusal is counted (`nt_connect_key_refused`). Unset `NT_CONNECT_KEY` =
today's behaviour, byte-identical. The key is never logged and never appears in
the Go reply.

## `signal.stop_limit` (2026-10-03-c2) — mentor stop-LIMIT entries (PR B)

The `signal` payload gains `stop_limit` (bool, omitempty). When true and
`order_type` is `stop_entry`, the AddOn builds `OrderType.StopLimit` with
`LimitPrice == StopPrice` — the entry fills at its price or misses, never a
stop-MARKET (D1.4 p1 @24:41, p2 @00:00). Go sets the flag for EVERY
mentor-origin stop entry (since 2026-10-04 no environment variable gates it) and
only when the far side proves `MinAddonBuildStopLimit` = `2026-10-03-c2`
(fail-closed: an older AddOn would build StopMarket and fill sloppily, so the
arm is refused instead). A non-mentor stop entry keeps the byte-identical
stop-market wire.

N12: with limit == stop and Day time-in-force, a gap through the trigger leaves
a RESTING limit that can fill later at a stale price. Go closes that window
with a per-order EXPIRY, authored by the mentor evaluator's intent, not a
blanket timer: armed_orders.expiry_ms will be stamped when the mentor injector
lands (DS-102, #316 — a level touch or a single ISB expires at the close of
the NEXT 1m candle; ISB stacking is extended while the candles stay inside and
cancelled at the 4th; the swing runs its 5m rule). Stop-limit + expiry apply
to MENTOR-MODE arms ONLY, and the discriminator is the arm's EXPLICIT origin
(armed_orders.origin = 'mentor', stamped by the mentor injector), never the
expiry as a proxy: mentor + knob ON + expiry_ms > 0 routes the stop entry
through the limit variant; mentor + knob ON + no expiry is REFUSED fail-closed
with a reason + counter and NO stop-market fallback; a non-mentor arm takes
today's stop-market path whatever its expiry, and the knob OFF is that same
path for everyone. At now >= expiry_ms the
armed pass sends the cancel_order frame on the SAME pass (an expired arm that
was never placed — armed, no signal id — ends terminal 'expired' in the
ledger); a row with no expiry is never auto-cancelled. The AddOn needs no new
frame for this.

## Split legs (REVIEW-353 / REVIEW-SPLIT-2, wire v4) — build `2026-10-04-d1`

One mentor entry of n contracts takes half off at its own target and runs the
rest. It stays ONE entry order and ONE signal id; the AddOn builds TWO OCO
pairs on the fill. Go sends the split only when the far side has proven
`MinAddonBuildSplitLegs` (`2026-10-04-d1`); an older AddOn gets the single
bracket, byte-identical.

**`signal` (Go → AddOn), additive:**

- `leg1_qty` (int): leg 1's contracts. Absent/0 = the single bracket. The
  runner (leg 2) is `filled − leg1_qty`, so Go sends `leg1_qty = n − runner`.
  With the spent-day cap (runner ≤ 2), the contracts the cap removes from the
  runner go to leg 1. The AddOn builds the leg-2 pair only once the fill
  exceeds `leg1_qty`.
- `leg1_tp` (float): leg 1's own take-profit, rounded to the nearest tick by
  Go and on the profit side of the entry. A leg-1 TP that fails either check
  drops the split; the single bracket is sent instead.

**Order names under the one signal id:** leg 1 = `<sid>-sl` / `<sid>-tp`
(one OCO pair), leg 2 = `<sid>-sl2` / `<sid>-tp2` (a second OCO pair).

**`move_stop` / `modify_bracket` (Go → AddOn), additive:**

- `leg` (int): 1 = leg 1 only, 2 = leg 2 only, absent/0 = every live leg.
- A terminal leg (e.g. leg 1 after its TP filled) is skipped. The frame errors
  only when no selected leg is live.
- Go's stop-widen ban is judged per leg (`<sid>#leg1` / `<sid>#leg2`).

**`position_close` (AddOn → Go), additive:**

- `leg` (int): which leg exited — 1 (`-sl`/`-tp`) or 2 (`-sl2`/`-tp2`). 0 or
  absent means the whole position (manual close, flatten, or a single bracket).
- Go adds the leg to the exit-receipt identity only when it is > 0. Two
  same-time stop exits of equal size (2+2) then stay two receipts, and a
  single-bracket receipt key is unchanged from before the split.
- The exit-drive record for the signal is kept while either leg is live; it
  is dropped when the last leg exits.

## Leg-3 bracket (release #31, wire v5) — build `2026-10-16-a`

The runner of ≥ 2 contracts sells half (rounded down) at the first line beyond
the leg-1 exit (near old high/low → EMA 34 → next level [D3.3 p1 @04:11–04:17]);
the rest trails as today. It stays ONE entry order and ONE signal id; the AddOn
builds a THIRD OCO pair on the fill. Go sends the leg-2 split only when the far
side has proven `MinAddonBuildLeg3` (`2026-10-16-a`); an older AddOn gets the
2-pair plan, byte-identical. 5 → 3 / 1 / 1; 3 → 2 / 1 (no leg 3).

**`signal` (Go → AddOn), additive:**

- `leg2_qty` (int): the runner's first partial. Absent/0 = the 2-pair plan
  (leg 1 + the whole runner). leg 3 = `filled − leg1_qty − leg2_qty` (the rest,
  TP = `take_profit`); the AddOn builds the leg-3 pair only once the fill
  exceeds `leg1_qty + leg2_qty`.
- `leg2_tp` (float): the runner's first partial take-profit (the first line
  beyond the leg-1 exit), rounded to the nearest tick by Go and STRICTLY
  between leg 1's TP and the trade target. A leg-2 TP that fails drops leg 2
  (the 2-pair plan stands).

**Order names under the one signal id:** leg 1 = `<sid>-sl` / `<sid>-tp`, leg 2
= `<sid>-sl2` / `<sid>-tp2`, leg 3 = `<sid>-sl3` / `<sid>-tp3` — three OCO
pairs.

**`move_stop` / `modify_bracket` (Go → AddOn), additive:**

- `leg` (int): 1 = leg 1 only, 2 = leg 2 only, 3 = leg 3 only, absent/0 = every
  live leg.
- A terminal leg is skipped. The frame errors only when no selected leg is live.
- Go's stop-widen ban is judged per leg (`<sid>#leg1` / `<sid>#leg2` /
  `<sid>#leg3`).

**`position_close` (AddOn → Go), additive:**

- `leg` (int): which leg exited — 1 (`-sl`/`-tp`), 2 (`-sl2`/`-tp2`) or 3
  (`-sl3`/`-tp3`). 0 or absent means the whole position.
- The exit-drive record for the signal is kept while any leg is live; it is
  dropped when the last leg exits.


## Real account (2026-11-29) — build `2026-11-29-t` (first: `-r`)

ONE owner-confirmed real (non-SIM) account per trader, one in the whole bot.
Ships OFF on the Go side (`VL_REAL_ACCOUNTS=on` enables real entries). The
frames are additive: `PROTOCOL_VERSION` is unchanged.

### `real_account_auth` (Go server → C# AddOn)

```json
{"type":"real_account_auth","payload":{"seq":7,"accounts":[{"account":"LTE05060792090002","trader_id":"t1","entries":true,"max_qty":1}]}}
```

- Sent on EVERY connect and reconnect, right AFTER `account_register` (the real
  account is also in that allow-list, and the AddOn checks both) and before the
  queued-signal flush; and again on every change.
- The FULL set each time: it REPLACES the AddOn's set. An EMPTY `accounts` list
  is legal and revokes every entry right (unlike `account_register`).
- `seq` is seeded PER BOT PROCESS from the clock (UnixNano at server start,
  ≈1.8e18 — a whole number the AddOn parses as `long`) and rises on every
  change, so it is never 0: the first frame on a connect with nothing confirmed
  is a VALID empty set. On the SAME connection the AddOn ignores a `seq` older
  than the one it holds. Each NEW TCP connection resets the AddOn's seq floor
  (`ResetSeqFloor`, build `-s`) and KEEPS its map: a restarted bot (NT8 kept
  running) is accepted — including a Stop (`entries:false`) — and retained exit
  rights survive until the new set replaces them.
- `entries` = new entries allowed (Go: state confirmed AND `VL_REAL_ACCOUNTS=on`);
  `false` = exits only. `max_qty` = the AddOn refuses a real entry above it.
- There is no exit flag: a listed account may always be exited. An account
  dropped from the list is kept EXITS-ONLY while it holds a position or a
  working order.
- When an account loses its entry right (`entries:false`, dropped, retained),
  the AddOn cancels that account's RESTING entry orders (`workingEntries`:
  armed limit / stop entries) at once — entries only; stops, targets and the
  bracket bookkeeping are never touched (build `-s`). After an NT8/AddOn
  restart `workingEntries` is empty, so the AddOn also scans the Orders of every
  non-SIM account it knows (the real set or the session allow-list) that has no
  entry right, for the BOT's own resting entries — uuid-named, entry action
  (Buy / SellShort), no OCO group (`VLRealAccountAuth.IsRestingBotEntry`) — and
  cancels those; never a bracket leg, an exit or the owner's manual order
  (build `-t`).
- Strict parse: a malformed payload (seq ≤ 0, missing account/trader_id,
  non-bool entries, non-integer max_qty, duplicate account) is refused whole and
  changes nothing.

### `real_account_auth_ack` (C# AddOn → Go server)

```json
{"type":"real_account_auth_ack","payload":{"seq":7,"accounts":["LTE05060792090002"]}}
```

The AddOn acks the set Go sent. Go counts the ack only on the current
connection, for the current `seq`, with exactly the names it sent; a change or a
disconnect retires it. No real entry is sent before the ack.

### What the AddOn does with the set

- Entry: the ACTIVE account guard stays SIM-only; a real entry must NAME its
  account. The named target passes `IsSimAccount || AllowsEntry`, then the
  second wall: a stop present, `1 ≤ qty ≤ max_qty`, the account flat, and no
  working ENTRY order already resting on the account (any non-terminal
  entry-shaped order, the owner's own included — `VLRealAccountAuth.IsWorkingEntryOrder`,
  build `-t`). The session-account check (`IsSessionAccount`) still applies.
- Cancel (`cancel_order`, build `-t`): when `workingEntries` has no entry for the
  signal (an NT8/AddOn restart empties it), the AddOn looks in the Orders of the
  NAMED account when it is non-SIM — or, with no account named, of every non-SIM
  account in the real set — for the non-terminal ENTRY whose Name IS the signal
  id (entry action, no OCO group, the id not a `-sl`/`-tp`/`-sl2`/`-tp2`/`-sl3`/
  `-tp3`/`-lx` bracket or exit name: `VLRealAccountAuth.IsEntryOrderToCancel`)
  and cancels it. The cancel-report echo is then read from that order's own
  account (or the named non-SIM account), not the active SIM account. A SIM
  account never takes the fallback: SIM behaviour is unchanged.
- Close: a non-SIM account is closed only when the frame NAMED it and it is listed.
- Protective stop: a named listed account, REDUCE-ONLY: a position on the same
  side must be open, `qty ≤ held`, and `qty + working stop qty` (stop orders on
  the exit side for that account/instrument; targets not counted) `≤ held`
  (`VLRealAccountAuth.CheckProtectiveStop`, build `-s`). Go mirrors `qty ≤ held`.
- Streams: positions, balances, order snapshots and position updates include
  listed accounts.
- `account_select` stays SIM-only.

### Compatibility

- An OLDER AddOn has no handler: the dispatch else-branch logs `unknown frame
  type real_account_auth` and ignores it — SIM-only. It never acks, so Go never
  sends a real entry (and Go also requires `FarSideProven(build, 2026-11-29-t)`;
  a round-1 `-r` or round-2 `-s` AddOn acks but does not count — `-s` cannot
  withdraw a real resting entry after an NT8 restart).
- An OLDER Go never sends the frame: a NEW AddOn's set stays empty — SIM-only.
- An AddOn restart (NT8 restart) starts with an empty set until Go re-sends.
- A bot restart (NT8 keeps running): the new connection resets the AddOn's seq
  floor, so the new process's set is accepted and acked.

## Connected gate (2026-12-05) — build `2026-12-05-a`, revised in `2026-12-05-b`

**`2026-12-05-b` (review round 2) replaces the connection rule of `-a`** (the
`-a` text below is kept as the record): the connection that must read
`PriceStatus == Connected` is the one that SERVES the requested instrument
(`Instrument.GetMarketDataConnection()`, a public NinjaTrader.Core instance
method — present in the box's NinjaTrader.Core.dll, read by reflection; when it
returns null, throws, or names a connection not in `Connection.Connections`,
EVERY price connection — every connection whose `PriceStatus` is not
`Disconnected` — must qualify instead), never "any" connection (this box runs two
price connections, `"lucid "` and `"tardeify"`), and it must have read
`Connected` WITHOUT A BREAK for `ConnectedStableMs` = 30 s, counted from the
AddOn's start (a connection already Connected then) or from its last transition
into `Connected` (every `ConnectionStatusUpdate` carries the connection's name
and its previous status to `OnDataConnectionStatusChanged(name, status, prev)`;
any other status stops the clock). Reason: the crash came 19 ms after
`HdsClient.ProcessStartupInfo` pushed the trading-hours updates
(trace.20261205.00001 ~147–175), and that push is NOT ordered after `Connected`
(the 15:09 run: it arrived 1.3 s BEFORE "lucid" read Connected), so "Connected
now" is no proof NT8 has settled. The retry is scheduled for the moment the
window completes; the trading-hours grace (2 min) counts from the same clock;
`GateRetryTick` probes FIRST and then takes the queue in one `subsLock` section.
A history pull is gated on ITS contract's serving connection. The `barsBack`
(count) form of `BarsRequest` is KEPT: the `(instrument, from, to)` form would skip
NT8's count-to-days conversion (`GetNewLookBackDays`/`CountTradingDays`, the crash
path) but cannot give Go the same bars — a calendar window holds a variable bar
count (weekends, holidays, the daily break, early closes), so it either delivers
fewer than `bars_back` (Go sees less history than today) or over-fetches by an
unknown margin — and that NT8's from/to path never walks the session iterator is
not provable from the public API. Expect the first bars ~30 s after NinjaTrader
opens or reconnects. Still no wire change.

### `2026-12-05-a` (the first version, superseded above)

No wire change: `PROTOCOL_VERSION`, every frame and every field are unchanged.
This section records a TIMING rule the AddOn now keeps on its side of the wire.

- The AddOn makes NO NinjaTrader bars request — a `bars_subscribe`'s
  BarsRequests, the reconnect/watchdog rebuild (`OnConnectionReconnected`), or a
  `bars_history_request` pull — until BOTH hold (`VLBarsRequestGate.WaitingFor`):
  at least one NT8 connection reports `PriceStatus == Connected`, and the
  trading-hours template the requests use (`CME US Index Futures ETH`) is loaded
  with at least one session. A template that still cannot be read 2 minutes after a
  connection first read Connected no longer blocks (the request then uses the
  instrument's own hours, as before the gate); the connection rule never lapses.
- `bars_subscribe` received earlier is QUEUED per symbol (a second one for the
  same symbol merges: the union of timeframes, the deeper `bars_back`), logged
  with what it waits for, and run on the next connection-status change (after a
  2 s settle) or on a bounded backoff (2 s, 4 s, 8 s, 16 s, 32 s, then every
  60 s). Its `instrument_info` / `subscribed` / `subscribe_error` answers are
  sent when it RUNS, never earlier: Go keeps the symbol `pending` meanwhile.
  A `bars_unsubscribe` withdraws a queued subscribe for that symbol.
- A deferred rebuild keeps the live requests untouched until the gate opens.
- `bars_history_request` that arrives early is ANSWERED at once with
  `bars_history_error` reason `unavailable: NT8 is not ready to serve bars yet —
  waiting for …; retry later` (the Go side owns the retry).
- Order, exit, protection, account and position handling never wait on this gate.

Why: on 2026-12-05 13:18:18 CT a `bars_subscribe` (MNQ/ES, `bars_back` 2000)
arrived while the only data connection was still `Connecting` and NT8 was
loading its trading-hours templates; NT8 crashed at 13:18:20 with an unhandled
`ArgumentOutOfRangeException` in `SessionIterator.GetNextSession` ←
`BarsSeries.CountTradingDays` ← `RequestBarsBackSeriesRec` on its own thread-pool
callback — a place no AddOn try/catch can reach.

## Contract roll (2026-12-07) — build `2026-12-07-a` (fix/contract-roll-1207, live audit P1-A)

**Why.** NT8 resolves an ORDER's contract at send time (`VLInstrumentLookup.Resolve`
→ `MasterInstrument.GetNextExpiry(DateTime.Now)` — its front month), but the
bars stay on the contract their `BarsRequest`s were opened on until a rebuild, and
before this build the rebuild told Go nothing. NT8's own rollover table
(`MasterInstrument.RolloverCollection`, read from `NinjaTrader.sqlite`
2026-12-07) makes **MNQ 03-27 the front month on 2026-12-14** (ES/NQ/MES the same
day). Across that switch orders would have gone to March while every price the
bot read was December; closes would have flattened March, not the December
position. `PROTOCOL_VERSION` stays 3; every change is ADDITIVE.

### `signal.contract` (Go → AddOn, optional)

- Go stamps the contract its BARS are on (the latest `subscribed` ACK's name) at
  the `SendSignal` chokepoint — every entry kind (market, limit, stop_entry).
  Absent when no ACK has named one (and absent from an older Go).
- The AddOn places the entry only when the frame's contract, NT8's front month
  and the AddOn's own bars subscription for the symbol name the SAME contract
  (`VLContractRoll.EntryRefusal`); otherwise it is REFUSED with a `fill`
  `status:"rejected"` and a WARN naming all three. An absent field skips only the
  frame comparison (front month vs the AddOn's bars still applies). When present,
  the order is built on the instrument resolved BY THAT NAME.
- EXIT frames (`close_position`, `place_protective_stop`, `move_stop`,
  `modify_bracket`, `cancel_order`) carry NO contract, deliberately: the AddOn
  acts on what the account HOLDS (below), and a second name on the wire could
  only disagree with it.

### Exits act on the HELD contract (AddOn side, no wire change)

- `close_position`: the contracts flattened are every contract of the root the
  named account holds a position on, then every contract it has working orders
  on; the front month only when it holds and works nothing
  (`VLContractRoll.CloseContracts`). A front month NT8 cannot resolve no longer
  refuses a close by itself. The flatten is SIDE-AGNOSTIC across those contracts:
  a December LONG plus a March SHORT, closed by one `close_position`, flattens
  BOTH (NT8's `Account.Flatten` takes instruments, not sides). Operational rule:
  be flat across NT8's switch, so no bot position straddles it (0 of 1449 closed
  positions since 2026-09-21 were held > 24 h; max 10.9 h). A limit exit (`limit_price`) is placed only when ONE
  contract is held; two held months take the market flatten of all of them.
- `place_protective_stop`: on the contract held on the position's side (two
  months on that side: the one whose quantity equals the request, else the older
  month); nothing held at all → the front month (as before); held only on the
  OTHER side → not placed (`place_protective_stop_error`), a stop there would
  open or add.
- Bracket legs placed on a fill already used the entry order's own instrument.

### `subscribed` on every rebuild + new fields (AddOn → Go)

- The ACK is now sent by EVERY path that (re)opens subscriptions: `bars_subscribe`
  AND the rebuild (`OnConnectionReconnected` — the NT8 reconnect, the watchdog's
  75-min backstop, the fast guard, and the new front-month move) — one per symbol.
- The watchdog asks NT8 for the front month once a minute; when it no longer
  names the contract the subscriptions are on, it rebuilds (WARN `CONTRACT ROLL`),
  and that rebuild's ACK names the new contract (Go's roll wave then purges the
  ring and reseeds, as since 2026-09-10).
- A rebuild that MOVES the contract does not carry the old contract's dedup
  cursor (`LastEmittedTimeUtcMs`) onto the new request: the new contract's whole
  historical replay is emitted (Go has just purged its ring). A same-contract
  rebuild keeps the cursor (no duplicates). Harness K6 (audit-fix 2026-12-08).
- Additive fields: `front_month` (the contract an order resolves to at that
  instant), `next_contract`, `next_roll_at_ms` (the NT8 PC's LOCAL midnight of the
  rollover date, UTC epoch ms — NT8 compares that date with `DateTime.Now`),
  `next_roll_date` (`yyyy-MM-dd`). The next contract is the first contract month
  AFTER the one NT8 trades now (keyed on the month, not on "date after now": a
  table date that has passed while NT8 has not switched is still reported).
  Fields NT8 cannot give are OMITTED, never guessed.

### `heartbeat.contracts` (AddOn → Go, every 30 s)

`[{symbol, front_month, bars_contract, next_contract, next_roll_at_ms,
next_roll_date}]` — one row per subscribed symbol. Go records it (and the ACK's
fields) as the ORDER side of the contract (`TCPServer.OrderContract`), with its
receipt time.

### Go: the pre-roll gate (`trader/contract_preroll.go`, gate class `contract_preroll`)

For an AddOn ≥ `MinAddonBuildContractRoll` (`2026-12-07-a`) NEW entries are
refused (exits, stops, closes never ask): while no ACK has named the bars
contract or no fresh report (≤ 95 s) has named the order contract; while they
differ; and from **24 h** before NT8's next rollover until the bars and the orders
both name the new contract. A roll the running Go process OBSERVED (an ACK naming
a different contract than the previous one this process) then holds new entries
in state `post_roll` until a restart (audit-fix review P1, 2026-12-08): the ring
was purged and the mentor state was seeded on the old contract, and only a boot
re-seeds it; a process whose first ACK names the new contract is not a roll and
opens normally. One P0 `contract_mismatch` push (event `post_roll|…`) says
"Contract rolled — new entries held until the bot is restarted"; a `pre_roll`
still standing 12 h after NT8's table date pushes once (event
`pre_roll_overdue|…`). Below that build (or when NT8 names no next
rollover) a date window on the bars contract applies: third-Friday expiry − 8
days through the expiry day. A mismatch that outlives 2 minutes raises the P0
`contract_mismatch` (one owner push per episode, box-level). The boot line
`📜 contract orders-vs-bars` and `/api/health nt8.<trader>.contract` show bars,
orders, match, NT8's next rollover and the gate.

### Compatibility (proven 2026-12-07)

- OLD Go (6b1979a20) + NEW AddOn: the extra ACK/heartbeat fields are ignored, the
  bars contract and build id are recorded as before, the link stays up, a
  repeated same-contract ACK is not a roll (`TestOldGoReadsNewAddonFrames` run in
  a copy of the live tree). Old Go sends no `contract`: the AddOn still refuses an
  entry whose front month differs from its own bars (protective), otherwise places
  it as before.
- NEW Go + OLD AddOn: the old `HandleSignal` reads only named keys (`TryGetValue`),
  so `contract` is ignored; the old AddOn sends no report, so Go's gate falls back
  to the date window.

## Audit-fix round 3 (2026-12-08) — build `2026-12-08-a` (release/audit-fix-1207)

No frame is removed and `PROTOCOL_VERSION` is unchanged. One additive field;
the rest is AddOn behaviour behind existing frames.

### `subscribed.front_source` (AddOn → Go, additive)

| field | type | meaning |
|---|---|---|
| `front_source` | string | how `VLInstrumentLookup.Resolve` found `resolved_contract`: `rolling->MNQ 03-27` (NT8's OWN front month — its rolling name + MasterInstrument rollover expiry; bare `rolling` likewise) or `date-rule-fallback` (NT8 refused that and the AddOn's expiry-minus-8 date rule named it). |

Go records it on the roll event (`ContractFact.RollSource`). The pre-roll gate
latches `post_roll` (entries held until a restart) only on a roll whose ACK
names NT8's table (`ntwire.RollFromNT8Table`); an older AddOn that sends no
`front_source` keeps the fail-closed latch. The AddOn's front-month watchdog
(`CheckFrontMonthRoll`) rebuilds the bars only on `VLContractRoll.RollTrigger`
(NT8's own front month moved), never on the date-rule fallback, which names the
next month from Thu 12-10 while NT8 switches Mon 12-14 — that is WARNed once per
(symbol, name) and not acted on (harness K7).

### `modify_bracket` with no in-memory bracket (AddOn side, no wire change)

After an AddOn or NT8 restart `placedBrackets` is empty while NT8 restores the
GTC `-slN`/`-tpN` orders; every `modify_bracket` used to be refused
(`modify_bracket_error`). Now `ModifyRestoredBracket` reads the account the frame
NAMES (`account`, else the active account; a non-SIM account only when named and
owner-confirmed), selects the leg's OWN orders by exact name
(`VLBracketRecovery.SelectRestoredLegOrders`) and `Change`s only those. A TP is
re-priced only when the leg's own stop is live in the SAME OCO group (NT8 cancels
it when the TP fills); a missing partner, two live orders of one name, or no live
order of the leg refuse with `modify_bracket_error` as before. Nothing is ever
submitted, cancelled or flattened on this path, and never more than the leg.
`placedBrackets` is not rebuilt. Harness B1-B8; Go source-shape pin
`TestR3F2ModifyBracketRecoversRestoredOrders`.

### `close_position` / `place_protective_stop` on a failed positions read

`HeldPositions` returns null on a read failure (it used to return the partial or
empty list, which read as "nothing held" and sent the close / stop to the front
month). `VLContractRoll.ProtectiveStopContract(null, …)` and
`CloseContractsOrRefuse(null, …)` refuse; a failed working-order read refuses a
close only when nothing is held. The refusal is the existing
`position_close_rejected` / `place_protective_stop_error`; Go retries. Harness
S7, C7-C10.

### Go: bars carry their frame's contract (no wire change)

Every bar frame names its `contract` (AddOn 2026-09-11+). The Go drain
(`applyBarIngest`) now applies a frame only when that contract is the one the
latest `subscribed` ACK named (a frame queued before a roll ACK and drained
after it is dropped, counted `StaleContractFramesDropped`), stamps it on every
bar (`Bar.Contract`, Go-side, `json:"-"`) and the ring and the store keep that
stamp; the persist worker no longer stamps the contract current at FLUSH time.
`ringRollMu` orders the roll's purge against the drain's check + ring write.

## Audit-fix round 4 (2026-12-08) — build `2026-12-08-b` (release/audit-fix-1207)

No frame is removed and `PROTOCOL_VERSION` is unchanged. Two additive receipt
fields; the rest is AddOn behaviour and frame ORDER behind existing frames.

### `subscribed` — sent BEFORE the symbol's requests; the fallback never moves the bars

- `HandleBarsSubscribe` and the rebuild (`OnConnectionReconnected`: a data
  reconnect, the stall watchdog, the fast guard, a front-month move) send each
  symbol's `subscribed` ACK BEFORE its `Subscribe`/`BarsRequest.Request` calls
  (NT8 runs the historical callbacks on its own threads; an ACK sent after them
  let the new contract's `bars_historical` reach Go first). The rebuild is two
  phases: under `subsLock` dispose and resolve each symbol once; then, outside
  the lock, per symbol: the ACK, then its timeframes' requests. Harness K9.
- Both paths resolve through `ResolveForSubscribe`: when `Resolve`'s answer is
  NOT NT8's own table (`front_source` not `rolling…`) and the symbol's bars
  already name a contract, that contract is re-opened (`ResolveNamed`,
  `VLContractRoll.KeepNamedContract`) and the ACK's `front_source` reads
  `kept-named(<how>)`. Only `RollTrigger` (NT8's own front month) moves the
  bars. Harness K8, R1-R4.
- Go: EVERY in-process contract change latches `post_roll`, whatever its
  `front_source` (the roll record sticks, so a fallback-named change let entries
  resume after NT8's real switch without a restart). A bar frame on a RETIRED
  contract (one an ACK named before) is dropped at drain; a frame naming a
  contract NO ACK has named yet is HELD (256 per symbol) and written into the
  purged ring right after the ACK that names it (`HeldContractFrames`).

### `position_close.order_qty` / `position_close.leg_filled_qty` (AddOn → Go, additive)

| field | type | meaning |
|---|---|---|
| `order_qty` | int | the filled exit order's own `Quantity` at the Filled event (NT8's OCO may have cut it). |
| `leg_filled_qty` | int | the leg's CUMULATIVE exit fills across ALL its own orders on that account — `<sig>-slN` and `<sig>-tpN` of the leg, partial and cancelled ones included (`VLBracketRecovery.LegFilledQty`). Omitted when the order is not a bracket exit or the account's orders could not be read. |

A receipt is sent only on a FULL Filled, so a TP that part-filled 1 of 3 and was
cancelled by the stop's fill (OCO cut the stop to 2) sends no receipt of its own;
Go closes the mentor leg when `leg_filled_qty` covers it (absent: R3 F7's
per-receipt rule). Harness F1-F5.

### Restored brackets' accounts are hooked (AddOn side, no wire change)

After an AddOn or NT8 restart only the ACTIVE account had `OrderUpdate` hooked,
so a restored `-slN`/`-tpN` filling on another account sent no `position_close`.
`ModifyRestoredBracket` hooks the account before its `Change`, and every account
holding a live VL-named exit order (`VLBracketRecovery.IsVLExitOrderName`) is
hooked at the AddOn's start and on every Go connect. Harness H1-H8.

### Go: the "Contract unknown" push is box-level (no wire change)

Its key is `unknown|symbol|bars|front` plus ONE episode start recorded on the
TCP server (`TCPServer.ContractEpisodeStart`), so N traders push once.
