#!/usr/bin/env bash
# End-to-end Linux x86-64 benchmark. Use a disposable, single-user host.
# Usage: benchmark.sh [ROUNDS] [gtest|abseil] [--isolated]
set -euo pipefail
rounds=${1:-3}
workload=${2:-gtest}
if (( $# > 3 )) || [[ $# == 3 && $3 != --isolated ]] || [[ ! $rounds =~ ^[1-9][0-9]*$ || ! $workload =~ ^(gtest|abseil)$ ]]; then
    echo "Usage: $0 [ROUNDS] [gtest|abseil] [--isolated]" >&2
    exit 2
fi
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
if [[ $workload == abseil ]]; then
    # Abseil LTS 20240116.2. The two distdir files match its WORKSPACE hashes.
    archive abseil/abseil-cpp d7aaad83b488fd62bd51c81ecf16cd938532cc0a abseil \
        3a1f642ea21f45b220a01708d06b46042a3b750f31772b52371d6268f02d5bbc
    export DISTDIR="$work/dist" PLATFORMS="$work/platforms"
    mkdir "$DISTDIR" "$PLATFORMS"
    fetch https://codeload.github.com/google/googletest/tar.gz/refs/tags/v1.14.0 \
        "$DISTDIR/v1.14.0.tar.gz" 8ad598c73ad796e0d8280b082cebd82a630d73e73cd3c70057938a6501bba5d7
    mirror=https://mirror.bazel.build/github.com/bazelbuild
    fetch "$mirror/bazel-skylib/releases/download/1.5.0/bazel-skylib-1.5.0.tar.gz" \
        "$DISTDIR/bazel-skylib-1.5.0.tar.gz" cd55a062e763b9349921f0f5db8c3933288dc8ba4f76dd9416aac68acee3cb94
    # Bazel 8 needs @platforms//host:constraints.bzl, missing in 0.0.8.
    fetch "$mirror/platforms/releases/download/0.0.11/platforms-0.0.11.tar.gz" \
        "$work/platforms.tar.gz" 29742e87275809b5e598dc2f04d86960cc7a55b3067d97221c9abbc9926bff0f
    tar -xzf "$work/platforms.tar.gz" -C "$PLATFORMS"
else
    archive google/googletest e2239ee6043f73722e7aa812a459f54a28552929 gtest \
        2765fbfaa978e90d1c8477bc2f2b9705be65b1b562bb215dbfaa76567d508fe1
fi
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
"$here/run.sh" "$work/bin" "$work/$workload" "$work/results" "$rounds" "$workload" "${@:3}"
