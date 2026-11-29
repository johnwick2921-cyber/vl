#!/usr/bin/env python3
"""
Helpers for the sharded "Go Unit Tests & Coverage" race suite
(.github/workflows/pr-go-test-coverage.yml).

Why: vl/kernel/mentor alone needs ~22,000 s under -race on a hosted runner
(1,096 tests, one goroutine, no t.Parallel), and the whole check died at its
330 m test timeout twice on 2026-11-29. A hosted job is capped at 6 h. The
check is therefore split: one job runs every package except kernel/mentor,
N jobs each run a slice of kernel/mentor's tests, and the job named
"Go Unit Tests & Coverage" passes only if every slice passed, every test ran
exactly once, every package was tested, and the merged coverage profile is
computed over all of them.

Subcommands (all exit non-zero on any doubt):

  tests LIST_RAW                print the runnable names from `go test -list`
  assign TESTS N K              print shard K's (1-based, of N) tests
  ran LOG                       print top-level test names that reported a
                                result (--- PASS/FAIL/SKIP) in a -v log
  check-shard ASSIGNED RAN      assigned == ran, or fail naming the difference
  verify SHARDS_DIR N MENTOR_PKG ALL_PACKAGES
                                the aggregator's completeness proof
  merge OUT PROFILE...          merge coverprofiles (same mode; counts summed
                                per block, as `go tool cover` does itself)

The partition is LPT (longest first onto the least-loaded shard) over the
weights below, ties broken by name and shard index, so every shard computes
the same partition from the same list. Weights are seconds per test measured
in CI runs on 2026-11-29 (PR #640, max of two runs). They only steer balance:
a test missing from the table weighs DEFAULT_WEIGHT and is still assigned to
exactly one shard, and `verify` proves that every listed test ran once. Stale
weights cost wall time, never coverage.
"""

import os
import re
import sys

DEFAULT_WEIGHT = 5

# Seconds under -race on the hosted runner (CI logs of 2026-11-29; the six
# Swing*/Seed* tests that the timeout cut off were timed locally and scaled
# by the measured local:CI ratio 1:6.3). Tests under ~30 s are left out.
WEIGHTS = {
    "TestStopLadderRealTapeEntries": 2318,
    "TestStopLadderRealTapeWidenedStops": 2030,
    "TestStopLadderRealTapeWidenedStopsFailsOff": 1354,
    "TestSeedHonoursPrintWindowsRestartParity1014": 1244,
    "TestRestartReproducesLiveTriggerState": 1244,
    "TestSwingSeed_DSTBoundaries_HoleFreeTape_NeverStale": 1218,
    "TestM434TickOutputIsByteIdentical": 785,
    "TestM473TickOutputGolden": 783,
    "TestStopLadderNoCapTickGolden": 780,
    "TestStopLadderTickGolden": 777,
    "TestM462StoredNewsOnlyIsThePreM462Behaviour": 738,
    "TestM61PreValuesReproduceThePre61Golden": 738,
    "TestM61StrictReadIsThePreP4Golden": 737,
    "TestM410RestartParityOnTwoMinuteFrame": 695,
    "TestR22SilentPHLDropsAreCounted1013": 567,
    "TestR22PHLTargetExtremeHasTheTradeRole": 565,
    "TestR22VisitCapPerLevelIdentity1013": 315,
    "TestR22PHLPlacesOn1013": 314,
    "TestR22OldExtremesAreTheNearestUnbrokenPair1013": 314,
    "TestR22OldExtremeZoneShareIsTheSinglePair1013": 312,
    "TestR22ChartDrawsTheTradingOldExtremes1013": 307,
    "TestRound2D2G10ZoneCountRefusesTheFourthTest": 259,
    "TestR22PHLPlacesAtTheTriggerLine1012": 254,
    "TestRestartReproducesBoxLatch1014": 253,
    "TestBoxLatchHoldsThroughRTHOpenUntil1700": 241,
    "TestB52NewZoneAfterEscape1014": 240,
    "TestDayLatchSurvivesRestart1015": 237,
    "TestTrendlinesKeptAllSession1013": 218,
    "TestM429Fixture1023BoxSetBeforeAfter": 211,
    "TestRestartBootLine1013": 189,
    "TestM431NoArmWithoutAnEmittedEntryOnTheRealTape": 152,
    "TestLatchedBoxIsOutputEveryTick1014": 146,
    "TestReseedAfterHistoryRefill1014": 140,
    "TestRestartIssuesNoHistoricalBoxIntents1014": 118,
    "TestSwingFlip_MissingOpenBucketInSlice_MarksStale": 114,
    "TestRound2D3G4CarriedFridayBoxStaysLiveOnSunday": 99,
    "TestSwingTick_DSTBoundaries_HoleFreeTape_NeverStale": 91,
    "TestRound2D3G2DualRoleBarIsBothSwings": 86,
    "TestRound2D3G2KnobOffKeepsTheSingleRoleRead": 86,
    "TestRound2D3G1PreOpenPeaksFormTheMorningFTGH": 84,
    "TestRound2D3G4KnobOffKeepsTheEveningBox": 81,
    "TestRound2D2G10ZoneCountsPreMarketTests": 81,
    "TestRound2D2G10KnobOffCountsNoZones": 81,
    "TestRound2D3G1KnobOffKeepsTheOvernightBox": 80,
    "TestPHL2M431NoPhantomArmUnderTheCoursePairing": 76,
    "TestSeedDepthRecheckNeverLowersTheWarmup": 73,
    "TestSeedDepthRecheckClearsWithoutRestart": 68,
    "TestSwingLineFoldsEveryBucketAcrossAFeedGap": 46,
    "TestSwingLineGapBeyondSliceFailsClosed": 43,
    "TestSeedChartDisplayNeverAuthors": 41,
    "TestTriggerMoveIsLogged1014": 41,
    "TestD3G15KeyLevelRearmsAfterDeparture": 31,
    "TestM60WickKnobOffIsInert": 31,
}

# Names `go test -run` executes. Benchmarks are listed by -list but only run
# under -bench, which this suite has never passed.
RUNNABLE = re.compile(r"^(Test|Example|Fuzz)[A-Za-z0-9_]*$")
RESULT = re.compile(r"^--- (PASS|FAIL|SKIP): ((?:Test|Example|Fuzz)[A-Za-z0-9_]*) \(")


def die(msg):
    print(f"go_race_shards: {msg}", file=sys.stderr)
    sys.exit(1)


def read_lines(path):
    with open(path) as f:
        return [l.strip() for l in f if l.strip()]


def write_lines(lines):
    for l in lines:
        print(l)


def runnable_tests(list_raw):
    names = []
    for l in read_lines(list_raw):
        if RUNNABLE.match(l):
            names.append(l)
        elif not (l.startswith("Benchmark") or l.startswith("ok ")):
            die(f"unexpected line in `go test -list` output: {l!r}")
    if not names:
        die(f"{list_raw}: no runnable tests listed")
    if len(set(names)) != len(names):
        die(f"{list_raw}: duplicate test names")
    return names


def partition(tests, n):
    if n < 1:
        die(f"shard count must be >= 1, got {n}")
    load = [0] * n
    shard_of = {}
    for t in sorted(tests, key=lambda t: (-WEIGHTS.get(t, DEFAULT_WEIGHT), t)):
        k = min(range(n), key=lambda i: (load[i], i))
        load[k] += WEIGHTS.get(t, DEFAULT_WEIGHT)
        shard_of[t] = k + 1
    return shard_of, load


def assign(tests_file, n, k):
    tests = read_lines(tests_file)
    if not 1 <= k <= n:
        die(f"shard {k} is not in 1..{n}")
    shard_of, load = partition(tests, n)
    mine = [t for t in tests if shard_of[t] == k]  # keep source order
    print(f"go_race_shards: shard {k}/{n}: {len(mine)} of {len(tests)} tests, "
          f"estimated {load[k-1]} s (shards: {load})", file=sys.stderr)
    if not mine:
        die(f"shard {k}/{n} got no tests — fewer tests than shards?")
    write_lines(mine)


def ran(log):
    seen = []
    with open(log, errors="replace") as f:
        for l in f:
            m = RESULT.match(l)
            if m:
                seen.append(m.group(2))
    write_lines(seen)


def check_shard(assigned_file, ran_file):
    assigned = read_lines(assigned_file)
    got = read_lines(ran_file)
    dup = sorted({t for t in got if got.count(t) > 1})
    missing = sorted(set(assigned) - set(got))
    extra = sorted(set(got) - set(assigned))
    if dup or missing or extra:
        die(f"shard ran the wrong set: missing={missing} extra={extra} twice={dup}")
    print(f"go_race_shards: all {len(assigned)} assigned tests reported a result")


REQUIRED_FLAGS = ("-v", "-count=1", "-race", "-covermode=atomic")


def check_command(path):
    args = read_lines(path)
    if args[:2] != ["go", "test"]:
        die(f"{path}: not a go test command: {args}")
    for f in REQUIRED_FLAGS:
        if f not in args:
            die(f"{path}: {f} missing from {args}")
    if not any(a.startswith("-coverprofile=") for a in args):
        die(f"{path}: no -coverprofile in {args}")
    for a in args:
        if a == "-short" or a.startswith("-short=") or a.startswith("-skip"):
            die(f"{path}: {a} narrows the suite: {args}")


def verify(shards_dir, n, mentor_pkg, all_packages_file):
    """Every shard present, same list everywhere, partition exact, every test
    ran once, every package tested by exactly one shard."""
    dirs = sorted(d for d in os.listdir(shards_dir)
                  if os.path.isdir(os.path.join(shards_dir, d)))
    want = sorted([f"go-race-shard-{i}" for i in range(1, n + 1)] + ["go-race-shard-rest"])
    if dirs != want:
        die(f"shard artifacts {dirs}, want {want}")
    p = lambda d, f: os.path.join(shards_dir, d, f)

    # The rest job: every package but the slow one.
    rest = "go-race-shard-rest"
    check_command(p(rest, "command.txt"))
    tested = read_lines(p(rest, "packages.txt"))
    all_pkgs = read_lines(all_packages_file)
    if mentor_pkg not in all_pkgs:
        die(f"{mentor_pkg} is not a package of this module")
    if mentor_pkg in tested:
        die(f"{mentor_pkg} was tested by the rest job too")
    if sorted(tested + [mentor_pkg]) != sorted(all_pkgs):
        die(f"packages not tested: {sorted(set(all_pkgs) - set(tested) - {mentor_pkg})}; "
            f"unknown: {sorted(set(tested) - set(all_pkgs))}")

    # The slow package's shards.
    lists = {}
    union_assigned, union_ran = [], []
    for i in range(1, n + 1):
        d = f"go-race-shard-{i}"
        check_command(p(d, "command.txt"))
        meta = read_lines(p(d, "shard.txt"))
        if meta != [f"{i}/{n}", mentor_pkg]:
            die(f"{d}: shard.txt says {meta}, want {[f'{i}/{n}', mentor_pkg]}")
        lists[d] = read_lines(p(d, "tests.all"))
        union_assigned += read_lines(p(d, "tests.assigned"))
        union_ran += read_lines(p(d, "tests.ran"))
    first = lists["go-race-shard-1"]
    for d, l in lists.items():
        if l != first:
            die(f"{d} listed a different test set than go-race-shard-1")
    for name, u in (("assigned", union_assigned), ("ran", union_ran)):
        dup = sorted({t for t in u if u.count(t) > 1})
        missing = sorted(set(first) - set(u))
        extra = sorted(set(u) - set(first))
        if dup or missing or extra:
            die(f"{mentor_pkg} tests {name}: missing={missing} extra={extra} twice={dup}")
    print(f"go_race_shards: VERIFIED {len(tested)} packages in the rest job + "
          f"{mentor_pkg} {len(first)} tests across {n} shards, each exactly once")


def merge(out, profiles):
    if os.path.exists(out):
        die(f"{out} already exists — refusing to overwrite it")
    mode = None
    blocks = {}  # "file:a.b,c.d" -> [numStmt, count]
    order = []
    for prof in profiles:
        with open(prof) as f:
            lines = [l.rstrip("\n") for l in f if l.strip()]
        if not lines or not lines[0].startswith("mode: "):
            die(f"{prof}: no 'mode:' header")
        if mode is None:
            mode = lines[0]
        elif lines[0] != mode:
            die(f"{prof}: {lines[0]!r} differs from {mode!r}")
        for l in lines[1:]:
            try:
                pos, num, cnt = l.rsplit(" ", 2)
                num, cnt = int(num), int(cnt)
            except ValueError:
                die(f"{prof}: unreadable block line {l!r}")
            if pos in blocks:
                if blocks[pos][0] != num:
                    die(f"{pos}: {blocks[pos][0]} vs {num} statements — profiles of different code")
                if mode == "mode: set":
                    blocks[pos][1] = 1 if (blocks[pos][1] or cnt) else 0
                else:
                    blocks[pos][1] += cnt
            else:
                blocks[pos] = [num, cnt]
                order.append(pos)
    if mode is None:
        die("no profiles to merge")
    with open(out, "x") as f:
        f.write(mode + "\n")
        for pos in order:
            f.write(f"{pos} {blocks[pos][0]} {blocks[pos][1]}\n")
    print(f"go_race_shards: merged {len(profiles)} profiles, {len(order)} blocks -> {out}")


def main(argv):
    if len(argv) < 2:
        die(__doc__)
    cmd, a = argv[1], argv[2:]
    if cmd == "tests" and len(a) == 1:
        write_lines(runnable_tests(a[0]))
    elif cmd == "assign" and len(a) == 3:
        assign(a[0], int(a[1]), int(a[2]))
    elif cmd == "ran" and len(a) == 1:
        ran(a[0])
    elif cmd == "check-shard" and len(a) == 2:
        check_shard(a[0], a[1])
    elif cmd == "verify" and len(a) == 4:
        verify(a[0], int(a[1]), a[2], a[3])
    elif cmd == "merge" and len(a) >= 2:
        merge(a[0], a[1:])
    else:
        die(f"bad usage: {argv[1:]}\n{__doc__}")


if __name__ == "__main__":
    main(sys.argv)
