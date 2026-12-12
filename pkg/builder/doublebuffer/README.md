# Two reusable workspaces for macOS

This experimental package implements the workspace controller and a local
benchmark from the [macOS design draft](../../../doc/darwin-apfs-action-images.md).
The local benchmark below runs independently of the Buildbarn daemons.
The opt-in `experimentalPrivateWorkspaces` path also connects the controller
and private input cache to `bb_worker`. See the [isolated Linux comparison](../../../doc/linux-isolated-abseil.md)
for the scope, input protection tests and remaining limitations.

**Use only trusted test data.** The harness runs under one UID. A lease identifies
an attempt. It cannot revoke access or stop processes. Production use requires
separate identities, access controls, a trusted runner that can prove quiescence,
verified output handling and crash recovery. Scheduler offers are
simulated in the local benchmark and disabled in the worker. The stock hardlink baseline deliberately shares inodes and must stay
confined to the read-only benchmark workload.

## Run on a Mac

Use Go 1.27.4 (see [go.mod](../../../go.mod)), Xcode Command Line Tools for
the Go race detector, and a writable local APFS volume for temporary files.
The first run downloads Go dependencies. No Bazel, running CAS, mounts
or administrator privileges are required.

From the repository root, start with the quick suite.

```sh
./tools/benchmark-doublebuffer.sh
```

The script prints the location of a temporary `results.txt`, records the
revision, parameters and platform, runs tests with the race detector, then
benchmarks without it. Save the file before the OS clears temporary storage.
Each invocation creates a separate results directory. To select a different
APFS volume set `TMPDIR` to an existing absolute directory on that volume.

The quick suite runs `BenchmarkVerifiedFill` and `BenchmarkWorkspace`. The first
measures writing and verifying a 4 KiB input and unlinking it, without cloning.
The second alternates two roots of 64 or 512 files of 4 KiB with all but one
digest shared. A simulated action checks one header, sleeps for 0 or 10 ms,
writes an output and reads it back. The default is 20 actions per case.

## Compile and link a generated Go project

Use the host Go toolchain and a temporary directory that permits execution.
Start with one slot, 128 generated library files and five actions per case.

```sh
BB_GO=1 ./tools/benchmark-doublebuffer.sh
```

For a larger run on APFS with directory templates, use

```sh
BB_GO=1 BB_SLOTS=4 BB_FILES=256 BB_TEMPLATES=1 BENCHTIME=10x \
  ./tools/benchmark-doublebuffer.sh
```

[BenchmarkGoBuild](go_build_test.go) generates a deterministic library and
three variants of `main.go`. Each numbered source file contributes eight
non-inlined arithmetic functions. A generated dispatch table in `run.go`
keeps every function reachable. The two assigned programs use different
seeds. The third is reserved for incorrect predictions.

Before timing, the harness runs `go list -deps -export runtime` with cgo
disabled and copies the runtime and dependency archives into the synthetic
CAS. All import paths in `importcfg` resolve to files inside the action tree.
The compiler and linker executables themselves come from the host toolchain.

Each action uses a fresh tree. It runs the Go compiler twice to produce
`mix.a` and `main.a`, invokes the Go linker in internal mode, executes
the binary and checks its output against the independently calculated
value for the assigned seed. Finally the simulated upload hashes the
executable. Direct tool invocation bypasses Go's build cache for the
generated packages. In `mixed-late` mode the hint arrives between the two
compiler invocations. The optional template covers `deps/`, including the
shared library sources, import configuration and SDK archives.

* `compile-us/action` combines the two compiler invocations.
* `link-us/action` measures linking. Both tool metrics include process startup.
* `verify-us/action` measures running the executable. `collect-us/action`
  measures reading and hashing it. Both are included in total throughput.
* Go benchmark allocations describe the harness process only. CPU and heap
  usage inside the compiler and linker are outside these counters.

The Go suite accepts `BB_FILES` from 1 through 2048 plus the shared
`BB_SLOTS`, `BB_COLD`, `BB_LATENCY`, `BB_TEMPLATES`, `BENCHTIME`, and
`COUNT` options. All generated files are compiled, regardless of
`BB_READ_PERCENT`. Set `GOMAXPROCS` to control Go parallelism consistently
across runs. To isolate one method and mode, run

```sh
BB_GO=1 BENCH='BenchmarkGoBuild/clone/lookahead' ./tools/benchmark-doublebuffer.sh
```

## Compare against Buildbarn FUSE on Linux

This comparison needs Python 3, Git, Go, Linux with `/dev/fuse` and an
executable temporary directory. If direct mounts or `fusermount3` are already
available, run `./tools/benchmark-go-fuse.py` from the repository root.
On Linux hosts allowing unprivileged user namespaces the following command
runs the entire comparison in a private mount namespace.

```sh
unshare --user --map-root-user --mount ./tools/benchmark-go-fuse.py
```

The driver compiles one test executable and runs seven cases in a rotating
order for seven rounds. Defaults are 128 source fragments, five iterations
per slot, one and four slots, and `GOMAXPROCS=4`. Set `--slots`, `--files`,
`--iterations`, `--rounds` or `--procs` to change the experiment. Keep at least
two iterations per slot to exercise overlap. Results are saved in a fresh
temporary directory. To recompute the summary from a saved file, run

```sh
./tools/benchmark-go-fuse.py --summarize /path/to/samples.txt
```

To run only the mounted baseline and its lazy input test, use

```sh
BB_FUSE=1 GOMAXPROCS=4 unshare --user --map-root-user --mount \
  go test -count=1 -run='^TestFUSE' -bench='^BenchmarkGoFUSE$' \
  -benchtime=5x ./pkg/builder/doublebuffer
```

[BenchmarkGoFUSE](fuse_linux_test.go) checks the mounted filesystem type
before timing. Each case shares one Buildbarn FUSE server across slots.
Every action gets a new directory through the worker's shared directory
creator. The worker's virtual filesystem resolves immutable CAS files on
demand and stores writable files in a file-backed sector pool. The benchmark
waits for removal before the next action on the same slot. Mount setup and
teardown are outside the timer. FUSE has no speculative hints in this
comparison. `BB_LATENCY` must be zero.

The generated program, tool invocations, executable validation, SHA-256
collection and timer boundaries are shared with `BenchmarkGoBuild`. For
FUSE, `fetches/action` counts chunk reads, including repeated range reads
from one archive. The native cases count whole file fetches. These counters
are different units. Use `actions/s` and phase timings to compare backends.
No remote scheduler, runner RPC, upload service or network CAS participates.

## Measure concurrent work

Run the following separately on an idle Mac. The last command also tests
recursive directory cloning, an optional experiment.

```sh
BB_LOAD=1 BB_SLOTS=4 BB_FILES=1024 BENCHTIME=10x ./tools/benchmark-doublebuffer.sh

BB_LOAD=1 BB_COLD=1 BB_LATENCY=1ms BENCHTIME=5x ./tools/benchmark-doublebuffer.sh

BB_LOAD=1 BB_TEMPLATES=1 BB_READ_PERCENT=1 BB_FILES=10000 \
  BB_SLOTS=2 BENCHTIME=5x ./tools/benchmark-doublebuffer.sh
```

`BenchmarkLoad` uses a nested SDK subtree, different per-action input markers
and a mix of 256 B, 4 KiB and 256 KiB files. Each command reads and hashes
a fraction of the SDK, writes an output, then reads it during simulated upload.
All slots share eight input permits, four speculative permits, two cleanup
permits and a cache per method. Input bytes come from memory.

| Variable | Default | Meaning |
| --- | --- | --- |
| `BB_LOAD` | 0 | Set to 1 to select the concurrent suite. |
| `BB_SLOTS` | 4 | Number of concurrent slots, 1 to 64. |
| `BB_FILES` | 1024 | SDK files per tree, 1 to 100000. Start small and check available disk space. |
| `BB_READ_PERCENT` | 5 | Percentage of SDK files read per action, 1 to 100. |
| `BB_COLD` | 0 | Set to 1 to start each case with an empty application cache. Later actions can hit that cache. OS caches are untouched. |
| `BB_LATENCY` | 0s | Additional delay per file fetched from the synthetic source. |
| `BB_TEMPLATES` | 0 | Enable real recursive Darwin clone tests and a warm template benchmark. |
| `COUNT` | 1 | Go benchmark repetitions per case. |
| `BENCHTIME` | 20x | Iterations per slot or a Go benchmark duration. |
| `BENCH` | suite-dependent | Override the Go benchmark filter, for example `BenchmarkLoad/clone/cleanup` with `BB_LOAD=1`. |

### Methods

* `write` creates every file directly.
* `hardlink` uses Buildbarn's stock hardlinking file fetcher in the concurrent suite.
* `clone` uses a private, byte- and count-bounded LRU with independent APFS
  clones. Trusted CAS writes are hashed once while streaming. Cache entries
  remain pinned during clones. A speculative miss can fill spare capacity
  or write directly to the staging bank, without evicting foreground data.
* `template` provisions an immutable, symlink-free SDK subtree directly from
  authorized CAS inputs before timing. A matching REv2 directory digest at
  any depth lets the walker request a recursive APFS clone. A miss takes the
  standard walk. Clone failures abort preparation. Provisioning and disposal
  of the shared template are outside the timer. Measure those separately
  before choosing an allowlist.

Darwin uses real file clones. Linux runs write and hardlink benchmarks and
emulates file clones only in correctness tests. The portable template test
uses a copy stand-in unless `BB_TEMPLATES=1` on Darwin. The experimental
template path still incurs filesystem metadata work and full cleanup.
All methods materialize the complete input tree before execution.

### Modes

| Mode | Work on the other bank |
| --- | --- |
| `serial` | Reuse one bank and wait for cleanup each time. |
| `cleanup` | Clean the previous tree and prepare the next root on assignment. |
| `lookahead` | Clean and stage a correct hint at the start of execution. |
| `mixed-late` | Offer a hint halfway through reading inputs, with every fourth offer incorrect. Concurrent suite only. |
| `mispredict` | Offer a different root. Cancel and join its writers, then use the first clean bank. |

### Interpret the results

* `actions/s` is total concurrent throughput. In the concurrent suite each
  slot runs `b.N` actions, so Go's `ns/op`, `B/op` and `allocs/op` cover one
  action per slot together. In the quick suite an operation is one action.
  The timer includes first preparation, background work and final drain.
* `p50-ready-us` and `p95-ready-us` include waiting for the previous cleanup
  in serial mode and stop at command entry. Gather at least 100 observations
  before interpreting p95.
* `prepare-us` and `clean-us` sum elapsed work across both banks including
  discarded hints and semaphore waits, normalized per action. These phases
  overlap and their sum may exceed wall time.
* `fetches` counts requests reaching the in-memory file source per completed
  action, including discarded work. The initial warmup is excluded.

Compare like-for-like methods, input counts, cache state and concurrency.
Use `serial` vs `cleanup` to isolate the effect of alternating workspaces,
then compare early, late and incorrect hints against `cleanup`. Alternate
test order between runs and check CPU load and thermal throttling. Real
NFSv4.1 traffic, network CAS, production builds and sandbox overhead require an
end-to-end run on the same target graph with comparable cache state.

## Controller integration notes

Create one `IOBudget` per worker and pass it to every
`NewNativeStorageWithBudget`. Keep the speculative limit below the input
limit to reserve foreground capacity. `NewNativeStorage` is for standalone
single-slot use. It relies on the walker's local file semaphore. Attach
optional templates before preparing any work. All storage and cache handles
must remain live through `Slot.Close`. Drain all attached slots before
disposing of templates. Use only a direct sequential CAS fetcher for cache
fills.

`Execute` accepts an early suggestion. During `Run`, `OfferHint` can accept
one later suggestion for the exact active lease. Revoke its context on expiry.
Every command still requires an assignment. The trusted callback must confirm
the exact lease and wait for all writers to stop. After upload and flush,
the controller schedules cleanup and checks for a clean bank before reuse.
Treat a quarantine as a worker health failure.
