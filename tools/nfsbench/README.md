# Reviewing go-xdr allocation changes on Buildbarn NFSv4.1

**13 December 2026.** Keep the decoder optimization under review. Replace the
eager allocation for large fields before proposing it upstream. Defer the
exact-size reply pool until real worker traces show enough repeated reply
sizes to justify its cost. These are Linux microbenchmarks. They cannot
predict the change in macOS build time.

## Review findings

### High priority — memory allocated before the payload arrives

[opaque.patch](opaque.patch) checks the schema limit, then immediately
allocates the entire declared payload for lengths up to 256 KiB. That
simplifies successful decoding. It also makes an incomplete read expensive.
In the six-round comparison below, an empty body consumed about 446 times
the allocation of the original decoder. All versions correctly reported
an unexpected EOF. A test that checks only the error misses this regression.

| Declared 256 KiB | Upstream B/op | Eager B/op | Staged B/op |
| --- | ---: | ---: | ---: |
| No payload received | 588 | 262,150 | 516 |
| 64 bytes received | 1,612 | 262,150 | 516 |
| Complete payload | 1,048,150 | 262,150 | 436,743 |

Values are rounded medians of allocated bytes, including decoder overhead.
They do not measure peak RSS or retained heap. The eager path also has a
sharp cutoff. In the main series a complete 262,144-byte field cost
262,151 B/op. Adding one byte raised it to 1,048,153 B/op as decoding
returned to the original growing buffer.

[staged.patch](staged.patch) is a separate experiment against upstream.
It starts with at most 512 bytes, grows by up to 4x as bytes arrive and
caps the final allocation at the declared length. Above 256 KiB it uses
the existing streaming path. This preserves most of the fixed-size WRITE
benefit while avoiding the full allocation on early EOF.

There is still a tradeoff. An [additional sweep](results/interrupted.csv)
tested 14 cut points, with 512 decodes per point. After exactly 32,768
payload bytes the staged decoder allocated 174,599 B/op against 130,637
upstream. The next buffer had already been allocated when EOF arrived.
At 32,767 bytes the corresponding numbers were 43,525 and 130,637.
This experiment does not establish that 4x growth or this cutoff is optimal.

### Medium priority — the pool depends on identical reply sizes

[replies.patch](replies.patch) stores serialized replies in one sync.Pool per
server. A Get that returns the wrong capacity discards that buffer. Even a
four-byte difference in adjacent requests largely removes the allocation
benefit. Go can also discard pooled values during garbage collection.

| READ workload | Pool only vs upstream, time | Faster rounds | Paired allocated byte change |
| --- | ---: | ---: | ---: |
| Fixed 32 KiB | −25.58% | 8/8 | −40,642 B/op |
| Fixed 128 KiB | −23.30% | 7/8 | −135,534 B/op |
| Alternating 32,768 and 32,772 bytes | −4.79% | 7/8 | −4,351 B/op |
| Random 30–34 KiB | −0.11% | 4/8 | +28 B/op |

The pool introduces overhead even outside the eligible capacity range.
Compiler escape analysis on Go 1.27.4 places the captured `pooled` flag on
the heap. GETATTR with the pool alone used 116 allocations versus 115
upstream. A follow-up should avoid capturing that flag, preserve the
service's exact buffer capacity contract, and evaluate size classes only
after collecting a real size histogram. Keep session reply data independent
of scratch buffers. The writer must finish before a buffer returns to the pool.

### Mixed workloads and parallelism

The main series used eight rounds and all four combinations of the two
original patches. Percentages are medians of within-round time changes
relative to upstream. A negative value means less time per completed RPC.
The last column counts improvements with both patches.

| Workload | Eager only | Pool only | Both | Both faster |
| --- | ---: | ---: | ---: | ---: |
| GETATTR | +6.58% | +6.24% | −1.54% | 4/8 |
| WRITE 32 KiB | −50.53% | +0.09% | −49.02% | 8/8 |
| WRITE 128 KiB | −62.35% | −5.45% | −60.52% | 8/8 |
| READ 512 KiB | −5.28% | −5.80% | +4.77% | 2/8 |
| Metadata-heavy | −8.30% | −6.75% | −11.87% | 7/8 |
| Mixed, one slot | −11.03% | −2.81% | −11.50% | 8/8 |
| Mixed, four slots | −14.46% | −15.39% | −9.35% | 5/8 |
| READ 32 KiB, four slots | +7.56% | −9.03% | −20.79% | 6/8 |

Comparing **both directly to eager only** in the same rounds, adding the
pool increased median paired time by 1.55% for mixed serial traffic and
23.88% for mixed parallel traffic. The latter ranged from −32.19% to
+57.93%. These results show substantial noise and no reliable additive
benefit. Four-slot ns/op measures elapsed time divided by total completions.
It is an inverse throughput metric, not individual request latency.

A separate six-round series compared the staged decoder, the eager
decoder and upstream, without pooling. The staged variant reduced WRITE
32 KiB time by 40.49% and WRITE 128 KiB time by 55.13% against upstream
in six out of six rounds. It took about 20% and 19% longer than the eager
path respectively. Staged mixed traffic improved by 12.22% in the serial
case (5/6) and 13.12% with four slots (4/6). Avoid extrapolating these
synthetic mixes to a real compiler.

[Main measurements](results/main/raw.csv) · [Paired comparisons](results/main/summary.csv) ·
[Staged measurements](results/staged/raw.csv) · [Staged comparisons](results/staged/summary.csv)

## Correctness checks

Coverage-guided Go fuzzing and randomized performance tests are separate.
Fuzzer execution rates include instrumentation and test setup. They are
not benchmark results.

| Property | Variant | Fuzz executions | Result |
| --- | --- | ---: | --- |
| [XDR decoder equivalence](results/opaque-fuzz.log) | Both original patches | 2,821,667 | Passed |
| [XDR decoder equivalence](results/staged-fuzz.log) | Staged | 508,601 | Passed |
| [RPC response reuse](results/reply-fuzz.log) | Both original patches | 276,421 | Passed |
| [NFS compound sequences](results/compound-fuzz.log) | Both original patches | 9,294 | Passed |

- The decoder oracle imports a second copy of the exact unmodified
  go-xdr runtime. Compare payload bytes, nil versus empty, consumed and
  remaining bytes, error text and error identity for EOF and interruptions.
  Include fragmented reads, terminal errors alongside data, padding, size
  limits, truncation and the allocation cutoff.
- The RPC test compares the entire serialized response against an
  independently built record. It varies payload and verifier lengths,
  changes the header boundary without changing capacity and simulates a
  partial write followed by a connection error. A deterministic test uses
  eight concurrent clients sharing a server. A particular sync.Pool reuse
  schedule is never guaranteed.
- The NFS test generates bounded valid transactions with two slots, reads
  back writes against an independent byte image, checks short reads and
  replays completed calls. It does not exercise simultaneous duplicates
  on the same slot. A separate replay test interleaves a second slot's
  same-size response before retrying the first.
- The benchmark package passed race tests for all five variants.
  The original go-xdr runtime and RPC server tests passed under the race
  detector with both patches and with the staged decoder using locally
  generated mocks. A Darwin ARM64 cross-build of the test binary succeeded.
  No Darwin mount or compiler benchmark ran here.

## Reproduction and limits

Use Go 1.27.4, Git, Bash, Python 3 and a short temporary directory path
for Unix sockets. Run from the root of this fork. A deployment, elevated
privileges and a separate go-xdr checkout are unnecessary. The scripts
create private temporary copies of the pinned dependency and use a
separate Go module file per variant. The oracle is added with a Go test
overlay. The work directories are printed and retained for inspection.

```sh
tools/nfsbench/check.sh 40s
tools/nfsbench/run.sh 8 2048 main
tools/nfsbench/run.sh 6 2048 staged
```

The check script runs race tests, benchmarks interrupted decodes, then
fuzzes each property for the supplied duration. The recorded campaigns
used 40 seconds per target, except for 35 seconds on NFS sequences.
Counts vary with the machine and local Go fuzz corpus.

The measurements used Linux amd64, an AMD EPYC 9V74, a four-CPU quota and
GOMAXPROCS=4. The Buildbarn source was [1f25468](https://github.com/JSGette/bb-remote-execution/commit/1f25468534d4150d637242be07d79b6260473539)
and the [go-xdr baseline](https://github.com/buildbarn/go-xdr/commit/a2095890273efee7f8bb2b0007914f8b66398c57)
already sizes RPC responses before serialization.

- One server per case runs Buildbarn's NFS41Program, MetricsProgram and
  ONC RPC over Unix sockets. Each slot has a connection and separate
  in-memory file. The timed loop sends pre-encoded SEQUENCE, PUTFH and
  one operation with AUTH_NONE and an anonymous state ID. It checks status,
  slot, sequence, READ contents, EOF, padding and WRITE count. Socket I/O
  and client checks contribute to time. No CAS, real mount, Darwin kernel,
  OPEN/CLOSE traffic or compiler is included.
- Each round uses seed 431000 plus the round number. Each slot replays
  a deterministic trace of 256 requests. The same trace is used across
  variants in a round. Each RPC case completes 2,048 operations in total,
  split evenly across active slots. Each field case runs 512 iterations.
  The main series rotates four orders twice. The staged series uses all
  six permutations. Cases within a binary have a fixed order.
- Metadata uses 90% GETATTR, 8% READ and 2% WRITE probabilities. Mixed
  uses 30%, 50% and 20%. For those mixes, 75% of lengths come from the
  [boundary list](rpc_test.go) spanning 1 byte to 512 KiB. The rest are
  uniform from 1 byte through 256 KiB. These probabilities are synthetic.
  GETATTR alone does not model LOOKUP-heavy traffic.
- The [summary script](summary.py) verifies paired cases and reports
  median time ratios, absolute allocation deltas, ranges and win counts.
  Recompute with `python3 tools/nfsbench/summary.py /path/to/raw.csv 8 main`.
  Overlapping results and sign changes warrant more samples. No p95 or
  statistical significance is inferred from these short runs.

Before attributing a build speedup to these changes, replay the macOS
four-runner workloads on the same revision and toolchain. Record actual
request sizes, per-operation counts, allocation profiles, GC CPU, peak RSS,
elapsed time and output digests with action cache hits disabled.
