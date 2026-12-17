#!/bin/bash
# Load the real rules in a container that plays the Spark, and send traffic through them.
set -euo pipefail
top=$(cd "$(dirname "$0")/.." && pwd)
docker build -q -t spark-test-desktop -f "$top/tests/world/Dockerfile.desktop" "$top/tests/world" >/dev/null
docker run --rm -i --privileged --network none --entrypoint bash -v "$top/files:/files:ro" -v "$top/release:/release:ro" \
    spark-test-desktop -s <<'INNER'
set -euo pipefail
echo 1 > /proc/sys/net/ipv4/ip_forward
ip link set lo up
wire() { # namespace, our end, our address, its address
    ip netns add "$1"
    ip link add "$2" type veth peer name eth0 netns "$1"
    ip addr add "$3" dev "$2"; ip link set "$2" up
    ip -n "$1" addr add "$4" dev eth0; ip -n "$1" link set eth0 up; ip -n "$1" link set lo up
    ip -n "$1" route add default via "${3%/*}"
}
# The desktop's own network uses public addresses, as on campus.
wire job chtc-jobs0 172.30.0.1/24 172.30.0.2/24
wire ep htc-ep0 172.31.0.1/24 172.31.0.2/24
wire oldep chtc-ep0 172.29.0.1/24 172.29.0.2/24   # an earlier release's, still draining
wire lan eth0 203.0.113.1/24 203.0.113.50/24
wire internet eth1 198.51.100.1/30 198.51.100.2/30
ip -n internet addr add 192.0.2.80/32 dev lo; ip route add 192.0.2.80 via 198.51.100.2
ip -n internet addr add 10.1.2.3/32 dev lo;  ip route add 10.1.2.3 via 198.51.100.2
for ns in lan internet job ep oldep; do for p in 25 53 80 9618; do ip netns exec $ns nc -lk $p >/dev/null 2>&1 & done; done
nc -lk 80 >/dev/null 2>&1 &
sleep 1
failed=0
try() { # what, yes|no, namespace ("" is the desktop), address, port
    local in=(); [[ -n $3 ]] && in=(ip netns exec "$3")
    local got=no; "${in[@]}" nc -z -w 1 "$4" "$5" 2>/dev/null && got=yes
    if [[ $got == "$2" ]]; then echo "  ok      $1: $got"; else echo "  FAILED  $1: $got"; failed=1; fi
}
mkdir -p /etc/htc-ep
configure() { printf 'POOL=%s\nALLOW_NETS=%s\nBLOCK_NETS=%s\n' "$1" "$2" "$3" > /etc/htc-ep/network; /files/firewall; }
echo "Without the firewall"
for from in job ep oldep; do
    try "$from to the desktop" yes $from 172.30.0.1 80
    try "$from to the desktop's LAN" yes $from 203.0.113.50 80
done
try "job to the execution point" yes job 172.31.0.2 9618
nft add table inet chtc_spark   # as an earlier release left it
configure 192.0.2.80 "" ""
/files/firewall   # loading twice must not stack
[[ $(nft list table inet htc_ep | grep -c 'jump from_container') == 1 ]] || failed=1
nft list tables | grep -q chtc_spark && { echo "  FAILED  the earlier release's table is still there"; failed=1; }
echo "With it"
for from in job ep oldep; do
    try "$from to the internet" yes $from 192.0.2.80 80
    try "$from to the desktop's bridge address" no $from 172.30.0.1 80
    try "$from to the desktop's LAN address" no $from 203.0.113.1 80
    try "$from to a neighbour on the LAN" no $from 203.0.113.50 80
    try "$from to a private network further away" no $from 10.1.2.3 80
    try "$from to a mail server" no $from 192.0.2.80 25
done
try "job to the execution point" no job 172.31.0.2 9618
try "execution point to the job" no ep 172.30.0.2 80
try "LAN to the job" no lan 172.30.0.2 80
try "LAN to the execution point" no lan 172.31.0.2 9618
try "desktop to its LAN" yes "" 203.0.113.50 80
try "LAN to the desktop" yes lan 203.0.113.1 80
echo "With the pool on the LAN"
configure 203.0.113.50 "" ""
try "execution point to the pool" yes ep 203.0.113.50 9618
try "earlier execution point to the pool" yes oldep 203.0.113.50 9618
try "execution point to the pool's other ports" no ep 203.0.113.50 80
try "job to the pool" no job 203.0.113.50 9618
echo "With the LAN's own name server"
mkdir -p /run/systemd/resolve; echo 'nameserver 203.0.113.50' > /run/systemd/resolve/resolv.conf
configure 192.0.2.80 "" ""
try "job to the name server, DNS" yes job 203.0.113.50 53
try "job to the name server, anything else" no job 203.0.113.50 80
echo "With allow_nets and block_nets"
configure 192.0.2.80 10.1.2.0/24 192.0.2.80/32
try "job to an allowed private network" yes job 10.1.2.3 80
try "job to a blocked address" no job 192.0.2.80 80
/files/firewall --blocked | grep -q '192.0.2.80/32.*203.0.113.0/24' && echo "  ok      the blocked networks are reported" || failed=1
for profile in ep watch; do
    apparmor_parser -Q -K /release/$profile.apparmor && echo "  ok      $profile.apparmor parses" || failed=1
done
exit $failed
INNER
echo PASS
