#!/usr/bin/env bash
# Download the .rpm and .deb files of the newest release before this one that
# has them all for this machine's architecture, for package-tests.sh to
# upgrade from. A release whose files are not all uploaded yet is passed over.
#
#   previous-packages.sh DIR
#
# GH_TOKEN must be set. In a release, GITHUB_REF_NAME is its own tag, which is
# skipped.
set -euo pipefail
dir=${1:?usage: previous-packages.sh DIR}
repo=${GITHUB_REPOSITORY:-htcondor/htc-fleet}
case $(uname -m) in
x86_64) deb=amd64 rpm=x86_64 ;;
aarch64 | arm64) deb=arm64 rpm=aarch64 ;;
*) echo "no packages for $(uname -m)" >&2; exit 1 ;;
esac
patterns=("htc-fleetd_*_$deb.deb" "htc-zygote_*_$deb.deb" "htc-fleetd-*.$rpm.rpm" "htc-zygote-*.$rpm.rpm")
# The same names, as regular expressions for jq.
export WANT="^htc-fleetd_.*_${deb}[.]deb\$ ^htc-zygote_.*_${deb}[.]deb\$ ^htc-fleetd-.*[.]${rpm}[.]rpm\$ ^htc-zygote-.*[.]${rpm}[.]rpm\$"
export SKIP=${GITHUB_REF_NAME:-}
# Releases come newest first. sed reads all its input, so gh never sees a
# closed pipe.
# shellcheck disable=SC2016 # jq's variables
tag=$(gh api --paginate "repos/$repo/releases?per_page=100" --jq '
	.[] | select((.draft | not) and .tag_name != $ENV.SKIP)
	| ([.assets[] | select(.state == "uploaded") | .name]) as $names
	| select(all($ENV.WANT | split(" ")[]; . as $re | any($names[]; test($re))))
	| .tag_name' | sed -n 1p)
if [ -z "$tag" ]; then
	echo "no earlier release has the packages for $deb and $rpm" >&2
	exit 1
fi
echo "upgrading from $tag"
mkdir -p "$dir"
args=()
for p in "${patterns[@]}"; do args+=(--pattern "$p"); done
gh release download "$tag" --repo "$repo" --dir "$dir" "${args[@]}"
