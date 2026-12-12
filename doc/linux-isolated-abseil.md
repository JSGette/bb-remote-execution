# Abseil builds with isolated inputs on Buildbarn

**Linux x86-64, 12 December 2026.** Private native directories finished
first in each of three rounds. The median within-round reduction in elapsed
time was **4.73%** against stock FUSE and **12.13%** against single-bank
FUSE. The single-bank allocator had **zero deferred drains in 1,062 actions**.
One bank per thread suffices for this workload. Keep the stock bitmap pool
as the default for FUSE. There is no consistent evidence here that changing
the allocator improves build time.

| Round | Order | Stock FUSE | Single-bank FUSE | Private native | Single vs stock | Native vs stock |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| 1 | Native, stock, single | 122.182 s | 117.127 s | 102.918 s | -4.14% | -15.77% |
| 2 | Single, native, stock | 102.460 s | 118.060 s | 97.618 s | +15.23% | -4.73% |
| 3 | Stock, single, native | 100.398 s | 101.814 s | 97.712 s | +1.41% | -2.68% |
| Median |  | 102.460 s | 117.127 s | 97.712 s | +1.41% | -4.73% |

Each percentage uses the two times in the same round. The last row takes
the median of each column independently. Dividing the median elapsed times
would give a different statistic. Three rounds with this spread leave the
size of the effect uncertain. Linux overlayfs and FUSE timings cannot predict
the outcome for APFS and NFSv4.1 on macOS.

Each build executed 144 source compilations, 143 header checks, 63 links
and four passing tests. The 354 action digests and 637 non-test output
paths and SHA-256 digests matched across all nine builds. Test logs and
XML contain timestamps and are excluded. There were 3,186 worker attempts
with no retries, local fallback or cached spawns.

| Worker phase | Stock FUSE | Single-bank FUSE | Private native |
| --- | ---: | ---: | ---: |
| Input fetch | 0.461 s | 0.535 s | 4.532 s |
| Command execution | 193.944 s | 205.153 s | 180.191 s |
| Output handling | 2.467 s | 3.124 s | 2.161 s |
| Whole worker attempt | 196.909 s | 208.124 s | 186.372 s |

Each cell is the median of three per-build sums across both threads.
The threads overlap, so the sums can exceed elapsed time. Private copies
cost more at input fetch. FUSE defers reads until commands need the files,
so execution time also contains input I/O. Use end-to-end elapsed time to
compare backends.

## What a second bank buys

In the FUSE experiment the sector allocator only stores **mutable** files.
It does not replace the input tree or the CAS. Each execution thread owns
one unlinked sparse file. After output upload the worker seals the generation,
rejects new opens and waits for existing pool handles before reuse. Resetting
the allocation cursor then takes O(1). This does not erase the bytes or
make closing files, flushing output or tearing down the tree constant time.
New mappings must initialize partial sectors. A stale handle cannot operate
on a new generation.

One bank can stall the next action if a file is still open. In that case a
second bank lets the next action run while the old handles close. The
worker limits a drain attempt to ten seconds or the caller's deadline,
whichever comes first. On failure it refuses reuse. A delayed-close
[test](../cmd/bb_worker/arena_test.go) exercises both policies. Set
`experimentalSectorBankCount` to 1 or 2 alongside
`experimentalSectorArenaDirectory`. Omitting the count retains two banks
for existing arena configurations. The ordinary bitmap pool remains the default.

With one 256 MiB bank per thread and two threads, the aggregate logical size
falls from 1 GiB to 512 MiB. Sparse file size does not measure disk occupancy.
The 4 KiB allocator charges cumulative sectors, including allocations for
files later removed. It can exhaust a generation despite low live usage.
Stock uses a shared 1 GiB bitmap pool. Both FUSE variants cap live pool
usage at 256 MiB and 100,000 files per thread.

Native workspaces use ordinary directories on Linux overlayfs. The worker
keeps two parents per thread, creates a fresh random child per attempt and
starts recursive removal after a successful executor response and storage
flush. Deletion scales with the number of entries. A clean directory can
serve the next action during removal. No scheduler hints, speculative
materialization or remounts are involved. This test does not isolate the
incremental value of background deletion. Native writes bypass FilePool
quotas. Native FilePool counters are blank in the CSV.

## Input isolation

All three configurations use the same `bb_runner` and Linux Bubblewrap
0.12.0. The worker prepares each tree. The runner mounts only that action's
input root at `/work`, supplies a private `/tmp`, a read-only host `/usr`
and a fresh process namespace, drops capabilities and unshares networking.
The action's environment is applied inside the sandbox. The worker's build
parent and input cache live outside the exposed toolchain tree.

FUSE materializes CAS inputs on demand. The native worker uses an eager
input walk and a private, digest-verified LRU cache capped at 512 MiB and
100,000 entries. Each destination is an independent copy. The stock native
hardlink cache would share inodes and is excluded. On Darwin the private
worker option selects APFS cloning instead. No Darwin execution is included.

The [probe](../tools/arena/probe/BUILD.bazel) runs two actions with a common
input digest. Each edits or replaces the input and writes a different
marker under the same temporary path. Both check their own contents after
a delay. Neither can reach the host build parent directly or through a
symlink. A third action depends on both, observes the original digest's
contents and checks for temporary state. The [verifier](../tools/arena/verify_probe.py)
requires two different worker threads, at least 0.5 s of overlapping
execution and a subsequent reader. The original probe ran separately
before timing. The integrated preflight additionally checks that a file
declared only by one writer is invisible to the other writer and the reader.

| Measured concurrent execution | Stock FUSE | Single-bank FUSE | Private native |
| --- | ---: | ---: | ---: |
| Before the Abseil series | 1.032 s | 1.034 s | 1.025 s |
| Extended GoogleTest preflight | 1.037 s | 1.028 s | 1.017 s |

All six probes passed. The extended preflight used the final binaries with
additional validation of directory aliases and command arguments. The
Abseil runs used the same storage and sandbox mechanisms. During the
series the harness was updated to automate the preflight. The running shell
stopped after the last build while reading the changed script. The report
was generated separately from the nine complete sets of logs. The final
script completed end to end on GoogleTest with matching digests for all
36 remote actions and 60 non-test outputs across the three configurations.

**Scope** These checks cover input visibility and mutation on a trusted,
single-user test host. The services use local unauthenticated RPC and share
a host identity. A worker flag cannot enforce runner configuration. Keep
the CAS, sockets, secrets and build/cache paths outside every exposed mount,
including aliases under `/usr`. Use a trusted toolchain. This experiment
does not establish security against hostile tenants, cover timing channels,
or implement macOS process isolation and crash recovery. The private native
worker requires dedicated empty build and cache directories at startup.
It quarantines a thread on ambiguous execution or cleanup errors.
Provision fresh directories on restart and reclaim old data only after
confirming that all old processes have stopped.

## Method

The [pinned Abseil workload](linux-bazel-abseil.md#workload-and-setup) uses
Bazel 8.4.2, Abseil 20240116.2 and GCC 14.2. The client, `bb_storage`,
`bb_scheduler`, `bb_worker` and `bb_runner` ran on the same Linux x86-64
host with a four-CPU quota. Bazel used two jobs and the worker had two
execution threads. Every measured run started fresh services with an empty
CAS and action cache after `bazel clean`. The Bazel server and OS caches
stayed warm. Local fallback, remote cache reads and test reuse were disabled.
Bazel downloaded all outputs. Reported elapsed time excludes preparation,
service startup, shutdown and the preflight. Preflight uses separate services
and CAS storage.

The [run totals](linux-isolated-abseil.csv) include sums of worker timestamps.
The [phase breakdown](linux-isolated-abseil-phases.csv) uses the Bazel spawn
execution time for each command class and worker metadata for output handling.
A header check emits a `.processed` marker. Output handling includes collection,
directory close and storage flush. The outer worker wrapper retires the bank
afterward. The final count of open files at seal cannot detect earlier waits
in FUSE. P95 uses nearest rank.

## Reproduce

Follow the [Linux prerequisites](linux-bazel-arena.md#reproduce). Also install
`/usr/bin/bwrap` with `--disable-userns` support. The test host must permit
nested unprivileged user and mount namespaces and have a merged `/usr`
layout. Use a disposable machine and a short executable temporary path.

```sh
tools/arena/benchmark.sh 3 abseil --isolated
python3 -B -m unittest discover -s tools/arena
go test -race ./cmd/bb_runner ./cmd/bb_worker ./pkg/filesystem/pool/arena ./pkg/builder/doublebuffer
```

For a smaller integration check use `tools/arena/benchmark.sh 1 gtest --isolated`.
The script prints the temporary workspace and retains logs under `results/`.
Run `python3 tools/arena/report.py /path/to/results` to check the logs again.
Omitting `--isolated` selects the original two-way benchmark without
per-action sandboxes. Its elapsed times cannot establish a one-versus-two
bank speedup under the isolated configuration.
