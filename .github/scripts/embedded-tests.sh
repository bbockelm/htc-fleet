#!/usr/bin/env bash
# Run the tests of what a release embeds, and fail unless each one passed: without
# the files they would skip, or not be compiled at all.
#
#   embedded-tests.sh PUBFILE    the key that signed the update
#
# Run "make stage-web stage-zygote stage-packages" first. The image's
# /usr/share/htc-fleet/zygote, from bin/zygote and bin/update.json, is tested
# too. INSTALLERS names the Mac package, the MSI and the setup program that
# must be inside, as NAME=SHA256 separated by spaces; nothing else may be. The program in
# dist/single for this machine, if there is one, must serve them.
set -euo pipefail
pub=$(cat "$1")
installers=${INSTALLERS:-}
zygote=$(mktemp -d)
cp -R bin/zygote/. bin/update.json "$zygote/"
packages=(./internal/fleetd/webui ./internal/fleetd/builds)
log=$(mktemp)
FLEETD_TEST_RELEASE_KEY=$pub FLEETD_TEST_ZYGOTE_DIR=$zygote FLEETD_TEST_INSTALLERS=${installers:-none} \
	go test -count=1 -v -tags "embed_frontend embed_zygote" -run '^TestEmbedded_' "${packages[@]}" 2>&1 | tee "$log"
count=0
while IFS= read -r name; do
	count=$((count + 1))
	grep -q -- "^--- PASS: $name " "$log" || { echo "::error::$name did not pass"; exit 1; }
done < <(sed -n 's/^func \(TestEmbedded_[A-Za-z0-9_]*\)(.*/\1/p' internal/fleetd/webui/*_test.go internal/fleetd/builds/*_test.go)
if grep -q -- '--- SKIP' "$log"; then echo "::error::a test was skipped"; exit 1; fi
[ "$count" -ge 3 ] || { echo "::error::found only $count tests"; exit 1; }
echo "all $count tests of embedded files passed"

# The program says which it serves, and their SHA-256 as it was built with
# them.
program=dist/single/$(go env GOOS)-$(go env GOARCH)/htc-fleetd
if [ -x "$program" ]; then
	check=$(mktemp) conf=$(mktemp)
	# The sample, with this release key and a directory of its own. The check
	# fails at the example repository.
	{ cat packaging/htc-fleetd.conf; echo "FLEET_RELEASE_KEYS = $(cd "$(dirname "$1")" && pwd)/$(basename "$1")"
		echo "FLEETD_DATA_DIR = $(mktemp -d)"; } > "$conf"
	"$program" check -config "$conf" > "$check" 2>&1 || true
	n=0
	for want in $installers; do
		n=$((n + 1))
		grep -qxE "(Mac package|MSI|setup program) ${want%%=*}  ${want#*=}" "$check" ||
			{ cat "$check"; echo "::error::$program does not serve ${want%%=*} with SHA-256 ${want#*=}"; exit 1; }
	done
	got=$(grep -cE '^(Mac package|MSI|setup program) ' "$check" || true)
	[ "$got" = "$n" ] || { cat "$check"; echo "::error::$program names $got Mac packages, MSIs and setup programs, not $n"; exit 1; }
	echo "$program serves the $n files that INSTALLERS names"
fi
