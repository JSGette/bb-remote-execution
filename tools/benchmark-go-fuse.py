#!/usr/bin/env python3
"""Run paired Buildbarn FUSE and native Go build benchmarks on Linux."""

import argparse
import os
import platform
import random
import statistics
import subprocess
import tempfile
from pathlib import Path

CASES = ["fuse/serial"] + [
    f"{method}/{mode}"
    for method in ("write", "hardlink")
    for mode in ("serial", "cleanup", "lookahead")
]


def run_case(binary, case, env, iterations):
    pattern = ("^BenchmarkGoFUSE$" if case == "fuse/serial" else
               "^BenchmarkGoBuild$/^" + case.replace("/", "$/^") + "$")
    result = subprocess.run(
        [binary, "-test.run=^$", "-test.bench=" + pattern,
         f"-test.benchtime={iterations}x", "-test.timeout=30m"],
        env=env, stdout=subprocess.PIPE, text=True,
    )
    rows = [line for line in result.stdout.splitlines() if line.startswith("Benchmark")]
    if result.returncode or len(rows) != 1:
        raise SystemExit(f"Benchmark failed or skipped for {case}\n{result.stdout}")
    return rows[0]


def summarize(lines):
    # Compare throughput in the same round to reduce bias from host drift.
    samples = {}
    for line in lines:
        slots, rnd, case, _, _, ns, unit, *_ = line.split()
        if unit != "ns/op":
            raise ValueError(f"Unexpected benchmark output: {line}")
        samples.setdefault(int(slots), {}).setdefault(case, {})[rnd] = int(slots) * 1e9 / float(ns)
    print("slots  method/mode          median actions/s   paired change vs FUSE")
    for slots, cases in sorted(samples.items()):
        baseline = cases["fuse/serial"]
        for case in CASES:
            values = cases[case]
            if values.keys() != baseline.keys():
                raise ValueError("Missing paired rounds")
            change = statistics.median(values[r] / ref - 1 for r, ref in baseline.items())
            print(f"{slots:5}  {case:20} {statistics.median(values.values()):16.3f} {change:+19.1%}")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--slots", type=int, nargs="+", default=[1, 4])
    parser.add_argument("--rounds", type=int, default=len(CASES))
    parser.add_argument("--iterations", type=int, default=5)
    parser.add_argument("--files", type=int, default=128)
    parser.add_argument("--procs", type=int, default=4)
    parser.add_argument("--summarize", type=Path, help="read a previous samples.txt only")
    args = parser.parse_args()
    if args.summarize:
        summarize(args.summarize.read_text().splitlines())
        return
    if platform.system() != "Linux" or not Path("/dev/fuse").exists():
        parser.error("Linux with /dev/fuse is required")
    if min(args.rounds, args.iterations, args.procs) < 1 or len(set(args.slots)) != len(args.slots):
        parser.error("Use positive counts and distinct slot settings")
    os.chdir(Path(__file__).resolve().parents[1])
    out = Path(tempfile.mkdtemp(prefix="bb-go-fuse-"))
    print(f"Results in {out}", flush=True)
    env = dict(os.environ, GOMAXPROCS=str(args.procs), BB_FILES=str(args.files),
               BB_GO="1", BB_FUSE="1", BB_LATENCY="0s", BB_COLD="0")
    with (out / "environment.txt").open("w") as meta:
        print(platform.system(), platform.release(), platform.machine(), args, file=meta, flush=True)
        for cmd in [["go", "version"], ["git", "rev-parse", "HEAD"]]:
            subprocess.run(cmd, check=True, stdout=meta)
    order = CASES.copy()
    random.Random(955).shuffle(order)
    with tempfile.TemporaryDirectory() as tmp, (out / "samples.txt").open("w") as raw:
        binary = Path(tmp) / "bench"
        subprocess.run(["go", "test", "-c", "-o", binary, "./pkg/builder/doublebuffer"],
                       env=env, check=True)
        for slots in args.slots:
            env["BB_SLOTS"] = str(slots)
            for rnd in range(args.rounds):
                # Each method occupies every position once in seven rounds.
                offset = rnd % len(order)
                for case in order[offset:] + order[:offset]:
                    line = run_case(binary, case, env, args.iterations)
                    print(slots, rnd + 1, case, line, file=raw, flush=True)
                print(f"{slots} slots, round {rnd + 1}/{args.rounds}", flush=True)
    summarize((out / "samples.txt").read_text().splitlines())


if __name__ == "__main__":
    main()
