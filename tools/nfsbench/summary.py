"""Summarize paired rounds. Missing runs, duplicate rows and seed drift are fatal."""

import csv
import math
import sys
from pathlib import Path
from statistics import median

RPC = [
    "Getattr",
    "Read32K",
    "Read128K",
    "Write32K",
    "Write128K",
    "Alternating",
    "Jitter",
    "Large",
    "Metadata",
    "Mixed",
    "Mixed4",
    "Read32Kx4",
]
FIELDS = ["Empty", "Handle", "Odd", "Below", "At", "Above", "NoBody", "Partial"]
CASES = ["RPC/" + s for s in RPC] + ["Opaque/" + s for s in FIELDS]
SUITES = {"main": ("base", "opaque", "replies", "both"), "staged": ("base", "opaque", "staged")}


def read(path, rounds, variants):
    rows = {}
    counts = {}
    positions = {}
    with path.open() as f:
        for record in csv.DictReader(f):
            r, case, variant = int(record["round"]), record["benchmark"], record["variant"]
            key = r, case, variant
            pos, n = int(record["position"]), int(record["iterations"])
            if (
                r not in range(1, rounds + 1)
                or case not in CASES
                or variant not in variants
                or int(record["seed"]) != 431000 + r
                or key in rows
                or n <= 0
                or counts.setdefault(case, n) != n
                or pos not in range(1, len(variants) + 1)
                or positions.setdefault((r, pos), variant) != variant
            ):
                raise ValueError(f"Inconsistent benchmark record {record}")
            vals = tuple(float(record[k]) for k in ("ns_op", "bytes_op", "allocs_op"))
            if not all(math.isfinite(x) and x >= 0 for x in vals) or vals[0] == 0:
                raise ValueError(f"Bad measurement {record}")
            rows[key] = vals
    if rounds < 1 or len(rows) != rounds * len(CASES) * len(variants):
        raise ValueError("Missing benchmark records")
    return rows


def main(path, rounds, suite):
    variants = SUITES[suite]
    rows = read(path, rounds, variants)
    pairs = [(v, "base") for v in variants[1:]] + [(variants[-1], "opaque")]
    out = path.with_name("summary.csv")
    with out.open("w", newline="") as f:
        writer = csv.writer(f, lineterminator="\n")
        writer.writerow(
            [
                "case",
                "candidate",
                "reference",
                "rounds",
                "median_ns",
                "median_B",
                "median_allocs",
                "paired_ns_pct",
                "paired_B_delta",
                "faster_rounds",
                "best_pct",
                "worst_pct",
            ]
        )
        for case in CASES:
            for candidate, reference in pairs:
                a, b = [
                    [rows[r, case, v] for r in range(1, rounds + 1)] for v in (candidate, reference)
                ]
                changes = [(x[0] / y[0] - 1) * 100 for x, y in zip(a, b)]
                writer.writerow(
                    [
                        case,
                        candidate,
                        reference,
                        rounds,
                        *(round(median(v), 4) for v in zip(*a)),
                        round(median(changes), 2),
                        median(x[1] - y[1] for x, y in zip(a, b)),
                        sum(d < 0 for d in changes),
                        round(min(changes), 2),
                        round(max(changes), 2),
                    ]
                )
    print(f"Verified {len(rows)} measurements. Paired comparisons in {out}")


if __name__ == "__main__":
    main(Path(sys.argv[1]), int(sys.argv[2]), sys.argv[3])
