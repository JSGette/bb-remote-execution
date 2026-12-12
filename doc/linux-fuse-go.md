# Linux Buildbarn FUSE and native Go build measurements

Measured on 12 December 2026 using [the generated Go project](../pkg/builder/doublebuffer/go_build_test.go).
See [raw samples](linux-fuse-go-samples.txt) and the [reproduction instructions](../pkg/builder/doublebuffer/README.md#compare-against-buildbarn-fuse-on-linux).

## Findings

At one slot, ordinary file writes with asynchronous cleanup beat FUSE in
all seven rounds, with a median paired throughput gain of 25.8%. With four
slots sharing the four-CPU quota the same method won four rounds, with a
median gain of 4.7%. Even perfect early hints yielded only a 1.5% paired
gain over FUSE at four slots. Treat these small differences as inconclusive.

The virtual tree was ready almost immediately. At one slot the median
link phase took 102.38 ms through FUSE versus 67.11 ms with serial writes.
At four slots native preparation became more expensive and the advantage
in tool times narrowed for some modes. These timings do not identify a
single cause of contention.

Warm serial hardlinks beat FUSE in all rounds at both slot counts. The
hardlink advantage exists without double buffering. A shared inode is
unsuitable as an isolation mechanism for untrusted actions. The results
do not establish the performance of APFS clones or NFSv4.1 on macOS.

## Method

- Linux 6.18.64 x86-64 on AMD EPYC 9V74, a four-CPU cgroup quota, 16 GiB memory limit and Go 1.27.4 with `GOMAXPROCS=4`. All variants ran in the same private user and mount namespaces. The native temporary filesystem and the FUSE pool backing file used OverlayFS.
- Buildbarn virtual and FUSE implementations from bb-remote-execution at `955cc5a`, go-fuse v2.12.1 and bb-storage at `c372524a001a`. One shared kernel FUSE mount per case, writeback caching requested, 300 s entry and attribute validity, a 4 KiB sector pool and 256 MiB logical pool capacity per slot. The harness verifies the mount type. Mount creation and teardown are excluded.
- Each action compiled a 128-fragment synthetic Go library plus its driver and main package, linked the executable, ran it, verified the output and hashed the executable. Direct compiler and linker invocations bypassed the Go action cache. The input tree included precompiled runtime archives. The benchmark modeled local output collection through the workspace path on every backend.
- The synthetic CAS held immutable bytes in memory with no added latency. Each case prepared and removed all three input roots before timing. This primes the native hardlink cache. FUSE only resolves files on demand, so this step does not read their contents. OS caches were left intact.
- Seven rounds for each slot count. Each round exercised all seven variants in a rotating order. Each timed case executed five actions per slot including initial materialization and final drain. The 98 observations cover 1,225 timed actions. Go benchmark calibration runs are excluded.
- The virtual baseline uses Buildbarn's shared build directory creator and waits for removal on every turn. Native modes use the same local harness with direct writes or the stock hardlink fetcher. Hardlinks share writable inode state and are a trusted comparison only. Lookahead assumes perfect early suggestions. The full scheduler, runner RPC, remote CAS and production sandbox are outside this comparison.

## Throughput

Rates are total completed actions per second across all slots. Each row gives the median and range across seven rounds. Changes are medians of paired throughput ratios in each round. The paired change can differ from the ratio of the two independently reported medians. Wins count rounds with higher throughput than FUSE.

### 1 execution slot

| Method and mode | Actions/s | Min–max | vs FUSE | Wins | vs serial with same method |
| --- | ---: | ---: | ---: | ---: | ---: |
| `fuse/serial` | 3.925 | 3.17–4.12 | — | — | — |
| `write/serial` | 4.336 | 4.07–4.74 | +14.8% | 6/7 | — |
| `write/cleanup` | 4.857 | 4.61–5.18 | +25.8% | 7/7 | +8.6% |
| `write/lookahead` | 4.991 | 4.70–5.33 | +27.1% | 7/7 | +15.6% |
| `hardlink/serial` | 5.226 | 4.64–5.64 | +34.3% | 7/7 | — |
| `hardlink/cleanup` | 5.334 | 4.73–5.93 | +45.5% | 7/7 | +1.2% |
| `hardlink/lookahead` | 5.173 | 4.72–5.63 | +37.2% | 7/7 | -0.8% |

### 4 execution slots

| Method and mode | Actions/s | Min–max | vs FUSE | Wins | vs serial with same method |
| --- | ---: | ---: | ---: | ---: | ---: |
| `fuse/serial` | 8.159 | 7.48–8.87 | — | — | — |
| `write/serial` | 7.998 | 7.68–9.31 | +2.7% | 4/7 | — |
| `write/cleanup` | 8.581 | 8.10–9.18 | +4.7% | 4/7 | +8.4% |
| `write/lookahead` | 8.258 | 7.44–9.12 | +1.5% | 4/7 | -7.0% |
| `hardlink/serial` | 10.605 | 9.15–11.60 | +24.9% | 7/7 | — |
| `hardlink/cleanup` | 9.837 | 9.27–11.34 | +23.5% | 7/7 | -6.2% |
| `hardlink/lookahead` | 9.911 | 9.17–10.58 | +16.9% | 7/7 | -7.2% |

## Phase timings

Values are medians of per-run mean elapsed milliseconds per action, including child process startup. Prepare and cleanup may overlap other work. Each column has its own median. Adding the columns does not reconstruct wall time. FUSE reads of input bytes are charged to the tools that touch them. Native file creation happens in preparation. The FUSE fetch counter reports chunk requests, including repeated ranges of a blob, while native fetches count files.

| Slots | Method and mode | Prepare | Compile | Link | Verify | Hash | Clean |
| ---: | --- | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | `fuse/serial` | 0.03 | 159.02 | 102.38 | 1.44 | 1.81 | 1.66 |
| 1 | `write/serial` | 17.58 | 142.33 | 67.11 | 1.44 | 1.74 | 3.53 |
| 1 | `write/cleanup` | 17.97 | 114.26 | 61.90 | 1.47 | 1.68 | 5.01 |
| 1 | `write/lookahead` | 18.31 | 132.76 | 62.09 | 1.36 | 1.67 | 3.44 |
| 1 | `hardlink/serial` | 1.68 | 118.50 | 67.87 | 1.40 | 1.61 | 1.50 |
| 1 | `hardlink/cleanup` | 2.24 | 117.80 | 61.53 | 1.29 | 1.68 | 1.71 |
| 1 | `hardlink/lookahead` | 2.08 | 119.98 | 64.58 | 1.30 | 1.63 | 1.72 |
| 4 | `fuse/serial` | 0.05 | 280.46 | 180.76 | 3.88 | 2.94 | 3.11 |
| 4 | `write/serial` | 57.07 | 275.00 | 134.00 | 4.90 | 2.22 | 7.41 |
| 4 | `write/cleanup` | 54.67 | 256.37 | 132.69 | 4.32 | 1.99 | 7.57 |
| 4 | `write/lookahead` | 87.12 | 311.42 | 142.32 | 4.95 | 2.29 | 6.99 |
| 4 | `hardlink/serial` | 4.00 | 249.16 | 117.62 | 3.63 | 2.03 | 2.02 |
| 4 | `hardlink/cleanup` | 4.66 | 261.40 | 120.00 | 2.98 | 2.14 | 2.29 |
| 4 | `hardlink/lookahead` | 6.35 | 267.62 | 131.00 | 3.59 | 2.13 | 2.16 |
