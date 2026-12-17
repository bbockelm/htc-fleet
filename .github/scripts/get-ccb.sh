#!/bin/sh
# Download the golang-ccb release that spark/ccb.env names, check it, and put its htc-ccb and
# htc-ccb-vpn for Linux on ARCH (amd64 or arm64) in DIR.
set -eu
arch=$1 dir=$2
# shellcheck disable=SC1091 # plain assignments
. "$(dirname "$0")/../../spark/ccb.env"
case $arch in
amd64) sum=$CCB_SHA256_AMD64 ;;
arm64) sum=$CCB_SHA256_ARM64 ;;
*) echo "unknown architecture $arch" >&2; exit 1 ;;
esac
name="htc-ccb_${CCB_VERSION}_linux_${arch}"
tmp=$(mktemp -d)
curl -fsSL --retry 3 -o "$tmp/ccb.tar.gz" "https://github.com/bbockelm/golang-ccb/releases/download/$CCB_VERSION/$name.tar.gz"
echo "$sum  $tmp/ccb.tar.gz" | sha256sum -c -
mkdir -p "$dir"
tar -xzf "$tmp/ccb.tar.gz" -C "$dir" --strip-components=1 --no-same-owner "$name/htc-ccb" "$name/htc-ccb-vpn"
chmod 755 "$dir/htc-ccb" "$dir/htc-ccb-vpn"
rm -rf "$tmp"
