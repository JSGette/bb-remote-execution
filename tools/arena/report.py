"""Reconcile Bazel's concatenated SpawnExec records with Buildbarn attempts."""

import csv
import json
import re
import sys
from collections import Counter
from datetime import datetime
from pathlib import Path
from statistics import median


def spawns(path):
    decoder = json.JSONDecoder()
    data = path.read_text().strip()
    while data:
        action, end = decoder.raw_decode(data)
        yield action
        data = data[end:].lstrip()


def check(ok, message):
    if not ok:
        raise ValueError(message)


def read_run(run, mode):
    actions = list(spawns(run / "actions.json"))
    check(
        Counter(a["mnemonic"] for a in actions)
        == {"CppCompile": 27, "CppLink": 6, "TestRunner": 3},
        f"{run}: unexpected action mix",
    )
    check(
        all(a["runner"] == "remote" and not a["cacheHit"] and a["exitCode"] == 0 for a in actions),
        f"{run}: local, cached or failed spawn",
    )
    digests = Counter(a["digest"]["hash"] for a in actions)
    # Test XML and logs contain timestamps.
    artifacts = {
        o["path"]: o["digest"]["hash"]
        for a in actions
        if a["mnemonic"] != "TestRunner"
        for o in a["actualOutputs"]
    }
    check(len(artifacts) == 60, f"{run}: missing output")
    worker = (run / "worker.log").read_text()
    attempts = Counter(re.findall(r" Action: .*?/action/([0-9a-f]{64})-", worker))
    check(attempts.keys() == digests.keys() and attempts >= digests, f"{run}: action mismatch")
    records = re.findall(r"Sector arena action=(\w+) bank=(\d) sectors=(\d+) drained=(\w+)", worker)
    if mode == "arena":
        check(Counter(r[0] for r in records) == attempts, f"{run}: missing bank record")
        check(
            {r[1] for r in records} == {"0", "1"} and all(int(r[2]) for r in records),
            f"{run}: inactive bank or empty allocation",
        )
    else:
        check(not records, f"{run}: expected stock worker")
    log = (run / "bazel.log").read_text()
    check("3 tests pass" in log, f"{run}: tests did not pass")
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

        return round(sum((stamp(m, end) - stamp(m, start)).total_seconds() for m in metadata), 3)

    usage = [
        u
        for m in metadata
        for u in m["auxiliaryMetadata"]
        if u["@type"].endswith("FilePoolResourceUsage")
    ]
    check(len(usage) == attempts.total(), f"{run}: missing file pool statistics")
    row = {
        "run": run.name,
        "elapsed_s": elapsed,
        "attempts": attempts.total(),
        "worker_sum_s": seconds("workerStart", "workerCompleted"),
        "execution_sum_s": seconds("executionStart", "executionCompleted"),
        "upload_sum_s": seconds("outputUploadStart", "outputUploadCompleted"),
        "files": sum(int(u.get("filesCreated", 0)) for u in usage),
        "written_bytes": sum(int(u.get("writesSizeBytes", 0)) for u in usage),
        "bank_0": sum(r[1] == "0" for r in records),
        "bank_1": sum(r[1] == "1" for r in records),
        "sectors": sum(int(r[2]) for r in records),
        "deferred": sum(r[3] == "false" for r in records),
    }
    print(
        f"{run.name}: {elapsed:.3f}s, {attempts.total()} attempts, "
        f"{row['deferred']} deferred drains"
    )
    return row, (digests, artifacts)


def main(root):
    times = {"stock": [], "arena": []}
    reference = None
    rows = []
    for d in sorted(root.glob("*-stock")):
        for mode, samples in times.items():
            run = d.with_name(d.name.removesuffix("stock") + mode)
            row, actual = read_run(run, mode)
            rows.append(row)
            if reference is None:
                reference = actual
            check(actual == reference, f"{run}: action or output digest changed")
            samples.append(row["elapsed_s"])
    check(rows, "No benchmark runs found")
    with (root / "summary.csv").open("w", newline="") as out:
        writer = csv.DictWriter(out, fieldnames=rows[0].keys(), lineterminator="\n")
        writer.writeheader()
        writer.writerows(rows)
    stock, arena = times.values()
    print(f"Matched {len(reference[0])} actions and {len(reference[1])} compile/link outputs.")
    delta = median(a / s - 1 for a, s in zip(arena, stock))
    print(
        f"Median stock {median(stock):.3f}s, arena {median(arena):.3f}s, "
        f"median paired elapsed change {delta:+.2%}"
    )


if __name__ == "__main__":
    main(Path(sys.argv[1]))
