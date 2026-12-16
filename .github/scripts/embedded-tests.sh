#!/usr/bin/env bash
# Run the tests of what a release embeds, and fail unless each one passed: without
# the files they would skip, or not be compiled at all.
#
#   embedded-tests.sh PUBFILE    the key that signed the update
#
# Run "make stage-web stage-zygote" first.
set -euo pipefail
pub=$(cd "$(dirname "$1")" && pwd)/$(basename "$1")
packages=(./internal/fleetd/webui ./internal/fleetd/builds)
log=$(mktemp)
FLEETD_TEST_RELEASE_KEY=$pub go test -count=1 -v -tags "embed_frontend embed_zygote" \
	-run '^TestEmbedded_' "${packages[@]}" 2>&1 | tee "$log"
count=0
while IFS= read -r name; do
	count=$((count + 1))
	grep -q -- "^--- PASS: $name " "$log" || { echo "::error::$name did not pass"; exit 1; }
done < <(sed -n 's/^func \(TestEmbedded_[A-Za-z0-9_]*\)(.*/\1/p' internal/fleetd/webui/*_test.go internal/fleetd/builds/*_test.go)
if grep -q -- '--- SKIP' "$log"; then echo "::error::a test was skipped"; exit 1; fi
[ "$count" -ge 2 ] || { echo "::error::found only $count tests"; exit 1; }
echo "all $count tests of embedded files passed"
