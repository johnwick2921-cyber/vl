# VL AddOn callback harness (P0 feed freshness)

Compiles the PRODUCTION `ninjascript/VLBarsSubscriptionManager.cs` against stub
`NinjaTrader.Data` / `NinjaTrader.Cbi` types (the real NT8 DLLs cannot run a
`BarsRequest` outside NT8) and exercises the production historical/streaming
callbacks. This is the runtime proof for the readiness-latch / freshness split —
it is NOT a substitute for NT8 F5 integration.

Run (Windows, .NET 9 SDK, from WSL):

    powershell.exe -NoProfile -Command "cd 'C:\path\to\repo\deploy\addon\harness'; dotnet run -c Release"

Tested source SHA: `735c0962f` (see COMPILE-EVIDENCE.md for hashes + retained
log paths).

21 pins PASS: raw-empty seed (no false freshness/arrival + later live bar emits),
normal seed, delayed/fresh market timestamps, symbol+timeframe sample, dedup-all
seed, dedup-first-seed readiness, real `OnConnectionReconnected` path, watchdog
dead-empty-seed bounded recovery (exactly 3 recreates, no 4th), minArrival
backstop independence. 4 mutants RED then restored: raw-empty drops
`HistoricalSent`; dedup path sets `HistoricalSent` after the empty check;
fast-guard cap removed; 75-min backstop uses the oldest market-time entry's
paired arrival. Deterministic clock (`ClockMs`) + `TickForTest`; the 15s
background watchdog Timer is disabled via `DisableWatchdogTimerForTest` (default
false = production unchanged).

## Contract roll (AddOn 2026-12-07-a, fix/contract-roll-1207)

- `contractroll/` — pins on the PRODUCTION `ninjascript/VLContractRoll.cs` (entry
  refusal, held-contract close / limit / protective-stop choice, front-month move,
  NT8 rollover table, wire parse). `dotnet.exe run --project <win path>\contractroll\ContractRollHarness.csproj -c Release`.
  `-p:RollSrc=<file>` compiles the same pins against a stand-in (the RED run used one
  that encodes the 2026-12-05-b behaviour: front month for everything).
- This harness (`Program.cs` `RollPins`, K1-K6; K6 = a roll rebuild emits the new contract's full replay, the dedup cursor is not carried): every rebuild sends the
  `subscribed` ACK, the watchdog rebuilds when NT8's front month moves, and the ACK
  carries `front_month` / `next_*` (omitted when NT8 cannot name them).
  `VLStubs.cs` gains `FrontMonthSuffixForTest` / `NextRollKnownForTest` / `NextRoll`.
- Evidence: `~/mm-course/oct/build/audit-fix-1207/roll/` (red/, green/, mutants/).
