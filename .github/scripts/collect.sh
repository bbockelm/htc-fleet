#!/usr/bin/env bash
# Gather what a GitHub Release carries. VERSION is the tag.
#
#   collect.sh OUTDIR
set -euo pipefail
out=$1
mkdir -p "$out"
for dir in dist/single/*/; do
	platform=$(basename "$dir")
	name=htc-fleetd-$VERSION-$platform
	stage=$(mktemp -d)/$name
	mkdir -p "$stage"
	cp "$dir/htc-fleetd" LICENSE packaging/htc-fleetd.service packaging/htc-fleetd.conf "$stage/"
	tar -C "$(dirname "$stage")" --owner=0 --group=0 --numeric-owner -czf "$out/$name.tar.gz" "$name"
done
cp dist/packages/*.rpm dist/packages/*.deb "$out/"
for name in chtc-spark chtc-spark-vpn chtc-wsl chtc-wsl-vpn chtc-mac; do
	cp "signed/$name.json" "$out/$name-$VERSION.json"
done
(cd "$out" && sha256sum -- * > "$RUNNER_TEMP/SHA256SUMS" && mv "$RUNNER_TEMP/SHA256SUMS" .)
ls -l "$out"
