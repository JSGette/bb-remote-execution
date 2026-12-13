#!/usr/bin/env bash
# Build isolated test modules. Never modify go.mod or the source module cache.
set -euo pipefail
cd "$(dirname "$0")/../.."
work=$(realpath "$1")
dep=github.com/buildbarn/go-xdr
pin=v0.0.0-20261005144839-a2095890273e
[[ $(go list -m -f '{{.Version}}' "$dep") == "$pin" ]]
go mod download "$dep"
src=$(go list -m -f '{{.Dir}}' "$dep")
# The reference import always resolves to the same unmodified decoder.
mkdir -p "$work/reference/pkg"
cp -R "$src/pkg/runtime" "$work/reference/pkg/"
echo 'module reference.local/xdr' >"$work/reference/go.mod"
for v in base opaque replies both staged; do
    mkdir "$work/$v"
    cp -R "$src/." "$work/$v"
    chmod -R u+w "$work/$v"
    for patch in opaque replies staged; do
        if [[ $v == "$patch" || ( $v == both && $patch != staged ) ]]; then
            (cd "$work/$v" && git apply - < "$OLDPWD/tools/nfsbench/$patch.patch")
        fi
    done
    cp go.mod "$work/$v.mod"
    cp go.sum "$work/$v.sum"
    go mod edit -modfile="$work/$v.mod" -replace="$dep=$work/$v" \
        -require=reference.local/xdr@v0.0.0 -replace="reference.local/xdr=$work/reference"
done
# Keep the oracle's test-only module alias out of the parent module graph.
python3 - "$work" <<'PY'
import json
import sys
from pathlib import Path
src = Path.cwd() / "tools/nfsbench"
name = "differential_test.go"
overlay = {"Replace": {str(src / name): str(src / "testdata" / name)}}
(Path(sys.argv[1]) / "overlay.json").write_text(json.dumps(overlay))
PY
