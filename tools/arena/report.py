"""Reconcile Bazel's concatenated SpawnExec records with Buildbarn attempts."""

import csv
import json
import math
import re
import sys
from collections import Counter
from datetime import datetime
from pathlib import Path
from statistics import median

# A missing or skipped target should fail even if all builds skipped it.
# These counts describe the pinned Linux toolchain and source versions.
WORKLOADS = {
    "gtest": (
        {"source": 27, "link": 6, "test": 3},
        {"//:gtest_samples", "//:sample9_unittest", "//:sample10_unittest"},
        60,
    ),
    "abseil": (
        {"source": 144, "header": 143, "link": 63, "test": 4},
        {
            "//absl/strings:str_cat_test",
            "//absl/time:time_test",
            "//absl/container:flat_hash_map_test",
            "//absl/status:status_test",
        },
        637,
    ),
}


def spawns(path):
    decoder = json.JSONDecoder()
    # Advance a cursor instead of copying the remaining multi-MiB log
    # after each spawn. Bazel does not insert separators between records.
    data = path.read_text()
    offset = 0
    while offset < len(data):
        if data[offset].isspace():
            offset += 1
            continue
        action, offset = decoder.raw_decode(data, offset)
        yield action


def check(ok, message):
    if not ok:
        raise ValueError(message)


def phase(action):
    mnemonic = action["mnemonic"]
    if mnemonic == "CppCompile":
        # Abseil opts into parse_headers. Bazel 8 reports those checks as
        # CppCompile but they emit a .processed marker instead of an object.
        if any(o["path"].endswith(".processed") for o in action["actualOutputs"]):
            return "header"
        return "source"
    return {"CppLink": "link", "TestRunner": "test"}.get(mnemonic, mnemonic)


def phase_stats(run, kind, durations):
    times = sorted(durations)
    return {
        "run": run.name,
        "phase": kind,
        "actions": len(times),
        "sum_s": round(sum(times), 3),
        "median_s": round(median(times), 5),
        "p95_s": round(times[math.ceil(0.95 * len(times)) - 1], 5),
        "max_s": round(times[-1], 5),
    }


def inspect_spawns(run, workload):
    expected_counts, expected_tests, output_count = WORKLOADS[workload]
    durations = {}
    digests = Counter()
    artifacts = {}
    tests = set()
    for a in spawns(run / "actions.json"):
        check(
            a["runner"] == "remote" and not a["cacheHit"] and a["exitCode"] == 0,
            f"{run}: local, cached or failed spawn for {a['targetLabel']}",
        )
        digests[a["digest"]["hash"]] += 1
        kind = phase(a)
        seconds = float(a["metrics"]["executionWallTime"].removesuffix("s"))
        durations.setdefault(kind, []).append(seconds)
        if kind == "test":
            # Test XML and logs contain timestamps.
            tests.add(a["targetLabel"])
        else:
            for output in a["actualOutputs"]:
                path = output["path"]
                check(path not in artifacts, f"{run}: duplicate output {path}")
                artifacts[path] = output["digest"]["hash"]
    counts = {kind: len(times) for kind, times in durations.items()}
    check(counts == expected_counts, f"{run}: unexpected action mix {counts}")
    check(tests == expected_tests, f"{run}: unexpected test targets {tests}")
    check(
        len(artifacts) == output_count,
        f"{run}: expected {output_count} outputs, got {len(artifacts)}",
    )
    breakdown = [phase_stats(run, kind, times) for kind, times in sorted(durations.items())]
    return digests, artifacts, breakdown


def read_run(run, mode, workload):
    digests, artifacts, breakdown = inspect_spawns(run, workload)
    worker = (run / "worker.log").read_text()
    attempts = Counter(re.findall(r" Action: .*?/action/([0-9a-f]{64})-", worker))
    check(attempts.keys() == digests.keys() and attempts >= digests, f"{run}: action mismatch")
    records = re.findall(r"Sector arena action=(\w+) bank=(\d) sectors=(\d+) drained=(\w+)", worker)
    native = re.findall(r"Private workspace action=(\w+) bank=(\d) generation=(\d+)", worker)
    check(bool(native) == (mode == "native"), f"{run}: unexpected native workspace mode")
    if mode == "native":
        check(Counter(r[0] for r in native) == attempts, f"{run}: missing private workspace record")
        check({r[1] for r in native} == {"0", "1"}, f"{run}: inactive workspace")
    if mode in ("arena", "single"):
        check(Counter(r[0] for r in records) == attempts, f"{run}: missing bank record")
        expected = {"0"} if mode == "single" else {"0", "1"}
        check(
            {r[1] for r in records} == expected and all(int(r[2]) for r in records),
            f"{run}: inactive bank or empty allocation",
        )
    else:
        check(not records, f"{run}: unexpected sector arena")
    log = (run / "bazel.log").read_text()
    n = len(WORKLOADS[workload][1])
    check(f"Executed {n} out of {n} tests: {n} tests pass." in log, f"{run}: tests did not pass")
    elapsed = float(re.search(r"Elapsed time: ([0-9.]+)s", log)[1])
    metadata = [
        json.loads(line.split("ExecuteResponse: ", 1)[1])["result"]["executionMetadata"]
        for line in worker.splitlines()
        if "ExecuteResponse: " in line
    ]
    check(len(metadata) == attempts.total(), f"{run}: incomplete worker log")

    def seconds(start, end):
        def stamp(m, key):
            return datetime.fromisoformat(m[key + "Timestamp"])

        return [(stamp(m, end) - stamp(m, start)).total_seconds() for m in metadata]

    # The worker's final phase spans output collection, directory close
    # and storage flush. The outer arena executor retires the bank later.
    upload = phase_stats(run, "output", seconds("outputUploadStart", "outputUploadCompleted"))
    breakdown.append(upload)
    usage = [
        u
        for m in metadata
        for u in m["auxiliaryMetadata"]
        if u["@type"].endswith("FilePoolResourceUsage")
    ]
    check(len(usage) == attempts.total(), f"{run}: missing file pool statistics")
    banks = records or native
    row = {
        "run": run.name,
        "elapsed_s": elapsed,
        "attempts": attempts.total(),
        "worker_sum_s": round(sum(seconds("workerStart", "workerCompleted")), 3),
        "execution_sum_s": round(sum(seconds("executionStart", "executionCompleted")), 3),
        "upload_sum_s": upload["sum_s"],
        "files": sum(int(u.get("filesCreated", 0)) for u in usage),
        "written_bytes": sum(int(u.get("writesSizeBytes", 0)) for u in usage),
        "bank_0": sum(r[1] == "0" for r in banks),
        "bank_1": sum(r[1] == "1" for r in banks),
        "sectors": sum(int(r[2]) for r in records),
        "deferred": sum(r[3] == "false" for r in records),
    }
    if mode == "native":
        # The naive directory uses POSIX I/O directly. Its empty FilePool
        # statistics do not indicate that no files were written.
        for key in ("files", "written_bytes", "sectors", "deferred"):
            row[key] = ""
    if (run.parent / "modes").exists():
        check(
            json.loads((run / "runner.json").read_text())["experimentalLinuxBubblewrap"],
            f"{run}: missing input sandbox",
        )
        row["input_sum_s"] = round(sum(seconds("inputFetchStart", "inputFetchCompleted")), 3)
    print(
        f"{run.name}: {elapsed:.3f}s, {attempts.total()} attempts"
        + (f", {row['deferred']} deferred drains" if records else "")
    )
    return row, (digests, artifacts), breakdown


def write_csv(path, rows):
    with path.open("w", newline="") as out:
        writer = csv.DictWriter(out, fieldnames=rows[0].keys(), lineterminator="\n")
        writer.writeheader()
        writer.writerows(rows)


def main(root):
    marker = root / "workload"
    # Results from the original GoogleTest harness have no marker.
    workload = marker.read_text().strip() if marker.exists() else "gtest"
    check(workload in WORKLOADS, f"Unknown workload {workload}")
    modes = root / "modes"
    if modes.exists():
        check(modes.read_text().split() == ["stock", "single", "native"], "Unexpected modes")
        times = {"stock": [], "single": [], "native": []}
    else:
        times = {"stock": [], "arena": []}
    phases = []
    reference = None
    rows = []
    # Account for the rotated starting mode and reject interrupted rounds.
    rounds = {int(d.name.split("-")[0]) for mode in times for d in root.glob(f"*-{mode}")}
    check(rounds, "No benchmark runs found")
    planned = root / "rounds"
    count = int(planned.read_text()) if planned.exists() else len(rounds)
    check(rounds == set(range(1, count + 1)), "Missing benchmark round")
    for pair in sorted(rounds):
        for mode, samples in times.items():
            run = root / f"{pair}-{mode}"
            check(run.is_dir(), f"Missing run {run}")
            row, actual, breakdown = read_run(run, mode, workload)
            phases.extend(breakdown)
            rows.append(row)
            if reference is None:
                reference = actual
            check(actual == reference, f"{run}: action or output digest changed")
            samples.append(row["elapsed_s"])
    write_csv(root / "summary.csv", rows)
    write_csv(root / "phases.csv", phases)
    stock = times.pop("stock")
    print(f"Matched {reference[0].total()} actions and {len(reference[1])} non-test outputs.")
    print(f"Median stock {median(stock):.3f}s")
    for mode, samples in times.items():
        delta = median(a / s - 1 for a, s in zip(samples, stock))
        print(f"Median {mode} {median(samples):.3f}s, median paired elapsed change {delta:+.2%}")
    if modes.exists():
        delta = median(n / s - 1 for n, s in zip(times["native"], times["single"]))
        print(f"Native vs single, median paired elapsed change {delta:+.2%}")


if __name__ == "__main__":
    main(Path(sys.argv[1]))
