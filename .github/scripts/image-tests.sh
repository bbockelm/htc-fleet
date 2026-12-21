#!/usr/bin/env bash
# Check that an image of htc-fleetd holds the builds, update and packages of
# htc-zygote that bin/zygote and bin/update.json have, unchanged and readable
# by the service's user.
#
#   image-tests.sh IMAGE
set -euo pipefail
image=$1
want=$(mktemp)
got=$(mktemp)
(cd bin/zygote && sha256sum htc-zygote-linux-* packages/*) > "$want"
(cd bin && sha256sum update.json) >> "$want"
sort -k2 -o "$want" "$want"
[ "$(grep -c ' packages/htc-zygote' "$want")" = 4 ] || { echo "::error::bin/zygote/packages does not hold four packages of htc-zygote"; exit 1; }
# shellcheck disable=SC2016 # expanded in the container
docker run --rm --entrypoint /bin/sh "$image" -euc '
	cd /usr/share/htc-fleet/zygote
	for f in htc-zygote-linux-* packages/* update.json; do
		test -r "$f" || { echo "$f cannot be read by $(id -un)" >&2; exit 1; }
	done
	sha256sum htc-zygote-linux-* packages/* update.json' | sort -k2 > "$got"
if ! diff -u "$want" "$got"; then
	echo "::error::the image's /usr/share/htc-fleet/zygote differs from bin/zygote"
	exit 1
fi
echo "the image holds the builds, update and $(grep -c ' packages/' "$got") packages"
