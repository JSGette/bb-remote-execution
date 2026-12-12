# GoogleTest on Buildbarn with a two-bank file pool

See also the [three-way comparison with per-action input isolation](linux-isolated-abseil.md).

**Linux x86-64, 12 December 2026.** The worker ran Google's
[GoogleTest 1.11.0 Bazel targets](https://github.com/google/googletest/blob/e2239ee6043f73722e7aa812a459f54a28552929/BUILD.bazel)
through the full remote execution stack. The sector allocator works end to
end. The data are too noisy to establish a build speedup.

| Pair | First run | Stock FUSE | FUSE with sector arenas | Change in elapsed time |
| --- | --- | ---: | ---: | ---: |
| 1 | Stock | 21.073 s | 20.562 s | −2.42% |
| 2 | Arena | 17.318 s | 18.695 s | +7.95% |
| 3 | Stock | 19.453 s | 16.263 s | −16.40% |

Median elapsed times were 19.453 s and 18.695 s. The median of the three
within-pair ratios minus one was −2.42%. The reported times are Bazel
elapsed times including analysis and result downloads. A separate smoke
test of the bootstrap script overlapped a Go cross-build and is excluded.

See also the [larger Abseil C++ comparison](linux-bazel-abseil.md).

## What ran

- Bazel 8.4.2, GCC 14.2, Go 1.27.4, four-CPU quota, two concurrent actions,
  Debian Linux, OverlayFS backing files. The client, bb_storage, bb_scheduler,
  bb_worker and bb_runner ran on the same host. RPC used loopback and a
  Unix socket. Both cases used the same worker binary and a kernel FUSE mount.
- The upstream workspace and sources were unchanged. Repository overrides
  supplied rules_cc 0.1.1 and rules_python 0.40.0 for Bazel 8 compatibility.
  Targets were `//:gtest_samples`, `//:sample9_unittest` and `//:sample10_unittest`.
- Each case started fresh services, CAS and action cache after `bazel clean`.
  Repository resolution was primed. OS page caches stayed warm. Local fallback,
  remote action cache reads and test result reuse were disabled.
- Each of six builds produced 27 remote compilations, six links and three
  passing test executions. Bazel also reported 13 internal processes per build.
  The worker logged exactly 36 attempts per measured build. The same 36 action
  digests and 60 compile/link output paths and SHA-256 digests matched across
  all runs. Test logs and XML include variable timestamps and were excluded
  from byte comparisons. One exploratory run before the series retried a
  cancelled upload. The report counts attempts independently of Bazel spawns.
- [Per-run CSV](linux-bazel-arena.csv) includes sums of worker, execution
  and upload durations from execution metadata. Concurrent actions overlap,
  so these sums can exceed wall time. The arena build in pair 2 spent
  2.390 aggregate seconds uploading outputs versus 0.379 for stock.

Each build created only 138 pool files and wrote 8,727,508 bytes. The arena
allocated 2,165 sectors per build. All 108 arena actions had drained at seal
time. This workload exercises both banks but provides no evidence of a benefit
from overlapping delayed releases. A larger project with many temporary files
would put more pressure on sector reclamation.

## Worker integration

Set `experimentalSectorArenaDirectory` on a runner entry under
`buildDirectories[].runners[]` in the **worker** configuration. Supply
a private worker-only directory outside the virtual mount. Leaving it
empty preserves the shared pool. The setting requires a virtual build
directory. See the [benchmark configuration](../tools/arena/config.py).

Each thread opens and unlinks a sparse file once. Two disjoint ranges
alternate per action. Each bank holds `maximumFilePoolSizeBytes` rounded
up to 4 KiB. In the benchmark two threads with two 256 MiB banks each
have the same total logical capacity as the 1 GiB stock bitmap pool.
Physical space is allocated on demand. Live byte and file quotas remain
in force. The arena also limits cumulative allocations within an action.
Deleting or truncating a file does not return sectors until reset. Actions
with heavy churn can exhaust a bank below the live quota.

After output flushing the worker seals admission. A late file release can
finish during the next action. Before reusing a bank the worker waits up
to ten seconds for outstanding handles. Cancellation keeps it sealed.
A failed close prevents reuse. **Only resetting the allocation cursor
after drain is O(1).** Closing files, removing directory entries, waiting
for readers and uploading outputs still cost time. Reuse does not securely
erase disk contents.

The experiment changes the mutable file pool behind Buildbarn's virtual
filesystem. It leaves the FUSE path, lazy CAS inputs and runner intact.
The native APFS workspaces in the [macOS RFC](darwin-apfs-action-images.md)
are separate. These measurements do not quantify macOS, NFSv4.1, APFS
or process isolation.

## Reproduce

Use a disposable single-user Linux x86-64 machine with Go 1.27.4, GCC/G++,
Python 3.11+, Bash, curl, tar, coreutils, util-linux, an accessible
`/dev/fuse` and user namespaces with mount support. Use a short executable
temporary path and free loopback ports 18980, 18982 and 18983. The script
downloads pinned sources and Bazel, builds the services, runs three pairs
and prints its private workspace path. Network access is required.

**Trusted workloads only.** RPC allows local clients and actions run
under the same host identity. The mount namespace groups the services.
It does not isolate actions from each other or protect the host.

```sh
tools/arena/benchmark.sh 3
go test -race ./cmd/bb_worker ./pkg/filesystem/pool/arena ./pkg/builder/doublebuffer
go test ./pkg/filesystem/pool/arena -run '^$' -bench BenchmarkGeneration -benchmem
```

The pinned bb-storage revision c372524a001a needs a Go-only ByteStream
registration adaptation. The bootstrap uses a build overlay on a temporary
copy. It leaves the source checkout and module cache untouched. Bazel
warns that REv2 2.2 is deprecated by this server and that WORKSPACE support
ends in Bazel 9. Use the pinned client for reproduction.

Inspect `results/summary.csv`, `results/*/actions.json`, `bazel.log` and
the daemon logs inside each run. Re-run `python3 tools/arena/report.py
/path/to/results` to validate the logs. Outputs and sparse files are retained
for inspection. Treat the logs as private as they include local paths.
