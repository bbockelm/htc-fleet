#!/bin/bash
# Run the Pelican cache as its component runs, with a small federation of its own, and
# download through it with HTCondor's plugin. IMAGE=NAME uses an image that is built.
set -euo pipefail
top=$(cd "$(dirname "$0")/.." && pwd)
name=spark-cache-test
work=$(mktemp -d "${TMPDIR:-/tmp}/spark-cache.XXXXXX")
image=${IMAGE:-}
cleanup() {
    status=$?
    if ((status)); then
        for c in federation cache; do docker logs --tail 30 $name-$c 2>&1 | cut -c1-400 | sed "s/^/   $c: /" >&2 || true; done
    fi
    docker rm -f -v $name-federation $name-cache $name-client $name-guard >/dev/null 2>&1 || true
    docker volume rm $name-run $name-sockets $name-data >/dev/null 2>&1 || true
    docker network rm $name >/dev/null 2>&1 || true
    if [[ -z ${IMAGE:-} ]]; then docker rmi $name-image >/dev/null 2>&1 || true; fi
    rm -rf "$work"
    exit $status
}
trap cleanup EXIT
step() { echo "== $*"; }
ok() { echo "   ok: $*"; }
die() { echo "FAIL: $*" >&2; exit 1; }
wait_for() { # what, seconds, command...
    local what=$1 left=$(($2 + SECONDS)) began=$SECONDS; shift 2
    until "$@" >/dev/null 2>&1; do
        ((SECONDS < left)) || die "timed out waiting for $what"
        sleep 1
    done
    ok "$what ($((SECONDS - began)) s)"
}

step "An image, a federation and a client"
if [[ -z "$image" ]]; then
    image=$name-image
    # shellcheck source=/dev/null
    . "$top/pelican.env"
    docker build -q -t "$image" --build-arg PELICAN_VERSION="$PELICAN_VERSION" --build-arg PELICAN_SHA256_ARM64="$PELICAN_SHA256_ARM64" \
        --build-arg PELICAN_SHA256_AMD64="$PELICAN_SHA256_AMD64" "$top" >/dev/null
fi
docker network create $name >/dev/null
docker run -d --name $name-federation --network $name --network-alias fed.test -v "$top/tests/federation:/federation:ro" \
    "$image" /federation/start >/dev/null
# In place of the guard: its report
docker run -d --name $name-guard --network none -v $name-run:/run/htc-ep "$image" sh -c \
    'mkdir -p /run/htc-ep/cache; while :; do
         printf "Time = %s\nBlockedNets = \"10.0.0.0/8\"\n" "$(cut -d" " -f1 /proc/uptime)" > /run/htc-ep/new; mv /run/htc-ep/new /run/htc-ep/guard; sleep 2
     done' >/dev/null
# As a job's user, with the sockets read-only, as the docker wrapper mounts them
docker run -d --name $name-client --network $name --cap-drop ALL --user 1900000001:1900000001 -e HOME=/tmp -w /tmp \
    -e HTC_EP_FEDERATION=fed.test:8444 -e PELICAN_TLSSKIPVERIFY=true -v $name-run:/run/htc-ep:ro -v $name-sockets:/run/htc-ep/cache:ro "$image" sleep infinity >/dev/null
cache() { # size and reserved disk, in MB
    docker rm -f $name-cache >/dev/null 2>&1 || true
    mkdir -p "$work/conf"
    printf 'SIZE=%s\nRESERVED_DISK=%s\n' "$1" "$2" > "$work/conf/cache"
    docker run -d --name $name-cache --network $name --cap-drop ALL --security-opt no-new-privileges --pids-limit 1024 --stop-timeout 15 \
        -e HTC_EP_FEDERATION=fed.test:8444 -e PELICAN_TLSSKIPVERIFY=true \
        -v $name-data:/var/lib/htc-ep-pelican -v $name-run:/run/htc-ep/firewall:ro -v $name-sockets:/run/htc-ep/cache \
        -v "$work/conf:/etc/htc-ep:ro" "$image" /usr/local/lib/htc-ep/cache >/dev/null
}

client() { docker exec -i $name-client "$@"; }
sock=/run/htc-ep/cache/pelican.sock
door() { client curl -s -o /dev/null -m 60 -w '%{http_code}' --unix-socket $sock "$@"; }
gives() { # what, the status, curl's arguments
    local what=$1 want=$2 got; shift 2
    got=$(door "$@") || true
    [[ $got == "$want" ]] || die "$what: $got, not $want"
    ok "$what: $got"
}
status() { client cat /run/htc-ep/cache/status; }
ready() { status | grep -qx 'Ready = True'; }
said() { docker logs $name-cache 2>&1 | grep -F "$1" >/dev/null; }
download() { # path, options of the URL; what the plugin says of the last attempt is in $result
    printf '[ Url = "pelican://fed.test:8444%s"; LocalFileName = "/tmp/out" ]' "$1${2:-}" | client sh -c 'rm -rf out results; cat > in'
    client /usr/local/lib/htc-ep/pelican_plugin -infile in -outfile results >"$work/log" 2>&1 || { cat "$work/log"; return 1; }
    result=$(client cat results)
}
from() { # an endpoint, "" for the cache
    [[ $result == *"Endpoint0 = \"$1\""* && $result == *"Attempts = 1;"* ]] || die "not downloaded from ${1:-the cache}: $result"
    ok "downloaded from ${1:-the cache}"
}
same() { [[ $(client sha256sum < /dev/null "$2" | cut -d' ' -f1) == $(docker exec $name-federation sha256sum "/data$1" | cut -d' ' -f1) ]] || die "$1 differs"; }

wait_for "the federation" 60 client curl -skfL https://fed.test:8444/public/hello

step "Off"
docker run --rm -v $name-data:/data "$image" sh -c 'mkdir -p /data/objects; echo left > /data/objects/left'
cache 0 1024
wait_for "the cache to be off" 20 said "cache: off"
[[ -z $(docker exec $name-cache ls -A /var/lib/htc-ep-pelican /run/htc-ep/cache | grep -v :$ | tr -d '\n') ]] || die "something is left"
download /public/hello; from fed.test:8444

step "What the door lets through"
cache 2048 1024
wait_for "the cache" 90 ready
url=http://x
only=(-H 'Cache-Control: only-if-cached')
gives "an object that is not here yet" 504 "${only[@]}" $url/public/hello
gives "an object" 200 $url/public/hello
gives "the same object, which is here now" 200 "${only[@]}" $url/public/hello
gives "another spelling of its name" 200 "${only[@]}" $url/public//x/../%68ello
gives "its properties" 207 -X PROPFIND -H 'Depth: 0' $url/public/hello
gives "an object that does not exist" 404 $url/public/none
gives "a protected object" 403 $url/protected/hello
gives "a request with a token" 403 -H 'Authorization: Bearer x' $url/public/hello
gives "a token in the query" 403 "$url/public/hello?authz=x"
gives "a directory's list" 403 -X PROPFIND -H 'Depth: 1' $url/public
gives "a part of an object that is not here" 503 -r 10-20 $url/public/big
gives "an object larger than a quarter of the cache" 507 $url/public/huge
gives "Pelican's call to fetch ahead" 403 "$url/pelican/api/v1.0/prestage?path=/public/big"
gives "the same, spelled otherwise" 403 "$url/%70elican//api/v1.0/evict?path=/public/hello"
for method in PUT DELETE POST; do gives $method 501 -X $method $url/public/hello; done
gives "the object, after all that" 200 "${only[@]}" $url/public/hello
client curl -s --unix-socket $sock $url/public/hello | grep -qx hello || die "its content is wrong"

step "HTCondor's plugin"
download /public/big; from ""; same /public/big out
gives "the object is here" 200 "${only[@]}" $url/public/big
download /public/model '?recursive'; same /public/model/weights out/weights; same /public/model/config out/config
gives "an object of the directory is here" 200 "${only[@]}" $url/public/model/weights
download /public/huge; same /public/huge out; [[ $result == *'Endpoint1 = "fed.test:8444"'* ]] || die "$result"
ok "an object that the cache refuses comes from the federation"

step "A job's own client"
client sh -c "PELICAN_CLIENT_PREFERREDCACHES=unix://$sock,+ pelican object get pelican://fed.test:8444/public/big own" >/dev/null 2>&1 ||
    die "it could not download"
same /public/big own; ok "it downloads"

step "Pelican ends"
docker exec $name-cache pkill -KILL pelican-server
wait_for "the cache to say so" 20 said "Pelican ended with code -9; starting again"
download /public/hello; ok "downloads go on meanwhile"
wait_for "the cache to be back" 90 sh -c "docker exec $name-client curl -sf -H 'Cache-Control: only-if-cached' --unix-socket $sock $url/public/big"
[[ $(docker inspect -f '{{.RestartCount}} {{.State.Running}}' $name-cache) == "0 true" ]] || die "the component ended"

step "Nothing at the socket"
docker stop $name-cache >/dev/null
[[ $(docker inspect -f '{{.State.ExitCode}}' $name-cache) == 0 ]] || die "it did not stop when asked to"
download /public/big; from fed.test:8444; same /public/big out

step "The disk fills up"
free=$(docker run --rm -v $name-data:/data "$image" sh -c 'df -Pm /data | tail -1' | awk '{print $4}')
cache 2048 $((free + 100000))
wait_for "the cache to see it" 20 said "not started: there is room for"
[[ $(docker exec $name-cache du -sm /var/lib/htc-ep-pelican | cut -f1) -lt 5 ]] || die "it kept what it had"
ok "it let go of what it had"

step "All passed"
