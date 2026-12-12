#!/usr/bin/env bash
# Usage: run.sh BIN_DIR GOOGLETEST RESULTS [PAIRS]
set -euo pipefail
here=$(dirname "$(realpath "$0")")
bin=$(realpath "$1")
project=$(realpath "$2")
mkdir -m 700 "$3"
results=$(realpath "$3")
pairs=${4:-3}
export GOMAXPROCS=4
cd "$project"
bazel=("${BAZEL:-bazel}" --host_jvm_args=-XX:ActiveProcessorCount=4 --nohome_rc --noworkspace_rc)
if [[ -n ${BAZEL_ROOT:-} ]]; then bazel+=("--output_user_root=$BAZEL_ROOT"); fi
flags=(--override_repository="rules_cc=$RULES_CC" --override_repository="rules_python=$RULES_PYTHON"
    --enable_workspace --noenable_bzlmod --jobs=2)
if [[ -n ${DISTDIR:-} ]]; then flags+=("--distdir=$DISTDIR"); fi
targets=(//:gtest_samples //:sample9_unittest //:sample10_unittest)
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
for ((i=1;i<=pairs;i++)); do
    modes=(stock arena)
    if (( i % 2 == 0 )); then modes=(arena stock); fi
    for mode in "${modes[@]}"; do
        run=$results/$i-$mode
        mkdir -p "$run/build"
        python3 "$here/config.py" "$run" "$mode"
        "${bazel[@]}" clean >"$run/clean.log" 2>&1
        unshare --user --map-root-user --mount bash "$here/services.sh" "$bin" "$run" &
        pid=$!
        for ((j=0;j<200;j++)); do
            [[ -S $run/runner.sock ]] && break
            sleep .05
        done
        [[ -S $run/runner.sock ]]
        # Workers retry initial readiness checks with up to 5s jitter.
        sleep 6
        kill -0 "$pid"
        timeout 180 "${bazel[@]}" test "${flags[@]}" --remote_executor=grpc://127.0.0.1:18980 \
            --remote_instance_name=bench --remote_default_exec_properties=OSFamily=linux \
            --spawn_strategy=remote --strategy=TestRunner=remote --noremote_local_fallback \
            --noremote_accept_cached --nocache_test_results --remote_download_outputs=all \
            --execution_log_json_file="$run/actions.json" --test_output=errors "${targets[@]}" \
            >"$run/bazel.log" 2>&1
        stop
        printf '%s ' "$run"
        grep 'Elapsed time' "$run/bazel.log"
    done
done
python3 "$here/report.py" "$results"
