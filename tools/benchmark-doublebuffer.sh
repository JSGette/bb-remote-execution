#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "$0")/.."
package=./pkg/builder/doublebuffer
count=${COUNT:-1}
benchtime=${BENCHTIME:-20x}
bench='^Benchmark(Workspace|VerifiedFill)$'
slots=4
files=1024
if [[ ${BB_GO:-0} == 1 ]]; then
    bench='^BenchmarkGoBuild$'
    slots=1
    files=128
    benchtime=${BENCHTIME:-5x}
elif [[ ${BB_LOAD:-0} == 1 ]]; then
    bench='^BenchmarkLoad$'
fi
bench=${BENCH:-$bench}
results=$(mktemp -d "${TMPDIR:-/tmp}/bb-doublebuffer.XXXXXXXX")
echo "Results in $results/results.txt"
{
    git rev-parse HEAD
    go version
    go env GOOS GOARCH
    if [[ $(uname -s) == Darwin ]]; then
        sw_vers
    fi
    echo "COUNT=$count BENCHTIME=$benchtime BENCH=$bench"
    echo "BB_GO=${BB_GO:-0} BB_LOAD=${BB_LOAD:-0} BB_FILES=${BB_FILES:-$files} BB_SLOTS=${BB_SLOTS:-$slots}"
    echo "GOMAXPROCS=${GOMAXPROCS:-auto}"
    echo "BB_TEMPLATES=${BB_TEMPLATES:-0}"
    echo "BB_COLD=${BB_COLD:-0} BB_READ_PERCENT=${BB_READ_PERCENT:-5} BB_LATENCY=${BB_LATENCY:-0s}"
    go test -race -count=1 -timeout=5m "$package"
    go test -run='^$' -bench="$bench" -benchmem \
        -count="$count" -benchtime="$benchtime" -timeout=30m "$package"
} 2>&1 | tee "$results/results.txt"
