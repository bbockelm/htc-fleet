#!/usr/bin/env bash
# Downloads HTCondor for arm64 macOS from URL, checks it against SHA256, and
# unpacks it into DIR, which must not exist.
#
#   get-htcondor-macos.sh DIR
set -euo pipefail
dir=$1
if [[ ! $SHA256 =~ ^[0-9a-f]{64}$ ]]; then
	echo "::error::HTCONDOR_MACOS_SHA256 must hold the SHA-256 of the tarball"
	exit 1
fi
tarball=$(mktemp "${RUNNER_TEMP:-${TMPDIR:-/tmp}}/condor.XXXXXX")
curl -fsSL --proto '=https' -o "$tarball" "$URL"
echo "$SHA256  $tarball" | shasum -a 256 -c -
mkdir "$dir"
tar -xzf "$tarball" -C "$dir" --strip-components 1
rm "$tarball"
