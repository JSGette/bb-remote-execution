#!/usr/bin/env bash
# Run only trusted builds. This mount namespace does not sandbox actions.
set -euo pipefail
bin=$1
run=$2
pids=()
stop() {
    # The worker must still be able to synchronize with the scheduler.
    if [[ -n ${pids[2]:-} ]]; then
        kill "${pids[2]}" 2>/dev/null || true
        for ((i=0;i<100;i++)); do
            kill -0 "${pids[2]}" 2>/dev/null || break
            sleep .05
        done
    fi
    kill "${pids[@]}" 2>/dev/null || true
    sleep .2
    kill -KILL "${pids[@]}" 2>/dev/null || true
    wait || true
}
trap stop EXIT
trap 'exit 1' INT TERM
for service in storage scheduler worker runner; do
    command=("$bin/bb_$service" "$run/$service.json")
    if [[ $service == runner && ${3:-} == --isolated ]]; then
        command=(python3 "$(dirname "$0")/reap.py" "${command[@]}")
    fi
    "${command[@]}" >"$run/$service.log" 2>&1 &
    pids+=("$!")
    if [[ $service == worker && ! -d $run/inputs ]]; then
        for ((i=0;i<200;i++)); do
            mountpoint -q "$run/build" && break
            sleep .05
        done
        mountpoint -q "$run/build"
    fi
done
wait -n
