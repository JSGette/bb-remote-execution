#!/usr/bin/env bash
# Usage: tools/nfsbench/check.sh [FUZZ_TIME_PER_TARGET]
set -euo pipefail
cd "$(dirname "$0")"
export GOMAXPROCS=4
work=$(mktemp -d)
echo "Test workspace $work"
./prepare.sh "$work"
test_variant() {
    local variant=$1
    shift
    go test -mod=readonly -modfile="$work/$variant.mod" -overlay="$work/overlay.json" "$@" .
}
for v in base opaque replies both staged; do
    echo "Race tests for $v"
    test_variant "$v" -race -count=1
done
for v in base opaque staged; do
    echo "Interrupted decode for $v"
    test_variant "$v" -run='^$' -bench='^BenchmarkInterrupted$' -benchtime=512x -benchmem
done
fuzz_time=${1:-40s}
for pair in both/Opaque staged/Opaque both/ReplyReuse both/Compound; do
    echo "Fuzzing $pair"
    test_variant "${pair%/*}" -run='^$' -fuzz="^Fuzz${pair#*/}$" -fuzztime="$fuzz_time" -parallel=3
done
