"""Verify the overlap and backend of the three input isolation actions."""

import json
import re
import sys
from datetime import datetime
from pathlib import Path

from report import check, spawns


def verify(run, mode):
    actions = list(spawns(run / "actions.json"))
    check(
        len(actions) == 3
        and {a["targetLabel"] for a in actions} == {"//:left", "//:right", "//:check"},
        "Missing isolation test",
    )
    check(
        all(a["runner"] == "remote" and not a["cacheHit"] and a["exitCode"] == 0 for a in actions),
        "Probe was local, cached or failed",
    )
    check(
        json.loads((run / "runner.json").read_text())["experimentalLinuxBubblewrap"],
        "Sandbox disabled",
    )
    worker = (run / "worker.log").read_text()
    hashes = {a["digest"]["hash"] for a in actions}
    for prefix, enabled in (
        ("Sector arena", mode == "single"),
        ("Private workspace", mode == "native"),
    ):
        recorded = set(re.findall(prefix + r" action=(\w+)", worker))
        check(recorded == (hashes if enabled else set()), "Probe used unexpected storage")
    windows = []
    for line in worker.splitlines():
        if "ExecuteResponse: " in line:
            m = json.loads(line.split("ExecuteResponse: ", 1)[1])["result"]["executionMetadata"]
            windows.append(
                (
                    datetime.fromisoformat(m["executionStartTimestamp"]),
                    datetime.fromisoformat(m["executionCompletedTimestamp"]),
                    m["worker"],
                )
            )
    check(len(windows) == 3, "Unexpected probe retries")
    left, right, last = sorted(windows)
    overlap = (min(left[1], right[1]) - right[0]).total_seconds()
    check(
        left[2] != right[2] and overlap >= 0.5 and last[0] >= max(left[1], right[1]),
        "Expected overlapping writers followed by a fresh reader",
    )
    print(f"{mode}: input isolation probe passed with {overlap:.3f}s overlap")


if __name__ == "__main__":
    verify(Path(sys.argv[1]), sys.argv[2])
