#!/usr/bin/env bash
# End-to-end Linux x86-64 benchmark. Use a disposable, single-user host.
set -euo pipefail
here=$(dirname "$(realpath "$0")")
cd "$here/../.."
work=$(mktemp -d)
echo "Benchmark workspace: $work"
export GOMAXPROCS=4 BAZEL="$work/bazel" BAZEL_ROOT="$work/root"
export RULES_CC="$work/rules_cc" RULES_PYTHON="$work/rules_python"
fetch() {
    curl -fsSL --retry 3 "$1" -o "$2"
    echo "$3  $2" | sha256sum --check
}
archive() {
    fetch "https://codeload.github.com/$1/tar.gz/$2" "$work/$3.tar.gz" "$4"
    mkdir "$work/$3"
    tar -xzf "$work/$3.tar.gz" --strip-components=1 -C "$work/$3"
}
fetch https://releases.bazel.build/8.4.2/release/bazel-8.4.2-linux-x86_64 "$BAZEL" \
    4dc8e99dfa802e252dac176d08201fd15c542ae78c448c8a89974b6f387c282c
chmod +x "$BAZEL"
archive google/googletest e2239ee6043f73722e7aa812a459f54a28552929 gtest \
    2765fbfaa978e90d1c8477bc2f2b9705be65b1b562bb215dbfaa76567d508fe1
archive bazelbuild/rules_cc refs/tags/0.1.1 rules_cc \
    712d77868b3152dd618c4d64faaddefcc5965f90f5de6e6dd1d5ddcd0be82d42
archive bazelbuild/rules_python refs/tags/0.40.0 rules_python \
    690e0141724abb568267e003c7b6d9a54925df40c275a870a4d934161dc9dd53

mkdir "$work/bin"
go build -o "$work/bin/" ./cmd/bb_worker ./cmd/bb_scheduler ./cmd/bb_runner
storage="$work/bb-storage"
cp -R "$(go list -m -f '{{.Dir}}' github.com/buildbarn/bb-storage)" "$storage"
chmod -R u+w "$storage"
# The pinned Go ByteStream bindings require a concrete *grpc.Server.
# Bazel uses regenerated bindings. Keep the Go-only workaround local.
python3 - "$storage/cmd/bb_storage/main.go" "$work" <<'PY'
import json
from pathlib import Path
import sys
src, root = map(Path, sys.argv[1:])
overlay = root / "storage.go"
text = src.read_text()
needle = "bytestream.RegisterByteStreamServer(\n" + "\t" * 6 + "s,"
if text.count(needle) != 1:
    raise SystemExit("Recheck ByteStream registration in pinned bb-storage")
overlay.write_text(text.replace(needle, needle[:-2] + "s.(*grpc.Server),"))
(root / "overlay.json").write_text(json.dumps({"Replace": {str(src): str(overlay)}}))
PY
(cd "$storage" && go build -overlay="$work/overlay.json" -o "$work/bin/bb_storage" ./cmd/bb_storage)
"$here/run.sh" "$work/bin" "$work/gtest" "$work/results" "${1:-3}"
