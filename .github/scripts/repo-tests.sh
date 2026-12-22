#!/usr/bin/env bash
# Start an image of htc-fleetd in demo mode and install htc-zygote from its
# repository with dnf and with apt, which check the repository's signatures;
# then check that both refuse a copy of the repository whose index was
# changed.
#
#   repo-tests.sh IMAGE PUBFILE [signed]
#     PUBFILE   the release key that signed bin/update.json
#     signed    the RPMs are signed by the key that the image's htc-fleetd
#               carries, and dnf must check them; otherwise they are not
#
# The packages are those in bin/zygote/packages, for this machine's
# architecture.
set -euo pipefail
image=$1
pub=$(cd "$(dirname "$2")" && pwd)/$(basename "$2")
gpgcheck=0
if [ "${3:-}" = signed ]; then gpgcheck=1; fi
case $(uname -m) in
x86_64) arch=amd64 rpmarch=x86_64 ;;
aarch64 | arm64) arch=arm64 rpmarch=aarch64 ;;
*) echo "no packages for $(uname -m)" >&2; exit 1 ;;
esac
deb=$(cd bin/zygote/packages && echo htc-zygote_*_"$arch".deb)
version=${deb#htc-zygote_}
version=${version%_"$arch".deb}
[ -f "bin/zygote/packages/htc-zygote-$version.$rpmarch.rpm" ] || { echo "::error::no RPM of $version"; exit 1; }

net=repo-tests-$$
docker network create "$net" > /dev/null
cleanup() {
	status=$?
	if [ "$status" != 0 ]; then
		echo "::group::htc-fleetd's log"
		docker logs "fleetd-$$" 2>&1 || true
		echo "::endgroup::"
	fi
	docker rm -f "fleetd-$$" > /dev/null 2>&1 || true
	docker network rm "$net" > /dev/null 2>&1 || true
}
trap cleanup EXIT
url=http://fleetd:8380
docker run -d --name "fleetd-$$" --network "$net" --network-alias fleetd -v "$pub:/release-key.pub:ro" "$image" \
	demo -dir /tmp/demo -listen 0.0.0.0:8380 -public-url "$url" -machines 0 -release-key /release-key.pub -log-level info > /dev/null

# What every client does first: wait for the service, at most a minute.
# shellcheck disable=SC2016 # expanded in the container
wait='i=0; until curl -fsS -o /dev/null '$url'/healthz; do i=$((i+1)); [ $i -lt 60 ] || exit 1; sleep 1; done'

# dnf leaves a mirror that sends under 100 kB/s for 15 s, and takes the fastest.
dnfconf="printf '%s\\n' fastestmirror=True minrate=100k timeout=15 >> /etc/dnf/dnf.conf"
for dnfimage in fedora:latest rockylinux/rockylinux:9; do
echo "== dnf on $dnfimage, htc-zygote $version, gpgcheck=$gpgcheck"
# shellcheck disable=SC2016 # expanded in the container
docker run --rm --network "$net" "docker.io/$dnfimage" sh -euc "
$wait
$dnfconf
curl -fsSo /etc/yum.repos.d/htc-fleet.repo $url/repo/htc-fleet.repo
cat /etc/yum.repos.d/htc-fleet.repo
grep -qx repo_gpgcheck=1 /etc/yum.repos.d/htc-fleet.repo
grep -qx gpgcheck=$gpgcheck /etc/yum.repos.d/htc-fleet.repo
dnf install -y -q htc-zygote-$version > /dev/null
rpm -q htc-zygote | grep -qx 'htc-zygote-$version.$rpmarch'
# With gpgcheck, dnf checked the package's signature with the release key
# that the service serves; without, the package has none.
rpm -q --qf '%{SIGPGP:pgpsig}%{RSAHEADER:pgpsig}\\n' htc-zygote | tee /tmp/sig
if [ $gpgcheck = 1 ]; then grep -q 'Key ID' /tmp/sig; else grep -qx '(none)(none)' /tmp/sig; fi
# What the agent has systemd run to install an update itself, here on the
# package removed.
cp /usr/sbin/htc-zygote /tmp/htc-zygote
rpm -e htc-zygote
/tmp/htc-zygote upgrade-package rpm $version /tmp/upgrade.log /tmp/upgrade.status || { cat /tmp/upgrade.log; exit 1; }
cat /tmp/upgrade.log
test \"\$(cat /tmp/upgrade.status)\" = 0
rpm -q htc-zygote | grep -qx 'htc-zygote-$version.$rpmarch'

# A copy of the repository, as it is, and with repomd.xml changed.
for copy in good bad; do
	mkdir -p /srv/\$copy/repodata
	cd /srv/\$copy
	curl -fsSo repodata/repomd.xml $url/repo/rpm/repodata/repomd.xml
	curl -fsSo repodata/repomd.xml.asc $url/repo/rpm/repodata/repomd.xml.asc
	for f in \$(grep -o 'href=\"repodata/[^\"]*\"' repodata/repomd.xml | cut -d'\"' -f2); do curl -fsSo \$f $url/repo/rpm/\$f; done
	printf '[%s]\nname=%s\nbaseurl=file:///srv/%s\nrepo_gpgcheck=1\ngpgcheck=0\ngpgkey=%s\n' \$copy \$copy \$copy $url/repo/htc-fleet-repository.asc \
		> /etc/yum.repos.d/\$copy.repo
done
sed -i 's|</repomd>|<!-- changed --></repomd>|' /srv/bad/repodata/repomd.xml
# Without skip_if_unavailable, a repository that fails is an error.
dnf -y -q --setopt=skip_if_unavailable=0 makecache --disablerepo='*' --enablerepo=good
if dnf -y --setopt=skip_if_unavailable=0 makecache --disablerepo='*' --enablerepo=bad > /tmp/bad.out 2>&1; then
	cat /tmp/bad.out; echo 'dnf took a changed repomd.xml'; exit 1
fi
cat /tmp/bad.out
grep -qi 'signature' /tmp/bad.out
echo 'dnf refused the changed repomd.xml'
"
done

for aptimage in debian:trixie-slim ubuntu:24.04; do
echo "== apt on $aptimage, htc-zygote $version"
# shellcheck disable=SC2016 # expanded in the container
docker run --rm --network "$net" "docker.io/library/$aptimage" sh -euc "
export DEBIAN_FRONTEND=noninteractive
apt-get update -qq
apt-get install -y -qq curl ca-certificates > /dev/null
$wait
curl -fsSo /etc/apt/sources.list.d/htc-fleet.sources $url/repo/htc-fleet.sources
cat /etc/apt/sources.list.d/htc-fleet.sources
apt-get update -qq
apt-get install -y -qq htc-zygote=$version > /dev/null
test \"\$(dpkg-query -W -f '\${Version}' htc-zygote)\" = $version
# What the agent has systemd run to install an update itself, here on the
# package removed.
cp /usr/sbin/htc-zygote /tmp/htc-zygote
dpkg -r htc-zygote > /dev/null
/tmp/htc-zygote upgrade-package deb $version /tmp/upgrade.log /tmp/upgrade.status || { cat /tmp/upgrade.log; exit 1; }
cat /tmp/upgrade.log
test \"\$(cat /tmp/upgrade.status)\" = 0
test \"\$(dpkg-query -W -f '\${db:Status-Abbrev}\${Version}' htc-zygote)\" = \"ii $version\"

# Only one copy at a time from here on.
mkdir /tmp/aside /tmp/copies
mv /etc/apt/sources.list.d/* /tmp/aside/
for copy in good bad-inrelease bad-packages; do
	mkdir -p /srv/\$copy
	for f in InRelease Release Release.gpg Packages Packages.gz; do curl -fsSo /srv/\$copy/\$f $url/repo/deb/\$f; done
	sed 's|^URIs: .*|URIs: file:/srv/'\$copy'/|' /tmp/aside/htc-fleet.sources > /tmp/copies/\$copy.sources
done
# A changed InRelease, and Release with it; then Packages changed under a
# good InRelease.
for f in InRelease Release; do sed -i 's/^Origin: htc-fleet\$/Origin: htc-fleeT/' /srv/bad-inrelease/\$f; done
grep -q '^Origin: htc-fleeT' /srv/bad-inrelease/InRelease
sed -i 's/^Priority: .*/Priority: required/' /srv/bad-packages/Packages
gzip -9 -n -c /srv/bad-packages/Packages > /srv/bad-packages/Packages.gz
check() {
	rm -f /etc/apt/sources.list.d/*
	cp /tmp/copies/\$1.sources /etc/apt/sources.list.d/
	apt-get update > /tmp/\$1.out 2>&1 && ! grep -q '^[EW]:' /tmp/\$1.out
}
check good || { cat /tmp/good.out; echo 'apt refused the copy as it is'; exit 1; }
for copy in bad-inrelease bad-packages; do
	if check \$copy; then cat /tmp/\$copy.out; echo \"apt took \$copy\"; exit 1; fi
	cat /tmp/\$copy.out
	echo \"apt refused \$copy\"
done
"
done
echo "dnf and apt installed htc-zygote $version from the repository, as the agent does too, and refused changed indexes"
