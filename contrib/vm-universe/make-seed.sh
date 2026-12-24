#!/bin/sh
# Makes the seed disk of a VM that joins a fleet: cloud-init's NoCloud data,
# the boot script and the host key, on an ISO 9660 image labelled cidata.
#
#   make-seed.sh -s https://fleet.example.org -k host.key -n fleet-vm-1 -o seed.img
#
# The image holds the host key: keep it as secret as the key.
set -eu
usage() { echo "usage: $0 -s SERVICE_URL -k HOST_KEY -n NAME -o SEED_IMAGE" >&2; exit 2; }
service='' key='' name='' out=''
while getopts s:k:n:o: opt; do
	case $opt in
	s) service=$OPTARG ;;
	k) key=$OPTARG ;;
	n) name=$OPTARG ;;
	o) out=$OPTARG ;;
	*) usage ;;
	esac
done
if [ -z "$service" ] || [ -z "$key" ] || [ -z "$name" ] || [ -z "$out" ]; then usage; fi
case $service in
https://*) ;;
*) echo "$0: the service's address must start with https://" >&2; exit 2 ;;
esac
case $service in
*[!A-Za-z0-9.:/_-]*) echo "$0: the service's address has a character that is not allowed" >&2; exit 2 ;;
esac
case $name in
*[!A-Za-z0-9-]* | -*) echo "$0: the name may have only letters, digits and hyphens" >&2; exit 2 ;;
esac
[ -r "$key" ] || { echo "$0: cannot read $key" >&2; exit 1; }

here=$(cd "$(dirname "$0")" && pwd)
dir=$(mktemp -d)
trap 'rm -rf "$dir"' EXIT
chmod 0700 "$dir"
printf 'instance-id: %s\nlocal-hostname: %s\n' "$name" "$name" >"$dir/meta-data"
cp "$here/user-data" "$dir/user-data"
sed "s|@SERVICE@|${service%/}|" "$here/boot.sh.in" >"$dir/boot.sh"
(umask 077 && cp "$key" "$dir/host.key")

umask 077
rm -f "$out"
if command -v xorriso >/dev/null; then
	xorriso -as mkisofs -quiet -output "$out" -volid cidata -joliet -rock "$dir"
elif command -v genisoimage >/dev/null; then
	genisoimage -quiet -output "$out" -volid cidata -joliet -rock "$dir"
elif command -v mkisofs >/dev/null; then
	mkisofs -quiet -output "$out" -volid cidata -joliet -rock "$dir"
elif command -v hdiutil >/dev/null; then
	# hdiutil adds .iso to the name it is given.
	hdiutil makehybrid -quiet -o "$dir.iso" -iso -joliet -default-volume-name cidata "$dir"
	mv "$dir.iso" "$out"
else
	echo "$0: needs xorriso, genisoimage, mkisofs or hdiutil" >&2
	exit 1
fi
echo "$out"
