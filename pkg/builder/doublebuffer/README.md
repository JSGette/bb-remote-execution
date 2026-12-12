# Two reusable workspaces for macOS

This package implements the workspace controller and a local benchmark from
the [macOS design draft](../../../doc/darwin-apfs-action-images.md).
It runs independently of the Buildbarn daemons. No worker configuration changes
are needed to run it.

**Use only trusted test data.** The harness runs in a single process under one
UID. A lease identifies an attempt. It cannot revoke access to files or stop
processes. Running untrusted actions requires separate identities and access
controls, a trusted runner that can prove quiescence, worker integration with
output flushing, and recovery after crashes. Scheduler hints are simulated.

## Run on a Mac

Use Go 1.27.4 (see [go.mod](../../../go.mod)), Xcode Command Line Tools for
the Go race detector, and a writable local APFS volume for temporary files.
The first run downloads Go dependencies. No Bazel, CAS server, mount operations
or elevated privileges are required.

From the repository root, run

```sh
./tools/benchmark-doublebuffer.sh
```

The script prints the location of a temporary `results.txt` file, records the
revision and platform, runs tests with the race detector, then benchmarks
without it. Save the file before the OS clears temporary storage. To collect
more samples on an idle Mac, run

```sh
COUNT=3 BENCHTIME=100x ./tools/benchmark-doublebuffer.sh
```

To select another APFS volume, set `TMPDIR` to an existing absolute directory
on that volume. The cache and both workspaces must share a volume. Darwin
tests require real `clonefileat` support and fail if it is unavailable. Linux
uses a test-only copy for cache correctness and runs only the write benchmarks.

## What to compare

Each case uses Buildbarn's eager input walker, eight download permits, and
two alternating REv2 roots with 64 or 512 files of 4 KiB each. Consecutive
trees share all but one file digest. A simulated action checks the first
header, sleeps for 0 or 10 ms and writes a 4 KiB output. The upload callback
reads it back. All three roots, including the incorrect prediction, are
warmed before timing. The input source is in memory.

Compare rows with the same method, file count and simulated duration.

| Mode | Work on the other bank during execution |
| --- | --- |
| `serial` | None. Reuse one bank and wait for cleanup each time. |
| `cleanup` | Clean the previous tree. Prepare the next root on assignment. |
| `lookahead` | Clean, then stage the correct next root before assignment. |
| `mispredict` | Stage a different root. Cancel, join and discard it before preparing the assigned root. |

The `write` method creates every file directly. The `clone` method uses
a bounded, private cache and copy-on-write APFS clones. Cache entries are
verified by size, digest and executable bit on fill. Bucket collisions
can cause extra fetches. No hard links are used.

* `ns/op` measures wall time per completed action, including first preparation,
  background work and the final drain. Lower is better for throughput.
* `p50-ready-us` and `p95-ready-us` measure the delay between assignment and
  entry into the command callback, in microseconds. Use longer runs for p95.
* `fetches/op` counts file requests to the in-memory source per completed action,
  including discarded work. The initial warmup is excluded.

Use `serial` vs `cleanup` to measure the benefit of alternating banks, then
compare `lookahead` and `mispredict` against `cleanup` to estimate the benefit
and cost of hints. Check both latency and throughput. A shorter start delay can
come at the cost of more background I/O.

This benchmark does not measure NFSv4.1, remote CAS traffic, a real compiler,
or sandbox overhead. Quantifying the reported NFS slowdown requires a separate
end-to-end run of the same build with equivalent cache state and concurrency.
