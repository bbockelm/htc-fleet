#!/bin/bash
# Load the real rules in a container that plays the Spark, run the real guard, and send
# traffic through them while the machine's networks change.
set -euo pipefail
top=$(cd "$(dirname "$0")/.." && pwd)
docker build -q -t spark-test-desktop -f "$top/tests/world/Dockerfile.desktop" "$top/tests/world" >/dev/null
# The script is an argument, not standard input, which a program in it could read.
read -r -d '' script <<'INNER' || true
set -euo pipefail
echo 1 > /proc/sys/net/ipv4/ip_forward
ip link set lo up
bridge() { # name, our address
    ip link add "$1" type bridge; ip addr add "$2" dev "$1"; ip link set "$1" up
}
attach() { # namespace, bridge, its address, its gateway or ""
    ip netns add "$1"
    ip link add "v$1" type veth peer name eth0 netns "$1"
    ip link set "v$1" master "$2" up
    ip -n "$1" addr add "$3" dev eth0; ip -n "$1" link set eth0 up; ip -n "$1" link set lo up
    [[ -z $4 ]] || ip -n "$1" route add default via "$4"
}
# The jobs' and the execution point's bridges, as Docker makes them
bridge chtc-jobs0 172.30.0.1/24; attach job chtc-jobs0 172.30.0.2/24 172.30.0.1
bridge htc-ep0 172.31.0.1/24;    attach ep htc-ep0 172.31.0.2/24 172.31.0.1
bridge chtc-ep0 172.29.0.1/24;   attach oldep chtc-ep0 172.29.0.2/24 172.29.0.1   # an earlier release's, still draining
# The desktop's own network uses public addresses, as on campus. Its router leads to
# "the internet", 192.0.2.80, and to a private network further away.
bridge lan0 203.0.113.1/24
attach lan lan0 203.0.113.50/24 ""
attach router lan0 203.0.113.254/24 ""
ip -n router addr add 192.0.2.80/32 dev lo
ip -n router addr add 10.1.2.3/32 dev lo
ip route add default via 203.0.113.254
masquerade() { # as Docker does
    nft add table ip nat
    nft add chain ip nat post '{ type nat hook postrouting priority srcnat; }'
    nft add rule ip nat post ip saddr 172.16.0.0/12 oifname '!=' '{ "chtc-jobs0", "htc-ep0", "chtc-ep0" }' masquerade
}
masquerade
for ns in lan router job ep oldep; do for p in 25 53 80 9618; do ip netns exec $ns nc -lk $p >/dev/null 2>&1 & done; done
nc -lk 80 >/dev/null 2>&1 &
nc -lk 53 >/dev/null 2>&1 &
sleep 1
failed=0
pass() { echo "  ok      $1"; }
fail() { echo "  FAILED  $1"; failed=1; }
try() { # what, yes|no, namespace ("" is the desktop), address, port
    local in=(); [[ -n $3 ]] && in=(ip netns exec "$3")
    local got=no; "${in[@]}" nc -z -w 1 "$4" "$5" 2>/dev/null && got=yes
    if [[ $got == "$2" ]]; then pass "$1: $got"; else fail "$1: $got"; fi
}
within() { # tenths of a second, command...: whether it succeeds in that time
    local n
    for ((n = 0; n < $1; n++)); do "${@:2}" && return 0; sleep 0.1; done
    return 1
}
mkdir -p /etc/htc-ep /run/htc-ep
configure() { printf 'POOL=%s\nALLOW_NETS=%s\nBLOCK_NETS=%s\nBROKER=%s\n' "$1" "$2" "$3" "${4:-}" > /etc/htc-ep/network; }
guard=
start_guard() {
    rm -f /run/htc-ep/guard
    HTC_EP_SHARED=/run/htc-ep setsid /files/guard > /guard.log 2>&1 &
    guard=$!
    within 100 test -s /run/htc-ep/guard || { fail "the guard reports"; cat /guard.log; }
}
stop_guard() { kill -TERM -- -"$guard" 2>/dev/null || true; wait "$guard" 2>/dev/null || true; }
pause_guard() { kill -STOP -- -"$guard"; }
resume_guard() { kill -CONT -- -"$guard"; }
table() { nft list table inet htc_ep 2>/dev/null; }
loaded() { table | grep comment || true; }
reported_at() { sed -n 's/^Time = //p' /run/htc-ep/guard 2>/dev/null; }
checked() { # wait for the guard to compare the table with what it loaded, and report
    local before; before=$(reported_at)
    within 100 eval '[[ $(reported_at) != "$before" ]]'
}

echo "Without the firewall"
for from in job ep oldep; do
    try "$from to the desktop" yes $from 172.30.0.1 80
    try "$from to the desktop's LAN" yes $from 203.0.113.50 80
done
try "job to the internet" yes job 192.0.2.80 80
try "job to the execution point" yes job 172.31.0.2 9618

nft add table inet chtc_spark   # as an earlier release left it
configure 192.0.2.80 "" ""
/files/firewall; /files/firewall   # loading twice must not stack
[[ $(table | grep -c 'jump from_container') == 1 ]] || fail "the rules stack"
nft list tables | grep -q chtc_spark && fail "the earlier release's table is still there"
start_guard
echo "With it"
for from in job ep oldep; do
    try "$from to the internet" yes $from 192.0.2.80 80
    try "$from to the desktop's bridge address" no $from 172.30.0.1 80
    try "$from to the desktop's LAN address" no $from 203.0.113.1 80
    try "$from to a neighbour on the LAN" no $from 203.0.113.50 80
    try "$from to the LAN's router itself" no $from 203.0.113.254 80
    try "$from to a private network further away" no $from 10.1.2.3 80
    try "$from to a mail server" no $from 192.0.2.80 25
done
try "job to the execution point" no job 172.31.0.2 9618
try "execution point to the job" no ep 172.30.0.2 80
try "LAN to the job" no lan 172.30.0.2 80
try "LAN to the execution point" no lan 172.31.0.2 9618
try "desktop to its LAN" yes "" 203.0.113.50 80
try "LAN to the desktop" yes lan 203.0.113.1 80

echo "A network and an address that the desktop gets while the guard is held up"
pause_guard
ip netns add cafe; ip link add eth2 type veth peer name eth0 netns cafe
ip addr add 198.51.100.1/24 dev eth2; ip link set eth2 up
ip -n cafe addr add 198.51.100.50/24 dev eth0; ip -n cafe link set eth0 up; ip -n cafe link set lo up
ip netns exec cafe nc -lk 80 >/dev/null 2>&1 &
ip link add dummy0 type dummy; ip addr add 128.104.7.7/32 dev dummy0; ip link set dummy0 up
within 20 ip netns exec cafe nc -z -w 1 198.51.100.1 80 2>/dev/null || fail "the new network is up"
for from in job ep; do
    try "$from to a neighbour on the new network" no $from 198.51.100.50 80
    try "$from to the desktop's new address" no $from 128.104.7.7 80
    try "$from to the desktop's address on the new network" no $from 198.51.100.1 80
done
try "job to the internet" yes job 192.0.2.80 80

echo "A new router while the guard is held up"
ip -n router addr add 203.0.113.253/24 dev eth0
ip route replace default via 203.0.113.253
try "job to the internet, through a router the guard has yet to see" no job 192.0.2.80 80
resume_guard
reaches() { ip netns exec job nc -z -w 1 "$1" "$2" 2>/dev/null; }
if within 20 reaches 192.0.2.80 80; then pass "job to the internet, once the guard sees the router"; else fail "job to the internet through the new router"; fi
grep -q '^Gateways = "203.0.113.253"$' /run/htc-ep/guard && pass "the report names the gateway" || fail "the report names the gateway: $(cat /run/htc-ep/guard)"
grep -q '198.51.100.0/24' /run/htc-ep/guard && pass "the report names the new network" || fail "the report names the new network"
try "job to the old router" no job 203.0.113.254 80
try "job to a neighbour on the new network" no job 198.51.100.50 80
ip route replace default via 203.0.113.254
within 20 reaches 192.0.2.80 80 || fail "back to the first router"

echo "Rules that something else removes"
comment=$(loaded)
checked || fail "the guard checks the table"
[[ $(loaded) == "$comment" ]] && pass "the guard does not load the rules again on its own" ||
    fail "the guard loads the rules again on its own"
nft flush ruleset
if within 10 table >/dev/null; then pass "the table is back within a second of a flush"; else fail "the table is back within a second of a flush"; fi
masquerade   # as Docker does when it starts again
try "job to a neighbour on the LAN, after the flush" no job 203.0.113.50 80
try "job to the internet, after the flush" yes job 192.0.2.80 80
handle=$(nft -a list chain inet htc_ep forward 2>/dev/null | awk '/jump from_container/ {print $NF}' || true)
nft delete rule inet htc_ep forward handle "${handle:-0}" || fail "the rule to remove is there"
if within 10 eval 'table | grep -q "jump from_container"'; then pass "a removed rule is back within a second"; else fail "a removed rule is back within a second"; fi
try "job to a neighbour on the LAN, after the rule was removed" no job 203.0.113.50 80
nft add element inet htc_ep gateways '{ 203.0.113.50 }' 2>/dev/null || nft add element inet htc_ep blocked '{ 26.0.0.0/8 }' ||
    fail "an element can be added"
if within 10 eval '! table | grep -q 203.0.113.50 && ! table | grep -q 26.0.0.0'; then pass "an added element is gone within a second"; else fail "an added element is gone within a second"; fi

echo "A second guard"
HTC_EP_SHARED=/run/htc-ep setsid /files/guard > /guard2.log 2>&1 &
second=$!
within 100 grep -q "another guard is at work" /guard2.log && pass "the second guard waits" || fail "the second guard waits"
comment=$(loaded)
checked || fail "the first guard checks the table"
checked || fail "the first guard checks the table again"
[[ $(loaded) == "$comment" ]] && pass "only one guard loads the rules" || fail "only one guard loads the rules"
stop_guard
cat /guard.log >> /guard2.log
guard=$second
if within 100 eval '[[ $(loaded) != "$comment" ]]'; then pass "the second guard takes over"; else fail "the second guard takes over"; fi
checked && pass "the second guard reports" || fail "the second guard reports"
mv /guard2.log /guard.log
stop_guard
table >/dev/null && pass "the rules stay when the guard stops" || fail "the rules stay when the guard stops"

echo "With the pool on the LAN"
configure 203.0.113.50 "" ""; /files/firewall
try "execution point to the pool" yes ep 203.0.113.50 9618
try "earlier execution point to the pool" yes oldep 203.0.113.50 9618
try "execution point to the pool's other ports" no ep 203.0.113.50 80
try "job to the pool" no job 203.0.113.50 9618
echo "With the LAN's own name server"
mkdir -p /run/systemd/resolve; echo 'nameserver 203.0.113.50' > /run/systemd/resolve/resolv.conf
configure 192.0.2.80 "" ""; /files/firewall
try "job to the name server, DNS" yes job 203.0.113.50 53
try "job to the name server, anything else" no job 203.0.113.50 80
echo "With a name server on the desktop itself"
echo 'nameserver 203.0.113.1' > /run/systemd/resolve/resolv.conf
configure 192.0.2.80 "" ""; /files/firewall
# The desktop refuses whatever comes from the bridges, the name server included.
try "job to the desktop's name server, DNS" no job 203.0.113.1 53
try "job to the desktop's name server, anything else" no job 203.0.113.1 80
echo "With allow_nets and block_nets"
configure 192.0.2.80 10.1.2.0/24 192.0.2.80/32; /files/firewall
try "job to an allowed private network" yes job 10.1.2.3 80
try "job to a blocked address" no job 192.0.2.80 80
/files/firewall --blocked | grep -q '192.0.2.80/32.*203.0.113.0/24' && pass "the blocked networks are reported" || fail "the blocked networks are reported"
echo "Through the desktop's own VPN, as a split-tunnel VPN routes it"
# A point-to-point tunnel to the router, whose far end has a public address, with a public
# network, a private one and a gateway behind it, and no gateway of its own
ip link add vpn0 type ipip local 203.0.113.1 remote 203.0.113.254
ip -n router link add vpn0 type ipip local 203.0.113.254 remote 203.0.113.1
ip addr add 10.99.0.1 peer 128.105.82.1 dev vpn0; ip link set vpn0 up
ip -n router addr add 128.105.82.1 peer 10.99.0.1 dev vpn0; ip -n router link set vpn0 up
for a in 128.105.82.217 10.88.0.5 10.88.0.6 128.104.9.9 198.18.82.217 240.0.0.9; do ip -n router addr add $a/32 dev lo; done
ip route add 128.105.82.0/23 dev vpn0
ip route add 10.88.0.0/16 dev vpn0
ip route add 128.104.9.0/24 via 128.105.82.1 dev vpn0
ip route add 198.18.0.0/15 dev vpn0
ip route add 240.0.0.0/4 dev vpn0
configure 192.0.2.80 "" ""; /files/firewall
for from in job ep; do
    try "$from to a public network through the tunnel" no $from 128.105.82.217 80
    try "$from to a public network through the tunnel's far end" no $from 128.104.9.9 80
    try "$from to the tunnel's far end itself" no $from 128.105.82.1 80
    try "$from to a private network through the tunnel" no $from 10.88.0.5 80
    try "$from to the benchmarking range through the tunnel" no $from 198.18.82.217 80
    try "$from to the reserved range through the tunnel" no $from 240.0.0.9 80
    try "$from to a neighbour on the LAN" no $from 203.0.113.50 80
    try "$from to the LAN's router itself" no $from 203.0.113.254 80
done
blocked=$(/files/firewall --blocked)
[[ ,$blocked, == *,128.105.82.0/23,* ]] && pass "the tunnel's public network is reported" || fail "the tunnel's public network is reported: $blocked"
[[ ,$blocked, == *,128.105.82.1/32,* ]] && pass "the tunnel's far end is reported" || fail "the tunnel's far end is reported: $blocked"
[[ ,$blocked, == *,203.0.113.0/24,* ]] && pass "the LAN is reported" || fail "the LAN is reported: $blocked"
echo "With the pool in the tunnel's private network and the broker behind the tunnel"
configure 10.88.0.5 "" "" wss://128.105.82.217:9618/ccb/tunnel; /files/firewall
try "execution point to the pool" yes ep 10.88.0.5 9618
try "execution point to the pool's other ports" no ep 10.88.0.5 80
try "execution point to the broker" yes ep 128.105.82.217 9618
try "execution point to the broker's other ports" no ep 128.105.82.217 80
try "job to the pool" no job 10.88.0.5 9618
try "job to the broker" no job 128.105.82.217 9618
echo "With allowed networks through the tunnel"
configure 192.0.2.80 128.105.82.0/23,10.88.0.0/24 ""; /files/firewall
try "job to an allowed public network through the tunnel" yes job 128.105.82.217 80
try "job to an allowed private network through the tunnel" yes job 10.88.0.5 80
try "job to another public network through the tunnel" no job 128.104.9.9 80
# The same addresses, allowed, show that the refusals above are the rules' doing.
configure 192.0.2.80 128.104.9.0/24,128.105.82.1/32,198.18.0.0/15,240.0.0.0/4 ""; /files/firewall
for from in job ep; do
    try "$from to an allowed network through the tunnel's far end" yes $from 128.104.9.9 80
    try "$from to the tunnel's far end, allowed" yes $from 128.105.82.1 80
    try "$from to the benchmarking range through the tunnel, allowed" yes $from 198.18.82.217 80
    try "$from to the reserved range through the tunnel, allowed" yes $from 240.0.0.9 80
done
echo "With the broker where it may not be reached"
for broker in 10.88.0.6 203.0.113.50 203.0.113.254 128.105.82.1; do
    configure 192.0.2.80 "" "" "wss://$broker:80/ccb/tunnel"; /files/firewall
    try "execution point to a broker at $broker" no ep $broker 80
done
configure 192.0.2.80 10.88.0.0/24 "" wss://10.88.0.6:80/ccb/tunnel; /files/firewall
try "execution point to a broker in an allowed network" yes ep 10.88.0.6 80
echo "A network and the default route spread over the LAN and the tunnel"
# The blocked set then holds elements that overlap, which auto-merge takes.
ip route replace 10.88.0.0/16 nexthop via 203.0.113.254 dev lan0 nexthop dev vpn0
configure 192.0.2.80 10.88.0.6/32 ""
if /files/firewall; then pass "rules with a spread private network load"; else fail "rules with a spread private network load"; fi
try "job to an allowed address over the LAN and the tunnel" yes job 10.88.0.6 80
try "job to another address over the LAN and the tunnel" no job 10.88.0.5 80
ip route replace 10.88.0.0/16 dev vpn0
ip route replace default nexthop via 203.0.113.254 dev lan0 nexthop dev vpn0
configure 192.0.2.80 "" ""
if /files/firewall; then pass "rules with a spread default route load"; else fail "rules with a spread default route load"; fi
try "job to the internet over the LAN and the tunnel" no job 192.0.2.80 80
configure 192.0.2.80 192.0.2.80/32 ""
if /files/firewall; then pass "rules with a spread default route and an allowed network load"; else fail "rules with a spread default route and an allowed network load"; fi
try "job to the allowed internet over the LAN and the tunnel" yes job 192.0.2.80 80
ip route replace default via 203.0.113.254
configure 192.0.2.80 "" ""; /files/firewall
try "job to the internet through the LAN again" yes job 192.0.2.80 80
ip link del vpn0
for profile in ep watch; do
    apparmor_parser -Q -K /release/$profile.apparmor && pass "$profile.apparmor parses" || fail "$profile.apparmor parses"
done
[[ $failed == 0 ]] || { echo "The guard said:"; cat /guard.log; }
echo "checks: done"
exit $failed
INNER
out=$(docker run --rm --privileged --network none --entrypoint bash -v "$top/files:/files:ro" \
    -v "$top/release:/release:ro" spark-test-desktop -c "$script" 2>&1 | tee /dev/stderr) || exit 1
# A script cut short would end with success.
[[ $(tail -n 1 <<< "$out") == "checks: done" ]] || { echo "FAILED: the checks stopped early"; exit 1; }
echo PASS
