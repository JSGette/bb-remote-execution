# Abseil C++ on Buildbarn with a two-bank file pool

See also the [three-way comparison with per-action input isolation](linux-isolated-abseil.md).

**Linux x86-64, 12 December 2026.** Keep the bitmap pool as the default
for this workload. The two-bank allocator took longer in two of three
pairs. The median paired change was **+3.85%**. Three pairs with large
timing variation cannot establish a consistent regression or improvement.

| Pair | First run | Stock FUSE | FUSE with sector arenas | Elapsed change |
| --- | --- | ---: | ---: | ---: |
| 1 | Stock | 118.505 s | 107.301 s | −9.45% |
| 2 | Arena | 104.037 s | 108.046 s | +3.85% |
| 3 | Stock | 102.802 s | 109.813 s | +6.82% |

Median elapsed times were 104.037 s and 108.046 s. Each percentage is
arena elapsed time divided by the corresponding stock time minus one.

## What changed as the workload grew

Each run executed 354 remote actions and 72 internal Bazel operations.
The remote actions included 144 source compilations, 143 header checks,
63 links and four passing test targets. All six builds matched on the 354
action digests and 637 non-test output paths and SHA-256 digests. The
worker logged 2,124 attempts in total, one per remote action, with no
cache hits, local fallback or retries.

Each build created 1,353 mutable files, about 9.8 times the count in
[the GoogleTest run](linux-bazel-arena.md), and wrote about 53.2 MiB.
Each arena run allocated 13,849 sectors. Bank 0 handled 533 actions and
bank 1 handled 529 across the series. All 1,062 arena actions had already
closed their pool files when the worker sealed the generation. The second
bank had no outstanding file releases to hide in this sample.

| Phase | Stock | Arena |
| --- | ---: | ---: |
| Source compilation | 123.162 s | 126.443 s |
| Header checks | 54.574 s | 58.122 s |
| Linking | 6.758 s | 6.684 s |
| Tests | 8.881 s | 9.184 s |
| Output handling | 8.750 s | 3.363 s |

Each cell is the median of three per-build sums of action durations.
The two execution threads overlap. The sums can exceed elapsed time.

A few delays account for much of the apparent difference in output
handling. Stock took 4.285 s in this phase for the action producing
`libvlog_config.so` in pair 1 and 3.974 s for `libsynchronization.so`
in pair 2. In pair 3 the same actions took about 5 ms and 4 ms on stock.
The logs do not isolate the cause. The next useful measurements would
separate waiting on writable handles, hashing, storage flush and sector
release. The allocator's constant-time cursor reset happens outside
this recorded phase.

Both variants still use FUSE. This experiment provides no estimate
of the macOS NFSv4.1 penalty or of native APFS performance.

## Workload and setup

The client ran Bazel 8.4.2 against the unmodified
[Abseil 20240116.2 source](https://github.com/abseil/abseil-cpp/tree/d7aaad83b488fd62bd51c81ecf16cd938532cc0a).
The four targets cover string concatenation, time and time zones,
flat hash maps and status values.

```text
//absl/strings:str_cat_test
//absl/time:time_test
//absl/container:flat_hash_map_test
//absl/status:status_test
```

The pinned client uses WORKSPACE mode. The script supplies GoogleTest 1.14.0
and Skylib 1.5.0 with the hashes from Abseil's WORKSPACE. It overrides rules_cc
with 0.1.1, rules_python with 0.40.0 and platforms with 0.0.11. The original
platforms 0.0.8 lacks the host constraints Bazel 8 requires.

The client and all four services ran on one Linux x86-64 host with a
four-CPU quota. Bazel used two jobs, GCC 14.2 and the default fastbuild
configuration. Both variants used the same bb_worker binary and FUSE
mount settings. They differed in the worker's mutable file pool.

- Stock used one shared 1 GiB bitmap pool.
- The experiment used two 256 MiB banks per execution thread, two threads
  and a 4 KiB sector size. Each thread alternated banks after each action.
  The live quota was 256 MiB per thread in both variants.

Each run started a new bb_storage, bb_scheduler, bb_worker and bb_runner
after a Bazel clean. Each CAS and action cache started empty. We disabled
local fallback, remote action cache reads and test reuse, requested all
outputs, and kept the OS cache and Bazel server warm. Repository analysis
ran once before the series. Startup, shutdown and clean are outside the
reported Bazel elapsed time. The order alternated between pairs.

## Reading the results

[Run totals](linux-bazel-abseil.csv) come from Bazel elapsed time and
Buildbarn worker metadata. The file count measures mutable pool files
created over the whole run, including logs. It excludes read-only CAS
inputs. Bank counts and sector totals are only logged in arena mode.
A deferred drain means the worker still had open files when it sealed
the generation. A zero count says nothing about earlier FUSE waits.

[Phase timings](linux-bazel-abseil-phases.csv) use Bazel's
`executionWallTime` for source compilation, header checks, linking and
tests. Bazel labels both header checks and source compilations
`CppCompile`. A `.processed` output identifies a header check.
The output row measures the worker's final phase across all actions,
including output collection, directory close and storage flush. The
arena executor seals the bank after that phase. P95 uses nearest rank.
Durations overlap across concurrent actions. Adding the rows cannot
recover elapsed time.

## Reproduce

Use the [Linux prerequisites and trusted-host precautions](linux-bazel-arena.md#reproduce).
The loopback runner executes commands under a shared host identity.
Use a disposable single-user environment. From the repository root run

```sh
tools/arena/benchmark.sh 3 abseil
```

The script prints a temporary workspace path. Inside it, `results/`
contains the configurations, daemon logs, Bazel execution logs and both
CSV tables. To validate existing results without rebuilding, run

```sh
python3 tools/arena/report.py /path/to/results
python3 -B -m unittest discover -s tools/arena
```

The verifier checks the pinned workload's expected counts and test
labels, compares worker attempts with remote Bazel spawns, rejects cache
hits or fallback, and compares action hashes and non-test output hashes
across runs. A different toolchain can change the action graph. Test XML
and logs contain timestamps and are excluded from byte comparisons.
The original `tools/arena/benchmark.sh 3` command still runs GoogleTest.
