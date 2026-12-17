#!/usr/bin/env bash
# Download the .rpm and .deb files of the newest release before this one, for
# package-tests.sh to upgrade from.
#
#   previous-packages.sh DIR
#
# GH_TOKEN must be set. In a release, GITHUB_REF_NAME is its own tag, which is
# skipped.
set -euo pipefail
dir=${1:?usage: previous-packages.sh DIR}
repo=${GITHUB_REPOSITORY:-bbockelm/htc-fleet}
tag=$(gh release list --repo "$repo" --exclude-drafts --limit 20 --json tagName --jq '.[].tagName' |
	grep -vxF "${GITHUB_REF_NAME:-}" | sed -n 1p)
if [ -z "$tag" ]; then
	echo "no earlier release" >&2
	exit 1
fi
echo "upgrading from $tag"
mkdir -p "$dir"
gh release download "$tag" --repo "$repo" --dir "$dir" --pattern '*.rpm' --pattern '*.deb'
