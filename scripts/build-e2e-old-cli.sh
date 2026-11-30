#!/usr/bin/env bash
set -euo pipefail

output=${1:?Usage: build-e2e-old-cli.sh OUTPUT [E2E_HOME_VOLUME]}
volume=${2:-agentbox-e2e-homes-v1}
if [[ ! $volume =~ ^agentbox-e2e-homes-[a-zA-Z0-9_-]+$ ]]; then
  echo "Expected an isolated E2E HOME volume name" >&2
  exit 1
fi
if [[ $output != /* ]]; then
  output="$PWD/$output"
fi
src=$(mktemp -d)
trap 'rm -rf -- "$src"' EXIT

# Last pre-261102 CLI used by the original legacy state migration test.
git archive 409bb35bd39463fcb175da1e5296d6ffc8bd676d | tar -x -C "$src"
# This revision predates the build tag. Give it the same isolated volume.
python3 - "$src/internal/homes/homes.go" "$volume" <<'PY'
import pathlib
import sys

path = pathlib.Path(sys.argv[1])
source = path.read_text()
old = 'VolumeName = "agentbox-homes-v1"'
assert source.count(old) == 1, "legacy HOME volume constant not found"
path.write_text(source.replace(old, f'VolumeName = "{sys.argv[2]}"'))
PY

cd "$src"
go build -tags agentbox_e2e_volume -o "$output" ./cmd/agentbox
