#!/usr/bin/env bash
# Usage: tools/nfsbench/run.sh [ROUNDS] [RPC_ITERATIONS] [main|staged]
set -euo pipefail
cd "$(dirname "$0")"
rounds=${1:-8}
iterations=${2:-2048}
suite=${3:-main}
case "$suite" in
    main) variants=(base opaque replies both) ;;
    staged) variants=(base opaque staged) ;;
    *) exit 2 ;;
esac
[[ $rounds =~ ^[1-9][0-9]*$ && $iterations =~ ^[1-9][0-9]*$ ]] || exit 2
((iterations % 1024 == 0)) || { echo 'Use a multiple of 1024 for complete per-slot traces.' >&2; exit 2; }
export GOMAXPROCS=4
work=$(mktemp -d)
echo "Results $work"
go version >"$work/environment.txt"
git rev-parse HEAD >>"$work/environment.txt"
./prepare.sh "$work"
for v in "${variants[@]}"; do
    go test -mod=readonly -modfile="$work/$v.mod" -overlay="$work/overlay.json" -c -o "$work/$v.test" .
    "$work/$v.test" -test.count=1 >"$work/$v.tests.log"
done

# Balanced first-order crossover. Repeat a complete block every four rounds.
printf 'round,seed,position,variant,benchmark,iterations,ns_op,bytes_op,allocs_op\n' >"$work/raw.csv"
for ((r=1; r<=rounds; r++)); do
    if [[ $suite == staged ]]; then
        # All six permutations in a complete block.
        case $((r%6)) in
            1) order=(base opaque staged) ;;
            2) order=(opaque staged base) ;;
            3) order=(staged base opaque) ;;
            4) order=(staged opaque base) ;;
            5) order=(opaque base staged) ;;
            0) order=(base staged opaque) ;;
        esac
    else
        case $((r%4)) in
            1) order=(base opaque both replies) ;;
            2) order=(opaque replies base both) ;;
            3) order=(replies both opaque base) ;;
            0) order=(both base replies opaque) ;;
        esac
    fi
    export NFS_SEED=$((431000+r))
    for i in "${!order[@]}"; do
        v=${order[$i]}
        log="$work/$r-$v.log"
        echo "Round $r/$rounds seed $NFS_SEED $v"
        "$work/$v.test" -test.run='^$' -test.bench='^BenchmarkRPC$' -test.benchmem \
            -test.benchtime="${iterations}x" >"$log"
        "$work/$v.test" -test.run='^$' -test.bench='^BenchmarkOpaque$' -test.benchmem \
            -test.benchtime=512x >>"$log"
        awk -v prefix="$r,$NFS_SEED,$((i+1)),$v" '/^Benchmark/ {
            sub(/^Benchmark/,"",$1); sub(/-4$/,"",$1)
            print prefix "," $1 "," $2 "," $3 "," $5 "," $7
        }' "$log" >>"$work/raw.csv"
    done
done
python3 summary.py "$work/raw.csv" "$rounds" "$suite"
