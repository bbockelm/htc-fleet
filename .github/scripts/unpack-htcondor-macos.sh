#!/usr/bin/env bash
# Checks the tarball of the artifact htcondor-macos against SHA256, and unpacks
# it into DIR, which must not exist.
#
#   unpack-htcondor-macos.sh TARBALL DIR
set -euo pipefail
tarball=$1 dir=$2
echo "$SHA256  $tarball" | shasum -a 256 -c -
mkdir "$dir"
tar -xzf "$tarball" -C "$dir"
