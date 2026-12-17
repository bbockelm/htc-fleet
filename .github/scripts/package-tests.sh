#!/usr/bin/env bash
# Install both packages in fresh containers, run the programs, and remove them.
#
#   package-tests.sh DIR    the directory with the .rpm and .deb files
#
# It tests the packages for this machine's architecture.
set -euo pipefail
dir=$(cd "$1" && pwd)
case $(uname -m) in
x86_64) deb=amd64 rpm=x86_64 ;;
aarch64 | arm64) deb=arm64 rpm=aarch64 ;;
*) echo "no packages for $(uname -m)" >&2; exit 1 ;;
esac

# shellcheck disable=SC2016 # expanded in the container
check='
set -eu
htc-fleetd version
htc-zygote version
getent passwd htc-fleetd
test "$(stat -c "%U %G %a" /etc/htc-fleetd/htc-fleetd.conf)" = "root htc-fleetd 640"
test "$(stat -c "%U %G %a" /etc/htc-fleetd/pool)" = "root htc-fleetd 750"
test -d /etc/htc-fleetd/config.d
test ! -e /etc/htc-fleetd/htc-fleetd.json
for f in /usr/share/htc-fleet/zygote/htc-zygote-linux-amd64 /usr/share/htc-fleet/zygote/htc-zygote-linux-arm64 \
	/usr/share/htc-fleet/zygote/update.json /usr/share/htc-fleet/keys/ci.pub /usr/share/htc-fleet/keys/offline.pub \
	/usr/share/htc-zygote/release-keys; do
	test -s "$f"
	test "$(stat -c "%U %a" "$f")" = "root 644"
done
test "$(wc -l < /usr/share/htc-zygote/release-keys)" = 2
test "$(sha256sum < /usr/sbin/htc-zygote)" = "$(sha256sum < "/usr/share/htc-fleet/zygote/htc-zygote-linux-$ARCH")"
systemd-analyze verify /usr/lib/systemd/system/htc-fleetd.service
# Docker is not here, and the unit only wants it.
systemd-analyze verify /usr/lib/systemd/system/htc-zygote.service
'
# shellcheck disable=SC2016
gone='
for f in /usr/sbin/htc-fleetd /usr/sbin/htc-zygote /usr/lib/systemd/system/htc-zygote.service \
	/usr/share/htc-fleet /usr/share/htc-zygote; do
	if test -e "$f"; then echo "$f is still there"; exit 1; fi
done
'

for image in debian:trixie-slim ubuntu:24.04; do
	echo "== $image"
	docker run --rm --platform "linux/$deb" -e ARCH="$deb" -v "$dir:/packages:ro" "docker.io/library/$image" sh -euc "
		export DEBIAN_FRONTEND=noninteractive
		apt-get update -qq
		apt-get install -y -qq /packages/htc-fleetd_*_$deb.deb /packages/htc-zygote_*_$deb.deb > /dev/null
		$check
		apt-get install -y -qq --reinstall /packages/htc-fleetd_*_$deb.deb /packages/htc-zygote_*_$deb.deb > /dev/null
		apt-get purge -y -qq htc-fleetd htc-zygote > /dev/null
		$gone"
done
for image in rockylinux/rockylinux:9 fedora:latest; do
	echo "== $image"
	docker run --rm --platform "linux/$deb" -e ARCH="$deb" -v "$dir:/packages:ro" "docker.io/$image" sh -euc "
		dnf install -y -q /packages/htc-fleetd-*.$rpm.rpm /packages/htc-zygote-*.$rpm.rpm > /dev/null
		$check
		dnf reinstall -y -q /packages/htc-fleetd-*.$rpm.rpm /packages/htc-zygote-*.$rpm.rpm > /dev/null
		dnf remove -y -q htc-fleetd htc-zygote > /dev/null
		$gone"
done
echo "the packages install, upgrade and leave cleanly"
