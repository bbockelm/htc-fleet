#!/usr/bin/env bash
# Install both packages in fresh containers, run the programs, and remove them.
# With a second directory, also upgrade to them from the packages there.
#
#   package-tests.sh DIR [PREVIOUS]
#     DIR        the directory with the .rpm and .deb files
#     PREVIOUS   one with those of an earlier release (previous-packages.sh)
#
# INSTALLERS names the Mac package, the MSI and the setup program that
# htc-fleetd must hold and serve, as NAME=SHA256 separated by spaces; it must
# hold nothing else there.
#
# It tests the packages for this machine's architecture.
set -euo pipefail
dir=$(cd "$1" && pwd)
previous=
if [ $# -gt 1 ]; then previous=$(cd "$2" && pwd); fi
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
test "$(stat -c "%U %G %a" /etc/htc-fleetd/htc-fleetd.json)" = "root htc-fleetd 640"
test "$(stat -c "%U %G %a" /etc/htc-fleetd/pool)" = "root htc-fleetd 750"
test -d /etc/htc-fleetd/config.d
# The JSON sample of earlier releases is there, and is not read. The check
# fails at the example repository.
htc-fleetd check > /tmp/check.out 2>&1 || true
grep -q "htc-fleetd.json is the sample that a package installed, unchanged, and is not read" /tmp/check.out
for f in /usr/share/htc-fleet/zygote/htc-zygote-linux-amd64 /usr/share/htc-fleet/zygote/htc-zygote-linux-arm64 \
	/usr/share/htc-fleet/zygote/update.json /usr/share/htc-fleet/keys/ci.pub /usr/share/htc-fleet/keys/offline.pub \
	/usr/share/htc-zygote/release-keys; do
	test -s "$f"
	test "$(stat -c "%U %a" "$f")" = "root 644"
done
test "$(stat -c "%U %a" /usr/share/htc-fleet/zygote/packages)" = "root 755"
# The Mac package, the MSI and the setup program that INSTALLERS names, and
# that htc-fleetd serves, and nothing else.
n=0
for want in ${INSTALLERS:-}; do
	n=$((n + 1))
	f=/usr/share/htc-fleet/zygote/packages/${want%%=*}
	test "$(stat -c "%U %a" "$f")" = "root 644"
	test "$(sha256sum < "$f" | cut -d " " -f 1)" = "${want#*=}"
	grep -qxE "(Mac package|MSI|setup program) ${want%%=*}  ${want#*=}" /tmp/check.out
done
test "$(ls /usr/share/htc-fleet/zygote/packages | wc -l)" = "$n"
test "$(grep -cE "^(Mac package|MSI|setup program) " /tmp/check.out || true)" = "$n"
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

# Upgrade from the earlier release, with an administrator's change to its JSON
# file, which is kept and read; removing keeps it too.
# shellcheck disable=SC2016
edit='
same() { test "$(sha256sum < "$1")" = "$(sha256sum < "$2")"; }
sed -i "s|\"listen\": \"127.0.0.1:8080\"|\"listen\": \"127.0.0.1:8081\"|" /etc/htc-fleetd/htc-fleetd.json
grep -q 127.0.0.1:8081 /etc/htc-fleetd/htc-fleetd.json
cp /etc/htc-fleetd/htc-fleetd.json /tmp/edited.json
'
# shellcheck disable=SC2016
upgraded='
set -eu
same /tmp/edited.json /etc/htc-fleetd/htc-fleetd.json
test -s /etc/htc-fleetd/htc-fleetd.conf
if ls /etc/htc-fleetd | grep -E "\.(rpmnew|rpmsave|dpkg-[a-z]+)$"; then exit 1; fi
htc-fleetd check > /tmp/check.out 2>&1 || true
grep -q "htc-fleetd.json is in the JSON form" /tmp/check.out
'

for image in debian:trixie-slim ubuntu:24.04; do
	echo "== $image"
	docker run --rm --platform "linux/$deb" -e ARCH="$deb" -e INSTALLERS="${INSTALLERS:-}" -v "$dir:/packages:ro" "docker.io/library/$image" sh -euc "
		export DEBIAN_FRONTEND=noninteractive
		apt-get update -qq
		apt-get install -y -qq /packages/htc-fleetd_*_$deb.deb /packages/htc-zygote_*_$deb.deb > /dev/null
		$check
		apt-get install -y -qq --reinstall /packages/htc-fleetd_*_$deb.deb /packages/htc-zygote_*_$deb.deb > /dev/null
		apt-get purge -y -qq htc-fleetd htc-zygote > /dev/null
		$gone"
	[ -n "$previous" ] || continue
	echo "== $image, upgrade"
	docker run --rm --platform "linux/$deb" -e ARCH="$deb" -v "$dir:/packages:ro" -v "$previous:/previous:ro" \
		"docker.io/library/$image" sh -euc "
		export DEBIAN_FRONTEND=noninteractive
		apt-get update -qq
		apt-get install -y -qq /previous/htc-fleetd_*_$deb.deb /previous/htc-zygote_*_$deb.deb > /dev/null
		$edit
		# A build that is not a release has a lower version.
		apt-get install -y -qq --allow-downgrades /packages/htc-fleetd_*_$deb.deb /packages/htc-zygote_*_$deb.deb > /dev/null
		$upgraded
		apt-get remove -y -qq htc-fleetd htc-zygote > /dev/null
		same /tmp/edited.json /etc/htc-fleetd/htc-fleetd.json
		apt-get purge -y -qq htc-fleetd htc-zygote > /dev/null
		test ! -e /etc/htc-fleetd/htc-fleetd.json"
done
# dnf leaves a mirror that sends under 100 kB/s for 15 s, and takes the fastest.
dnfconf="printf '%s\\n' fastestmirror=True minrate=100k timeout=15 >> /etc/dnf/dnf.conf"
for image in rockylinux/rockylinux:9 fedora:latest; do
	echo "== $image"
	docker run --rm --platform "linux/$deb" -e ARCH="$deb" -e INSTALLERS="${INSTALLERS:-}" -v "$dir:/packages:ro" "docker.io/$image" sh -euc "
		$dnfconf
		dnf install -y -q /packages/htc-fleetd-*.$rpm.rpm /packages/htc-zygote-*.$rpm.rpm > /dev/null
		$check
		dnf reinstall -y -q /packages/htc-fleetd-*.$rpm.rpm /packages/htc-zygote-*.$rpm.rpm > /dev/null
		dnf remove -y -q htc-fleetd htc-zygote > /dev/null
		$gone"
	[ -n "$previous" ] || continue
	echo "== $image, upgrade"
	docker run --rm --platform "linux/$deb" -e ARCH="$deb" -v "$dir:/packages:ro" -v "$previous:/previous:ro" \
		"docker.io/$image" sh -euc "
		$dnfconf
		dnf install -y -q /previous/htc-fleetd-*.$rpm.rpm /previous/htc-zygote-*.$rpm.rpm > /dev/null
		$edit
		# A build that is not a release has a lower version. Fedora's rpm
		# refuses unsigned packages, which dnf installs with a warning.
		rpm -U --oldpackage --nosignature --quiet /packages/htc-fleetd-*.$rpm.rpm /packages/htc-zygote-*.$rpm.rpm
		$upgraded
		dnf remove -y -q htc-fleetd htc-zygote > /dev/null
		same /tmp/edited.json /etc/htc-fleetd/htc-fleetd.json.rpmsave"
done
echo "the packages install, upgrade and leave cleanly"
