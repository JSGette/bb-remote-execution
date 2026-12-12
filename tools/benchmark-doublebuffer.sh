#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "$0")/.."
package=./pkg/builder/doublebuffer
count=${COUNT:-1}
benchtime=${BENCHTIME:-20x}
results=$(mktemp -d "${TMPDIR:-/tmp}/bb-doublebuffer.XXXXXXXX")
echo "Results in $results/results.txt"
{
    git rev-parse HEAD
    go version
    go env GOOS GOARCH
    if [[ $(uname -s) == Darwin ]]; then
        sw_vers
    fi
    echo "COUNT=$count BENCHTIME=$benchtime"
    go test -race -count=1 -timeout=5m "$package"
    go test -run='^$' -bench='^BenchmarkWorkspace$' -benchmem \
        -count="$count" -benchtime="$benchtime" -timeout=30m "$package"
} 2>&1 | tee "$results/results.txt"
