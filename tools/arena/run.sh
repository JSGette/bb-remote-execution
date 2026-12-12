#!/usr/bin/env bash
# Usage: run.sh BIN_DIR PROJECT RESULTS [ROUNDS] [gtest|abseil] [--isolated]
set -euo pipefail
here=$(dirname "$(realpath "$0")")
bin=$(realpath "$1")
project=$(realpath "$2")
mkdir -m 700 "$3"
results=$(realpath "$3")
rounds=${4:-3}
workload=${5:-gtest}
[[ $rounds =~ ^[1-9][0-9]*$ ]] || { echo "Expected a positive round count" >&2; exit 2; }
printf '%s\n' "$rounds" >"$results/rounds"
isolation=()
if [[ ${6:-} == --isolated ]]; then
    isolation=(--isolated)
    [[ -x /usr/bin/bwrap ]] || { echo "Missing /usr/bin/bwrap" >&2; exit 2; }
    printf '%s\n' stock single native >"$results/modes"
elif (( $# > 5 )); then
    echo "Expected --isolated" >&2
    exit 2
fi
export GOMAXPROCS=4
cd "$project"
bazel=("${BAZEL:-bazel}" --host_jvm_args=-XX:ActiveProcessorCount=4 --nohome_rc --noworkspace_rc)
if [[ -n ${BAZEL_ROOT:-} ]]; then bazel+=("--output_user_root=$BAZEL_ROOT"); fi
flags=(--override_repository="rules_cc=$RULES_CC" --override_repository="rules_python=$RULES_PYTHON"
    --enable_workspace --noenable_bzlmod --jobs=2)
if [[ -n ${DISTDIR:-} ]]; then flags+=("--distdir=$DISTDIR"); fi
case "$workload" in
    gtest)
        targets=(//:gtest_samples //:sample9_unittest //:sample10_unittest)
        ;;
    abseil)
        flags+=(--override_repository="platforms=$PLATFORMS")
        targets=(//absl/strings:str_cat_test //absl/time:time_test
            //absl/container:flat_hash_map_test //absl/status:status_test)
        ;;
    *) echo "Unknown workload: $workload" >&2; exit 2 ;;
esac
printf '%s\n' "$workload" >"$results/workload"
# Resolve repositories before starting the first measured build.
"${bazel[@]}" build "${flags[@]}" --nobuild "${targets[@]}" >"$results/prepare.log" 2>&1
pid=
stop() {
    if [[ -n $pid ]]; then
        kill -TERM "$pid" 2>/dev/null || true
        wait "$pid" || true
        pid=
    fi
}
trap stop EXIT
trap 'exit 1' INT TERM
start() {
    local run=$1 mode=$2
    mkdir -p "$run/build"
    python3 "$here/config.py" "$run" "$mode" "${isolation[@]}"
    unshare --user --map-root-user --mount bash "$here/services.sh" "$bin" "$run" "${isolation[@]}" &
    pid=$!
    for ((j=0;j<200;j++)); do
        [[ -S $run/runner.sock ]] && break
        sleep .05
    done
    [[ -S $run/runner.sock ]]
    # Workers retry initial readiness checks with up to 5s jitter.
    sleep 6
    kill -0 "$pid"
}
remote=(--remote_executor=grpc://127.0.0.1:18980 --remote_instance_name=bench
    --remote_default_exec_properties=OSFamily=linux --spawn_strategy=remote
    --noremote_local_fallback --noremote_accept_cached --remote_download_outputs=all)
if (( ${#isolation[@]} )); then
    # A separate workspace, services and CAS keep these actions out of the timings.
    cp -R "$here/probe" "$results/probe"
    cd "$results/probe"
    for mode in stock single native; do
        run=$results/probes/$mode
        "${bazel[@]}" clean >"$results/probe-$mode-clean.log" 2>&1
        start "$run" "$mode"
        timeout 120 "${bazel[@]}" build "${flags[@]}" "${remote[@]}" \
            --action_env="BB_PRIVATE_PATH=$run/build" --execution_log_json_file="$run/actions.json" \
            //:check >"$run/bazel.log" 2>&1
        stop
        python3 -B "$here/verify_probe.py" "$run" "$mode"
    done
    cd "$project"
fi
for ((i=1;i<=rounds;i++)); do
    modes=(stock arena)
    if (( ${#isolation[@]} )); then
        case $((i % 3)) in
            1) modes=(native stock single) ;;
            2) modes=(single native stock) ;;
            0) modes=(stock single native) ;;
        esac
    elif (( i % 2 == 0 )); then modes=(arena stock); fi
    for mode in "${modes[@]}"; do
        run=$results/$i-$mode
        "${bazel[@]}" clean >"$results/$i-$mode-clean.log" 2>&1
        start "$run" "$mode"
        timeout 600 "${bazel[@]}" test "${flags[@]}" "${remote[@]}" \
            --strategy=TestRunner=remote --nocache_test_results \
            --execution_log_json_file="$run/actions.json" --test_output=errors "${targets[@]}" \
            >"$run/bazel.log" 2>&1
        stop
        printf '%s ' "$run"
        grep 'Elapsed time' "$run/bazel.log"
    done
done
python3 "$here/report.py" "$results"
