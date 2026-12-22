#!/bin/bash
# Run a rendered release against a throwaway pool, with real jobs and real traffic.
#
#   [ZYGOTE=DIR] [CCB=DIR] [KEEP=1] [STRICT=1 [MAY_SKIP=TEXT]] tests/e2e.sh
#
# ZYGOTE is the htc-zygote module. CCB holds htc-ccb and htc-ccb-vpn for Linux; without
# them the VPN is only tested with a driver that fails.
# Needs Docker, Go and Python 3. The GPU is simulated, and so are the owner, a local
# network and the internet, with routes on the Docker host. STRICT=1 fails when a check
# cannot be made on this kernel instead of skipping it, unless the reason contains MAY_SKIP.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
top=$(dirname "$here")
zygote=${ZYGOTE:-}
if [[ -z $zygote ]]; then
    if grep -qs '^module github.com/bbockelm/htc-fleet$' "$top/../go.mod"; then zygote=$top/..; else zygote=$HOME/projects/htc-fleet; fi
fi
base=docker.io/htcondor/execute@sha256:76efa5f4aa04936f2d8e322a45b68adbb8b22f681e9fef5c0c4e8a7c6aa1ae8b
cm=25.1.2.3        # the pool and "the internet": an address that is public but not in use
lan=26.7.8.50      # a neighbour of the owner's, on a campus network with public addresses
work=$(mktemp -d "${TMPDIR:-/tmp}/spark-e2e.XXXXXX")
image=
rendered=$work/rendered.json

agent() { "$here/agent" "$@"; }
host() { agent host "$image" <<< "$1"; }
pid() { docker inspect -f '{{.State.Pid}}' "$1"; }
cleanup() {
    status=$?
    if [[ -n ${KEEP:-} ]]; then echo "kept: $work; image $image"; return; fi
    if [[ -n $image && -s $rendered ]]; then agent down "$rendered" || true; fi
    if [[ -n $image ]]; then
        host "ip link del spark-cm0 2>/dev/null; ip link del spark-lan0 2>/dev/null; nft delete table inet htc_ep 2>/dev/null
              rm -rf /host/run/htc-ep /host/run/htc-ccb /host/run/htc-zygote/host/owner /host/run/htc-zygote/docker /host/run/systemd/sessions/spark-test /host/var/lib/htc-ep
              rmdir /host/run/htc-zygote/host /host/run/htc-zygote /host/run/systemd/sessions /host/run/systemd 2>/dev/null
              rmdir /host/sys/fs/cgroup/htc.slice/htc-jobs.slice /host/sys/fs/cgroup/htc.slice 2>/dev/null; true" || true
    fi
    docker rm -f -v spark-federation spark-cm spark-lan spark-desktop spark-registry spark-images spark-published spark-service \
        spark-jobsocket-ep >/dev/null 2>&1 || true
    docker images --format '{{.Repository}}:{{.Tag}}' | grep -E '^(chtc-job/|htcondor\.org/submituser_at_25\.1\.2\.3/|spark-test-|localhost:5099/)' |
        xargs docker rmi -f >/dev/null 2>&1 || true
    if [[ -n $image ]]; then docker rmi "$image" "${with_vpn:-$image}" >/dev/null 2>&1 || true; fi
    rm -rf "$work"
    exit $status
}
trap cleanup EXIT

step() { echo "== $*"; }
ok() { echo "   ok: $*"; }
die() {
    echo "FAIL: $*" >&2
    docker logs --tail 15 spark-ep 2>&1 | sed 's/^/   ep: /' >&2 || true
    docker logs --tail 5 spark-watch 2>&1 | sed 's/^/   watch: /' >&2 || true
    docker logs --tail 15 spark-cm 2>&1 | sed 's/^/   pool: /' >&2 || true
    docker logs spark-ep 2>&1 | grep '^starter' | tail -15 | sed 's/^/   ep: /' >&2 || true
    docker exec spark-cm tail -15 /var/log/condor/ShadowLog 2>&1 | sed 's/^/   shadow: /' >&2 || true
    docker exec spark-cm condor_q -allusers -af:j JobStatus EnteredCurrentStatus NumShadowStarts LastVacateTime 2>&1 |
        sed 's/^/   queue (id, status, since, shadow starts, last vacated): /' >&2 || true
    docker ps -a --filter label=edu.wisc.chtc.htc-ep.job=true --format '{{.Names}} {{.Status}}' 2>&1 |
        while read -r name rest; do
            echo "$name $rest: $(docker inspect -f 'AppArmor {{.AppArmorProfile}}, init {{.HostConfig.Init}}, runs {{.Path}}' "$name" 2>&1)"
        done | sed 's/^/   job container: /' >&2 || true
    if [[ -n $image ]]; then
        host 'dmesg 2>&1 | grep -E "apparmor=\"DENIED\"" | tail -10' 2>&1 | sed 's/^/   AppArmor: /' >&2 || true
    fi
    exit 1
}
skip() {
    if [[ -n ${STRICT:-} && ! ( -n ${MAY_SKIP:-} && $* == *"$MAY_SKIP"* ) ]]; then
        die "cannot check here, and STRICT is set: $*"
    fi
    echo "   SKIPPED: $*"
}
wait_for() { # what, seconds, command...
    local what=$1 left=$(($2 + SECONDS)) began=$SECONDS; shift 2
    until "$@" >/dev/null 2>&1; do
        ((SECONDS < left)) || die "timed out waiting for $what"
        sleep 1
    done
    ok "$what ($((SECONDS - began)) s)"
}
listening() { # container, port: something in its network namespace listens on the TCP port
    docker exec "$1" grep -qE "^ *[0-9]+: [0-9A-F]+:$(printf %04X "$2") [0-9A-F]+:[0-9A-F]+ 0A " /proc/net/tcp /proc/net/tcp6
}
serving() { # container, port, the service's log in the container (default: docker logs)
    local began=$SECONDS
    until listening "$1" "$2" 2>/dev/null; do
        if ((SECONDS - began >= 60)); then
            # Its processes, with what each waits for, its sockets and its log
            { docker exec "$1" sh -c 'for p in /proc/[0-9]*; do echo "process ${p#/proc/} $(cat $p/wchan): $(tr "\0" " " < $p/cmdline)"; done
                grep -v "^#" /etc/resolv.conf; cat /proc/net/tcp /proc/net/tcp6 /proc/net/udp 2>/dev/null'
              if [[ -n ${3:-} ]]; then docker exec "$1" cat "$3"; else docker logs "$1"; fi; } 2>&1 | sed "s/^/   $1: /" >&2
            die "nothing listens on port $2 in $1"
        fi
        sleep 1
    done
    ok "$1 listens on port $2 ($((SECONDS - began)) s)"
}
on_cm() { docker exec "spark-cm" "$@"; }
as_user() { docker exec -i -u submituser -w /home/submituser spark-cm "$@"; }

# The owner
desktop_idle() { docker exec spark-desktop sh -c "echo $1 > /idle"; } # milliseconds
gpu_procs() { host "echo '$1' > /host/run/htc-ep/test-gpu-pids"; }
owner_paused() { host "echo 'OwnerPaused = $1' > /host/run/htc-zygote/host/owner"; }

# The pool
slots() { [[ -n $(on_cm condor_status -constraint "$1" -af Name) ]]; }
submit() { # name, submit lines; prints the cluster
    { cat <<SUB
output = $1.out
error = $1.err
log = $1.log
request_cpus = 1
request_memory = 200MB
request_disk = 200MB
should_transfer_files = yes
when_to_transfer_output = on_exit
$2
queue
SUB
    } | as_user bash -c "cat > $1.sub && condor_submit -terse $1.sub" | sed 's/\..*//'
}
job() { on_cm bash -c "condor_q $1 -af $2; condor_history $1 -limit 1 -af $2" | head -1; }
job_is() { [[ $(job "$1" "$2") == "$3" ]]; }
runs='request_gpus = 1
+is_resumable = true'
# grep -q would leave early, and the command before it would fail.
has() { local text; text=$(cat); grep -q "$@" <<< "$text"; }
finish() { # id, what, its exit code (default 0)
    wait_for "job $1 ($2) to finish" 150 job_is "$1" JobStatus 4
    local code; code=$(job "$1" ExitCode)
    [[ $code == "${3:-0}" ]] || die "job $1 ($2) exited with $code, not ${3:-0}"
}
output() { as_user cat "$1.out"; }
said() { output "$1" | has -xF "$2" || { output "$1" >&2; die "job $1 did not say: $2"; }; }

render() { # more -set options; the whole configuration of this test
    "$work/htc-release" render -set CONDOR_HOST=$cm -set StartIdleTime=60 -set RESERVED_MEMORY=1024 -set RESERVED_DISK=1024 \
        -set StartFreeMemory=2048 -set EvictFreeMemory=1500 -set HurryFreeMemory=1200 -set KillFreeMemory=1000 "$@" > "$rendered"
}

step "Images, a registry and a release"
(cd "$zygote" && go build -o "$work/htc-release" ./cmd/htc-release)
# The execution point's socket for its jobs, as htc-zygote serves it, for tests/agent
case $(docker info -f '{{.Architecture}}') in
    x86_64|amd64) goarch=amd64 ;;
    aarch64|arm64) goarch=arm64 ;;
    *) die "Docker runs on an architecture that this test does not know" ;;
esac
(cd "$zygote" && CGO_ENABLED=0 GOOS=linux GOARCH=$goarch go build -o "$work/jobsocket" ./spark/tests/jobsocket)
export SPARK_JOBSOCKET=$work/jobsocket
# shellcheck source=/dev/null
. "$top/pelican.env"
docker build -q -t spark-test-image --build-arg PELICAN_VERSION="$PELICAN_VERSION" --build-arg PELICAN_SHA256_ARM64="$PELICAN_SHA256_ARM64" \
    --build-arg PELICAN_SHA256_AMD64="$PELICAN_SHA256_AMD64" "$top" >/dev/null
docker build -q -t spark-test-desktop -f "$here/world/Dockerfile.desktop" "$here/world" >/dev/null
docker rm -f -v spark-federation spark-ep spark-cache spark-watch spark-vpn spark-guard spark-cm spark-lan spark-desktop spark-registry spark-images \
    spark-published spark-service >/dev/null 2>&1 || true
docker network rm htc-ep chtc-jobs chtc-vpn >/dev/null 2>&1 || true
docker run -d --name spark-registry -p 127.0.0.1:5099:5000 registry:2 >/dev/null
publish() { # folder, tag, build options; sets published to the image's name in the registry
    local name=localhost:5099/htc-ep-$2
    docker build -q -t "$name" "${@:3}" "$1" >/dev/null
    for _ in 1 2 3 4 5; do docker push -q "$name" >/dev/null 2>&1 && break; sleep 1; done
    published=$(docker image inspect -f '{{range .RepoDigests}}{{println .}}{{end}}' "$name" | grep "^$name@" | head -1)
}
publish "$here/image" test --build-arg IMAGE=spark-test-image; image=$published
"$top/tools/release" --image "$image" --version test --epoch 1 "$work/release"
"$top/tools/release" --vpn --image "$image" --version test --epoch 1 "$work/release-vpn"
"$work/htc-release" check "$work/release"
"$work/htc-release" check "$work/release-vpn"
ok "both releases are well formed"

step "The world: a pool, an internet, a local network and an owner"
cat > "$work/cm.conf" <<CONF
CONDOR_HOST = $cm
NETWORK_INTERFACE = $cm
TRUST_DOMAIN = $cm
UID_DOMAIN = $cm
DAEMON_LIST = MASTER, COLLECTOR, NEGOTIATOR, SCHEDD
SEC_DEFAULT_AUTHENTICATION_METHODS = FS, IDTOKENS
ALLOW_ADVERTISE_STARTD = EP@$cm/*
ALLOW_DAEMON = condor@*/* root@*/* condor@password/*
ALLOW_WRITE = */*
ALLOW_ADMINISTRATOR = root@*/* condor@*/*
NEGOTIATOR_INTERVAL = 5
NEGOTIATOR_CYCLE_DELAY = 2
SCHEDD_INTERVAL = 5
NUM_CPUS = 1
CONF
# Names are looked up at an address where nothing listens: an answer that never
# comes would hold HTCondor up for minutes, and python's http.server between
# binding its port and listening on it.
docker run -d --name spark-cm --hostname spark-cm --network none --dns 127.0.0.1 --privileged -e CONDOR_HOST=$cm \
    -v "$work/cm.conf:/root/config/99-cm.conf:ro" --entrypoint bash $base -c \
    'until [ -e /sys/class/net/eth0 ]; do sleep 0.2; done; sleep 1; exec /start.sh' >/dev/null
docker run -d --name spark-lan --hostname spark-lan --network none --dns 127.0.0.1 --privileged --entrypoint sleep spark-test-desktop infinity >/dev/null
docker run -d --name spark-desktop --network none spark-test-desktop bash -c \
    'setpriv --reuid 1000 --regid 1000 --clear-groups dbus-daemon --session --address=unix:path=/run/user/1000/bus --fork
     exec setpriv --reuid 1000 --regid 1000 --clear-groups gnome-shell' >/dev/null
host "
    rm -f /host/run/htc-zygote/host/owner /host/run/htc-ep/* /host/run/htc-ccb/* 2>/dev/null
    wire() { # our end, its pid, our address, its address
        ip link del \$1 2>/dev/null || true
        ip link add \$1 type veth peer name eth0 netns \$2
        ip addr add \$3 dev \$1; ip link set \$1 up
        nsenter -t \$2 -n ip addr add \$4 dev eth0; nsenter -t \$2 -n ip link set eth0 up; nsenter -t \$2 -n ip link set lo up
        nsenter -t \$2 -n ip route add default via \${3%/*}
    }
    nsenter -t $(pid spark-cm) -n ip addr add $cm/32 dev lo
    wire spark-cm0 $(pid spark-cm) 10.255.77.1/30 10.255.77.2/30
    ip route replace $cm via 10.255.77.2
    wire spark-lan0 $(pid spark-lan) ${lan%.*}.1/24 $lan/24
    mkdir -p /host/run/htc-ep /host/run/htc-zygote/host /host/run/systemd/sessions
    printf 'UID=1000\nUSER=owner\nACTIVE=1\nSTATE=active\nTYPE=wayland\nCLASS=user\n' > /host/run/systemd/sessions/spark-test"
docker exec -d spark-cm sh -c 'mkdir -p /srv/www; echo hello from the internet > /srv/www/index.html; cd /srv/www; exec python3 -u -m http.server 80 > /internet.log 2>&1'
docker exec -d spark-lan sh -c 'mkdir -p /srv/www; echo private > /srv/www/index.html; cd /srv/www; exec python3 -u -m http.server 80 > /lan.log 2>&1'
docker cp -q "$here/world/registry" spark-cm:/registry
docker exec -d spark-cm sh -c "exec /registry $lan > /registry.log 2>&1"
docker run -d --name spark-published -p 5098:80 spark-test-desktop python3 -m http.server 80 >/dev/null
docker run -d --name spark-service --network host spark-test-desktop python3 -m http.server 5097 >/dev/null
docker run -d --name spark-images --network container:spark-cm registry:2 >/dev/null
serving spark-cm 80 /internet.log
serving spark-lan 80 /lan.log
serving spark-cm 5001 /registry.log
serving spark-published 80
serving spark-service 5097
serving spark-images 5000
docker pull -q alpine:3.22 >/dev/null
docker save alpine:3.22 > "$work/alpine.tar"
docker run --rm -i --network container:spark-cm --entrypoint sh "$image" -c \
    "cat > /a.tar; skopeo copy -q docker-archive:/a.tar docker://$cm:5000/alpine:3.22" < "$work/alpine.tar"
wait_for "the collector" 60 on_cm condor_status -collector
on_cm bash -c 'id submituser >/dev/null 2>&1 || useradd -m submituser'
docker run --rm -i --privileged --entrypoint sh "$image" -c \
    'cat > /a.tar; apptainer -s build /a.sif docker-archive:/a.tar >&2; cat /a.sif' < "$work/alpine.tar" > "$work/alpine.sif" 2>"$work/sif.log" ||
    { cat "$work/sif.log"; die "could not build a .sif image"; }
as_user sh -c 'cat > alpine.sif' < "$work/alpine.sif"
on_cm condor_token_create -identity "EP@$cm" -authz ADVERTISE_STARTD > "$work/token"
[[ -s $work/token ]] || die "no token"

up() { agent up "$rendered" "$@" --token "$work/token" --no-gpu; }
attached() { on_cm condor_status -constraint PartitionableSlot -af JobNetwork | has -x "$1"; }

step "The machine joins once everything says it may"
render "$work/release"
up
wait_for "the firewall to be in place" 20 docker exec spark-ep test -s /run/htc-ep/guard
wait_for "the slot in the pool" 120 slots 'PartitionableSlot && GPUs == 1'
on_cm condor_status -constraint PartitionableSlot -af:l Name AuthenticatedIdentity Memory HasSIF SifMethod JobNetwork
slots "AuthenticatedIdentity == \"EP@$cm\"" || die "wrong identity"
slots 'regexp("ccbid", MyAddress, "i")' || die "not reachable through CCB"
slots 'IsDesktop && BackfillSlot' || die "IsDesktop or BackfillSlot is missing"
sif_method=$(on_cm condor_status -constraint PartitionableSlot -af SifMethod)
echo "   .sif images: $sif_method"
if [[ $sif_method != fuse ]]; then skip "mounting a .sif image with FUSE"; fi
if [[ $(host 'if [ -d /host/sys/kernel/security/apparmor ]; then echo yes; fi') == yes ]]; then
    docker inspect -f '{{.AppArmorProfile}}' spark-ep spark-watch | grep -c '^htc-ep' | has -x 2 || die "AppArmor profiles are not in use"
    ok "AppArmor profiles are in use"
else
    skip "the AppArmor profiles: this kernel has no AppArmor"
fi
plain=$(submit plain "executable = /bin/true
transfer_executable = false
request_gpus = 1")
cat > "$work/probe.sh" <<'PROBE'
#!/bin/sh
# What a job can see and reach
. /etc/os-release; echo "os=$ID uid=$(id -u) args=$*"
echo "gpu=$CUDA_VISIBLE_DEVICES"
reach() { # name, address, port
    if command -v bash >/dev/null; then timeout 2 bash -c "</dev/tcp/$2/$3" 2>/dev/null; else nc -w 2 -z "$2" "$3" 2>/dev/null </dev/null; fi &&
        echo "reach $1: yes" || echo "reach $1: no"
}
reach internet 25.1.2.3 80
reach name web.test 80
reach neighbour 26.7.8.50 80
reach host $(sed -n 1p hosts) 5097
reach published $(sed -n 1p hosts) 5098
reach gateway $(sed -n 2p hosts) 5097
reach ep $(sed -n 3p hosts) 9618
grep '^Cap' /proc/self/status | tr -d '\t' | sort | tr '\n' ' '; echo
echo "nnp=$(sed -n 's/^NoNewPrivs:[[:space:]]*//p' /proc/self/status)"
# Some kernels put these tunnels in every network namespace.
echo "interfaces=$(sed -n 's/^ *\([^:]*\):.*/\1/p' /proc/net/dev | grep -vE '^(erspan|gre|gretap|ip6_vti|ip6gre|ip6tnl|ip_vti|sit|tunl)0$' | sort | tr '\n' ' ')"
ps -o comm 2>/dev/null | sort -u | tr '\n' ' '; echo "<- processes"
echo "pids=$(ls -d /proc/[0-9]* | wc -l | awk '{print ($1 < 40) ? "few" : "many"}')"
for f in /var/run/docker.sock /run/docker.sock /etc/condor/tokens.d/pool /run/htc-ep/guard /host/cgroup/cgroup.procs /secret /mnt/hostname /run/htc-ccb; do
    if [ -r "$f" ]; then echo "LEAK $f"; fi
done
echo "sandboxes=$(ls /var/lib/htc-ep/execute | wc -l)"
ln -s /etc/condor/tokens.d/pool token-link; ln -s /proc/1/environ environ-link
echo the end
PROBE
as_user sh -c 'cat > probe.sh; chmod 755 probe.sh' < "$work/probe.sh"
net_hosts() { # addresses a job should not reach: the host's own, its bridges' and the execution point's
    { host "ip -4 route get 1.1.1.1 | sed -n 's/.* src \([0-9.]*\).*/\1/p'"
      docker network inspect -f '{{range .IPAM.Config}}{{.Gateway}}{{end}}' "${1:-chtc-jobs}"
      docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' spark-ep; } | as_user sh -c 'cat > hosts'
}
net_hosts
control() { # what, network, address, port: something listens there, when no rules are in the way
    docker run --rm --network "$2" spark-test-desktop nc -w 2 -z "$3" "$4" && return
    docker run --rm --network "$2" spark-test-desktop sh -c "ip -4 route; nc -v -w 2 -z $3 $4" 2>&1 | sed 's/^/   from the container: /' >&2 || true
    host "set +e; sysctl net.ipv4.ip_forward net.ipv4.conf.all.rp_filter; ip -4 route; nc -v -w 2 -z $3 $4 2>&1
          nft list ruleset 2>&1" 2>&1 | sed 's/^/   host: /' >&2 || true
    if [[ $1 == neighbour ]]; then
        docker exec spark-lan sh -c 'ip -4 addr; ip -4 route; ss -ltn; cat /lan.log' 2>&1 | sed 's/^/   neighbour: /' >&2 || true
    fi
    die "the test's $1 does not answer"
}
read -r -d '' at_host at_gateway at_ep <<< "$(as_user cat hosts | tr '\n' ' ')" || true
control neighbour bridge $lan 80
control "service on the host" bridge "$at_host" 5097
control "published port" bridge "$at_host" 5098
control "gateway" host "$at_gateway" 5097
control "execution point" host "$at_ep" 9618
probe="executable = probe.sh
arguments = \"'a b' c\"
transfer_input_files = hosts
transfer_output_files = \"\"
$runs"
contained() { # name, os
    output "$1" | sed 's/^/   | /'
    said "$1" 'nnp=1'; said "$1" 'sandboxes=1'; said "$1" 'pids=few'; said "$1" 'the end'
    output "$1" | has -x "os=$2 uid=19000000[0-9][0-9] args=a b c" || die "job $1 is not a slot user, or not in $2"
    output "$1" | has '^Cap[A-Za-z]*:0' || die "job $1 did not show its capabilities"
    output "$1" | has '^Cap.*:0*[1-9a-f]' && die "job $1 has capabilities"
    output "$1" | has LEAK && die "job $1 saw something it should not"
    for where in neighbour host published gateway ep; do said "$1" "reach $where: no"; done
}

step "Jobs: plain, Docker and .sif, each in its own container"
a=$(submit default "$probe")
b=$(submit docker "universe = docker
docker_image = $cm:5000/alpine:3.22
$probe")
c=$(submit container "universe = container
container_image = docker://$cm:5000/alpine:3.22
$probe")
d=$(submit sif "universe = container
container_image = alpine.sif
$probe")
sleep 15
job_is "$a" JobStatus 1 || die "a job started before anybody said that the machine is free"
gpu_procs ''; owner_paused False
finish "$a" plain; contained default almalinux; said default "reach internet: yes"
finish "$b" Docker; contained docker alpine; said docker "reach internet: yes"
finish "$c" container; contained container alpine; said container "reach internet: yes"
finish "$d" .sif; contained sif alpine; said sif "reach internet: yes"
job_is "$plain" JobStatus 1 || die "a job without is_resumable ran"
ok "a job that cannot be interrupted stayed idle"

step "Jobs' containers go through the execution point's own socket"
refusals() { docker logs spark-jobsocket-ep 2>&1 | grep '^refused' || true; }
if [[ -n $(refusals) ]]; then
    refusals | sed 's/^/   socket: /' >&2
    die "requests that HTCondor needs were refused"
fi
docker inspect -f '{{range .Mounts}}{{println .Source}}{{end}}' spark-ep | has -x /var/run/docker.sock &&
    die "the execution point has the host's Docker socket"
docker exec spark-ep readlink /var/run/docker.sock | has -x /run/htc-zygote-docker/docker.sock ||
    die "/var/run/docker.sock is not the socket for jobs"
docker exec -u condor spark-ep docker info >/dev/null || die "the condor user cannot reach Docker"
in_ep() { # method, path, [JSON body]: the status of a request on the socket, from inside the execution point
    docker exec spark-ep curl -s -o /dev/null -w '%{http_code}' --unix-socket /var/run/docker.sock -X "$1" \
        ${3:+-H 'Content-Type: application/json' -d "$3"} "http://docker/v1.45$2"
}
job_image=$(docker images --format '{{.Repository}}:{{.Tag}}' | grep -m1 '^chtc-job/') || die "no job's image is on the host"
for body in "{\"Image\":\"$job_image\",\"HostConfig\":{\"Privileged\":true}}" \
            "{\"Image\":\"$job_image\",\"User\":\"1900000001:1900000001\",\"HostConfig\":{\"NetworkMode\":\"none\",\"Binds\":[\"/:/host\"]}}" \
            '{"Image":"busybox","User":"1900000001:1900000001","HostConfig":{"NetworkMode":"host"}}'; do
    code=$(in_ep POST /containers/create "$body")
    [[ $code == 403 ]] || die "containers/create $body: $code, not 403"
done
refusals | has 'containers/create' || die "the refusals were not reported"
[[ $(in_ep POST /containers/spark-guard/kill) == 404 ]] || die "a container that is not a job's can be found"
[[ $(in_ep GET /containers/spark-guard/json) == 404 ]] || die "a container that is not a job's can be seen"
docker exec spark-ep curl -s --unix-socket /var/run/docker.sock 'http://docker/containers/json?all=1' | has spark- &&
    die "containers that are not jobs' are listed"
docker inspect -f '{{.State.Running}}' spark-guard | has -x true || die "the guard was touched"
ok "only what jobs need reaches Docker"

step "Jobs that ask for more than they may have"
hostile=$(submit hostile "universe = docker
docker_image = $cm:5000/alpine:3.22
docker_network_type = host
+MountUnderScratch = \"/../../../../../../etc:/mnt /secret\"
+PreCmd = \"/bin/sh\"
+PreArgs = \"-c 'touch /tmp/pre'\"
+PostCmd = \"/bin/sh\"
+ToolDaemonCmd = \"/bin/sh\"
+ToolDaemonArgs = \"-c 'touch /tmp/tool'\"
+DockerVolumes = \"/:/secret\"
+StarterAllowPreAndPost = true
+HookKeyword = \"NONE\"
+Evil = \"x\\nDockerNetworkType = \\\"host\\\"\\nWantDocker = False\"
environment = \"NVIDIA_VISIBLE_DEVICES=all DOCKER_HOST=tcp://$lan:1 LD_PRELOAD=/x PYTHONPATH=.\"
$probe")
finish "$hostile" hostile; contained hostile alpine
output hostile | has '^interfaces=eth0 lo' || die "the hostile job has the host's interfaces"
docker exec spark-ep sh -c 'ls /tmp/pre /tmp/tool 2>/dev/null' && die "a job ran a command in the execution point's container"
held() { # name, submit lines, reason
    local id; id=$(submit "$1" "$2"); wait_for "job $id ($1) to be held" 90 job_is "$id" JobStatus 5
    job "$id" HoldReason | sed 's/^/   | /'
    job "$id" HoldReason | has "$3" || die "held for another reason"
    on_cm condor_rm "$id" >/dev/null
}
sh_job="executable = /bin/sh
transfer_executable = false
$runs"
held option "universe = docker
docker_image = alpine
+DockerImage = \"--privileged=true@x\"
$sh_job" 'not the name of an image'
held expression "universe = docker
docker_image = alpine
+DockerImage = strcat(\"al\", \"pine\")
$sh_job" 'not the name of an image'
held near "universe = docker
docker_image = $lan:80/x/y:1
$sh_job" 'private or local network'
held realm "universe = docker
docker_image = $cm:5001/x/y:1
$sh_job" 'Cannot pull image'
docker exec spark-lan grep -q GET /lan.log && die "downloading an image reached the local network"
ok "nothing reached the local network"
ports=$(submit ports "universe = docker
docker_image = $cm:5000/alpine:3.22
container_service_names = web
web_container_port = 80
$sh_job")

step "HTCondor reads a job's files as that job, in a container with no one else's processes"
links=$(submit links "executable = /bin/sh
transfer_executable = false
arguments = \"-c 'ln -s /etc/condor/tokens.d/pool t'\"
transfer_output_files = t
$runs")
wait_for "job $links (token link) to be held" 90 job_is "$links" JobStatus 5
job "$links" HoldReason | has -i 'permission denied' || { job "$links" HoldReason; die "held for another reason"; }
url=$(submit url "executable = /bin/true
transfer_executable = false
transfer_input_files = file:///etc/condor/tokens.d/pool
$runs")
wait_for "job $url (token URL) to be held" 90 job_is "$url" JobStatus 5
proc=$(submit proc "executable = /bin/cat
transfer_executable = false
arguments = cmdline
transfer_input_files = file:///proc/1/cmdline
$runs")
finish "$proc" "process 1"
output proc | tr '\0' ' ' | has 'htc-ep/ep' || die "process 1 is not the execution point's own"
ok "the pool token was unreadable, and process 1 is the execution point's"
job_is "$ports" JobStatus 1 || die "a job that publishes a port ran"
on_cm condor_rm "$links" "$url" "$ports" >/dev/null

step "What is written to standard output"
logged() { # component, pattern
    for _ in 1 2 3 4 5 6 7 8 9 10; do
        docker logs "spark-$1" > "$work/log" 2>&1
        ! grep -qE "$2" "$work/log" || return 0
        sleep 2
    done
    die "spark-$1 did not write a line like: $2"
}
private() { # nothing of a job's, and not the token
    for name in guard watch vpn cache ep; do docker logs "spark-$name" 2>/dev/null || true; done > "$work/logs" 2>&1
    grep -nE 'MARK-|reach internet' "$work/logs" && die "something of a job's was written"
    tr -d '\n' < "$work/token" | tail -c 30 > "$work/token-end"
    grep -nFf "$work/token-end" "$work/logs" && die "the token was written"
    ok "nothing of the jobs' and no token in $(wc -l < "$work/logs" | tr -d ' ') lines"
}
as_user sh -c 'echo MARK-file > marked.txt'
marks='transfer_input_files = marked.txt
environment = "MARK=MARK-variable MARK2=MARK-'"'"'a b'"'"'"
+Note = "MARK-attribute"
'$runs
marked=$(submit marked "executable = /bin/sh
transfer_executable = false
arguments = \"-c 'cat marked.txt; echo MARK-output; echo MARK-error >&2; exit 7'\"
$marks")
broken=$(submit broken "universe = docker
docker_image = $cm:5000/alpine:3.22
executable = /nothing/here
transfer_executable = false
arguments = MARK-argument
$marks")
finish "$marked" "that writes" 7
finish "$broken" "that names a missing program" 127
sleep 5
for daemon in master shared_port startd 'starter slot1_1'; do logged ep "^$daemon: ../../.. "; done
logged ep "^container: .* job $marked.0 slot1_1: exit code 7 after [0-9]+ s; image "
logged ep "^container: .* job $broken.0 slot1_1: exit code 127 after "
logged ep "^container: .* image $cm:5000/alpine:3.22 downloaded in "
logged ep '^policy: .* jobs must leave: .*jobs are paused'
logged ep '^policy: .* jobs may start: idle for '
logged guard '^guard: rules loaded'
logged watch '^watch: the owner is (here|away)'
private
docker logs spark-ep 2>&1 | grep -E '^(policy|container): ' | tail -4 | sed 's/^/   | /'

step "Every reason to leave"
long=$(submit long "executable = /bin/sleep
transfer_executable = false
arguments = 3600
$runs")
containers() { docker ps -q --filter label=edu.wisc.chtc.htc-ep.job=true; }
on_the_machine() { job_is "$long" JobStatus 2 && [[ -n $(containers) ]]; }
left() { job_is "$long" JobStatus 1 && [[ -z $(containers) ]]; }
comes() { wait_for "the job to start" 120 on_the_machine; sleep 3; }
leaves() { wait_for "the job to leave: $1" "$2" left; }
ep_report() { docker exec spark-ep /usr/local/lib/htc-ep/ep report; }
gpu_procs ''
comes
ep_report | grep -qE '^CpusBusy = [1-9]' || die "the report shows no running job: $(ep_report)"
[[ $(host 'cat /host/sys/fs/cgroup/htc.slice/htc-jobs.slice/*/cgroup.procs | wc -l') -ge 1 ]] || die "the job is not under htc.slice"
desktop_idle 1000; leaves "a key was pressed" 60
ep_report | grep -q '^JobsBlockedBy = "owner' || die "the report does not say that the owner is here: $(ep_report)"
ep_report | grep -qE '^JobsCut = [1-9]' || die "the report does not count the job that the owner cut short: $(ep_report)"
ok "ep report says what jobs have, why none may start, and that one was cut short"
desktop_idle 5000000; comes
gpu_procs "$(pid spark-desktop)"; leaves "the owner uses the GPU" 60
sleep 15; left || die "a job started while the owner was using the GPU"
gpu_procs ''; comes
owner_paused True; leaves "the owner paused the machine" 60; owner_paused False; comes
host 'rm /host/run/htc-zygote/host/owner'; leaves "nobody says whether the machine is paused" 60; owner_paused False; comes
on_cm condor_rm "$long" >/dev/null
long=$(submit long "executable = /bin/sh
transfer_executable = false
arguments = \"-c 'trap \"\"sleep 10; exit 9\"\" TERM; sleep 3600 & wait'\"
$runs")
comes; owner_paused True; leaves "it has time to save its work" 60
logged ep "^container: .* job $long.0 slot1_1: exit code 9 after "
docker logs spark-ep 2>&1 | grep -E "\[$long\.0\].*(Failed to vacate|not responding to the request)" && die "the job was killed without a warning"
ok "it had its ten seconds"
owner_paused False; comes
docker stop -t 0 spark-desktop >/dev/null; leaves "the desktop does not answer" 60
docker start spark-desktop >/dev/null; desktop_idle 5000000; comes
# shellcheck disable=SC2016
host 'mkdir -p /tmp/pts; mount --bind /host/dev/pts /tmp/pts; python3 -c "
import os, fcntl, struct, termios, time
m = os.open(\"/tmp/pts/ptmx\", os.O_RDWR | os.O_NOCTTY)
fcntl.ioctl(m, 0x40045431, struct.pack(\"i\", 0))
n = struct.unpack(\"I\", fcntl.ioctl(m, 0x80045430, bytes(4)))[0]
s = os.open(f\"/tmp/pts/{n}\", os.O_RDWR | os.O_NOCTTY)
os.utime(f\"/tmp/pts/{n}\")
time.sleep(25)"'
leaves "somebody typed in a terminal" 60; comes
docker kill spark-watch >/dev/null; leaves "nobody is watching" 120; up; comes
host 'nft list table inet htc_ep' | has 'chtc-jobs0' || die "no rules"
agent stop "$rendered" guard
host 'nft list table inet htc_ep' | has 'chtc-jobs0' || die "the rules went away with the guard"
ok "the rules outlive the guard"
leaves "the guard stopped" 120; up; comes
render -set RESERVED_DISK=90000000 "$work/release"; agent configure "$rendered" ep
leaves "the disk is full" 60; render "$work/release"; agent configure "$rendered" ep; comes
render -set EvictFreeMemory=100000000 "$work/release"; agent configure "$rendered" ep
leaves "memory is short" 60; render "$work/release"; agent configure "$rendered" ep; comes

step "Memory runs out: jobs are killed without Docker, and queued again at once"
startd=$(docker exec spark-ep pgrep -x condor_startd)
starts=$(job "$long" NumShadowStarts)
again() { [[ $(job "$long" NumShadowStarts) -gt $starts ]] && on_the_machine; }
daemon=$(host 'pgrep -o dockerd')
ep_pid=$(pid spark-ep)
began=$SECONDS
# Docker is stopped meanwhile, as if it were too busy to answer. evict takes
# the floor from the limits that ep keeps in its container.
host "lim=/proc/$ep_pid/root/run/htc-ep-local/limits
    cp \$lim \$lim.good; echo 'KILL_FREE_MB = 100000000' > \$lim.new
    kill -STOP $daemon; mv \$lim.new \$lim; sleep 3
    echo \"   processes left in jobs' containers: \$(cat /host/sys/fs/cgroup/htc.slice/htc-jobs.slice/*/cgroup.procs 2>/dev/null | wc -l)\"
    mv \$lim.good \$lim; kill -CONT $daemon" | tee "$work/killed"
grep -q ': 0$' "$work/killed" || die "a job's container survived"
wait_for "the job to be queued again and restarted" 120 again
echo "   took $((SECONDS - began)) s"
[[ $(docker exec spark-ep pgrep -x condor_startd) == "$startd" ]] || die "the startd did not survive"
logged ep '^memory: .* MB of memory left; killed '
docker logs spark-ep 2>&1 | grep '^memory: ' | tail -1 | sed 's/^/   | /'

step "Draining"
docker exec spark-ep /usr/local/lib/htc-ep/ep drain
again=$(docker exec spark-ep /usr/local/lib/htc-ep/ep drain 2>&1)   # again, as htc-zygote may
[[ -z $again ]] || die "draining twice: $again"
wait_for "the slots to say that they drain" 60 slots 'Draining =?= True'
sleep 20
on_the_machine || die "draining evicted the job"
left=$(on_cm condor_status -constraint 'DynamicSlot =?= True' -af MaxJobRetirementTime)
if ! [[ $left =~ ^[0-9]+$ ]] || ((left <= 14000)); then die "a draining job has $left s of retirement"; fi
ok "the slots drain, and the job may stay ${left} s from its start"
docker exec spark-ep /usr/local/lib/htc-ep/ep idle && die "idle with a job running"
next=$(submit next "executable = /bin/true
transfer_executable = false
$runs")
on_cm condor_rm "$long" >/dev/null
wait_for "the machine to be idle" 60 docker exec spark-ep /usr/local/lib/htc-ep/ep idle
sleep 15; job_is "$next" JobStatus 1 || die "a job started while draining"
agent stop "$rendered" ep; up
finish "$next" "after the container was replaced"

step "Stopped while it drains, the execution point vacates its job"
long=$(submit long "executable = /bin/sleep
transfer_executable = false
arguments = 3600
$runs")
comes
docker exec spark-ep /usr/local/lib/htc-ep/ep drain
wait_for "the slots to say that they drain" 60 slots 'Draining =?= True'
logged ep '^ep: HTCondor drains the machine$'
began=$SECONDS
agent stop "$rendered" ep
# Killed when the stop ran out, the job would stay running at the access point.
wait_for "the job to be back in the queue" 30 left
((SECONDS - began < 85)) || die "the execution point took $((SECONDS - began)) s to stop"
on_cm condor_rm "$long" >/dev/null
up

step "The execution point is killed: its job goes, and the next one takes work"
long=$(submit long "executable = /bin/sleep
transfer_executable = false
arguments = 3600
$runs")
comes
agent stop "$rendered" ep --kill
[[ -z $(docker ps -aq --filter label=edu.wisc.chtc.htc-ep.job=true) ]] || die "a job outlived the execution point"
on_cm condor_rm "$long" >/dev/null
up
next=$(submit next "executable = /bin/true
transfer_executable = false
$runs")
finish "$next" "on the new execution point"

step "The Pelican cache"
logged cache '^cache: off$'
docker run -d --name spark-federation --network container:spark-cm -v "$here/federation:/federation:ro" "$image" /federation/start $cm >/dev/null
from_federation() { docker exec spark-cm curl -skfL "https://$cm:8444/public/hello"; }
wait_for "a federation" 60 from_federation
offered() { on_cm condor_status -constraint PartitionableSlot -af 'int(TotalDisk / 1024)'; }
before=$(offered)
render -set HTC_EP_PELICAN_CACHE_SIZE=4096 "$work/release"
agent stop "$rendered" ep; agent stop "$rendered" cache; up
wait_for "the cache" 120 docker exec spark-cache grep -qx 'Ready = True' /run/htc-ep-cache/status
wait_for "the slot in the pool" 120 slots 'PartitionableSlot && JobsMayStart'
less=$((before - $(offered)))
if ((less < 3500 || less > 6000)); then die "the machine offers $less MB less than without the cache of 4096 MB"; fi
ok "the machine offers $less MB less"
cat > "$work/cached.sh" <<'CACHED'
#!/bin/sh
cat hello
sock=${HTC_EP_PELICAN_CACHE#unix://}; sock=${sock%,+}
if [ -S "$sock" ]; then echo "socket: yes"; fi
if touch "${sock%/*}/mine" 2>/dev/null; then echo "LEAK the socket's directory"; fi
if command -v curl >/dev/null; then echo "from the socket: $(curl -s -m 20 --unix-socket "$sock" http://x/public/hello)"; fi
CACHED
as_user sh -c 'cat > cached.sh; chmod 755 cached.sh' < "$work/cached.sh"
cached="executable = cached.sh
transfer_input_files = pelican://$cm:8444/public/hello, pelican://$cm:8444/public/model/weights
$runs"
h=$(submit cached "$cached")
i=$(submit cachedocker "universe = docker
docker_image = $cm:5000/alpine:3.22
$cached")
j=$(submit cachedsif "universe = container
container_image = alpine.sif
$cached")
finish "$h" "with an object"; finish "$i" "with an object, Docker"; finish "$j" "with an object, .sif"
for out in cached cachedocker cachedsif; do
    said $out hello; said $out "socket: yes"
    output $out | has LEAK && die "job $out can write next to the socket"
done
said cached "from the socket: hello"
# Only HTCondor's plugin downloads this one: the jobs' own client asks for /public/hello.
docker exec spark-cache curl -sf -o /dev/null -H 'Cache-Control: only-if-cached' --unix-socket /run/htc-ep-cache/pelican.sock \
    http://x/public/model/weights || die "the cache does not have what HTCondor's plugin downloaded"
ok "HTCondor's plugin downloaded through the cache"
docker kill spark-cache >/dev/null
k=$(submit uncached "executable = /bin/cat
transfer_executable = false
arguments = hello
transfer_input_files = pelican://$cm:8444/public/hello
$runs")
finish "$k" "without the cache"; said uncached hello
docker rm -f spark-federation >/dev/null

step "HTC_EP_JOB_NETWORK = none"
render -set HTC_EP_JOB_NETWORK=none "$work/release"
agent stop "$rendered" ep; up
wait_for "the slot to say so" 120 attached none
net_hosts
e=$(submit alone "universe = docker
docker_image = $cm:5000/alpine:3.22
docker_network_type = host
$probe")
finish "$e" "with no network"; contained alone alpine
said alone "reach internet: no"; said alone "interfaces=lo "

step "HTC_EP_JOB_NETWORK = vpn, with a VPN that fails: no job falls back to another network"
agent down "$rendered"
render -set CCB_OUTBOUND_NEXT_HOP=wss://$cm/ccb/tunnel "$work/release-vpn"
host 'mkdir -p /host/run/htc-ep; echo > /host/run/htc-ep/test-gpu-pids'
up guard watch vpn ep   # the cache's network would fail it
fallback=$(submit fallback "universe = docker
docker_image = $cm:5000/alpine:3.22
$probe")
sleep 60
job_is "$fallback" JobStatus 4 && die "a job ran without its VPN"
[[ $(docker network inspect -f '{{len .Containers}}' chtc-vpn) == 0 ]] || die "a container is on the broken network"
docker logs spark-ep 2>&1 | grep -v '^+' | tail -3 | sed 's/^/   | /'
slots 'JobNetwork == "vpn"' && die "the machine joined the pool without its VPN"
ok "the machine did not join the pool"
on_cm condor_rm "$fallback" >/dev/null || true
agent down "$rendered"

step "HTC_EP_JOB_NETWORK = vpn, with a real broker at each end"
if [[ -z ${CCB:-} ]]; then
    skip "the VPN, because CCB does not say where htc-ccb and htc-ccb-vpn are"
    echo "PASS"
    exit
fi
mkdir "$work/vpn"
cp "$CCB/htc-ccb" "$CCB/htc-ccb-vpn" "$work/vpn"
on_cm sh -c "cd /tmp; openssl req -x509 -newkey rsa:3072 -nodes -days 2 -subj /CN=$cm -addext subjectAltName=IP:$cm \\
    -keyout exit.key -out exit.crt 2>/dev/null; chown condor exit.key; cat exit.crt" > "$work/vpn/exit.crt"
cat > "$work/vpn/Dockerfile" <<DOCKERFILE
FROM $image
COPY htc-ccb htc-ccb-vpn /usr/local/bin/
COPY exit.crt /etc/condor/exit.crt
RUN printf 'CCB_CARRIER_CA_FILE = /etc/condor/exit.crt\\nCCB_VPN_DNS = $cm\\n' >> /etc/condor/config.d/99-test.conf
DOCKERFILE
publish "$work/vpn" vpn; with_vpn=$published
docker cp -q "$CCB/htc-ccb" spark-cm:/usr/local/bin/htc-ccb
docker cp -q "$here/world/dns" spark-cm:/dns
docker exec -d spark-cm sh -c "exec /dns $cm > /tmp/dns.out 2>&1"
serving spark-cm 53 /tmp/dns.out
as_root_file() { docker exec -i spark-cm sh -c "cat > $1"; }
as_root_file /etc/condor/config.d/99-exit.conf <<CONF
CCB_CARRIER_LISTEN = wss://0.0.0.0:443/ccb/tunnel
CCB_CARRIER_TLS_CERT = /tmp/exit.crt
CCB_CARRIER_TLS_KEY = /tmp/exit.key
CCB_OUTBOUND_PROXY = True
CCB_OUTBOUND_TARGET_ALLOWLIST = $cm
CCB_VPN_EXIT = True
CCB_VPN_TARGET_ALLOWLIST = $cm
CCB_VPN_ALLOW = EP@$cm/*
CCB.ALLOW_DAEMON = EP@$cm/*
CCB_LOG = /var/log/condor/ExitLog
# Under the pool's condor_master, its CEDAR goes through the shared port.
CCB = /usr/local/bin/htc-ccb
DAEMON_LIST = \$(DAEMON_LIST), CCB
DC_DAEMON_LIST = +CCB
CONF
on_cm condor_reconfig -daemon master >/dev/null
exit_broker() {
    on_cm condor_on -daemon CCB >/dev/null
    serving spark-cm 443 /var/log/condor/ExitLog
}
exit_broker
"$top/tools/release" --vpn --image "$with_vpn" --version test --epoch 1 "$work/release-real"
render -set CCB_OUTBOUND_NEXT_HOP=wss://$cm/ccb/tunnel "$work/release-real"
up
wait_for "the slot in the pool" 120 attached vpn
[[ $(docker inspect -f '{{range $net, $v := .NetworkSettings.Networks}}{{$net}} {{end}}' spark-cache) == "chtc-vpn " ]] ||
    die "the cache is not on the VPN alone"
ok "the cache is on the VPN alone"
gpu_procs ''; owner_paused False
net_hosts chtc-vpn
f=$(submit tunnel "universe = docker
docker_image = $cm:5000/alpine:3.22
docker_network_type = host
$probe")
g=$(submit tunnelsif "universe = container
container_image = alpine.sif
$probe")
finish "$f" Docker; contained tunnel alpine
finish "$g" .sif; contained tunnelsif alpine
logged ep '^ccb: .*carrier ready'; logged vpn 'container connected'; private
for out in tunnel tunnelsif; do
    said $out "reach internet: yes"; said $out "reach name: yes"; said $out "interfaces=condor0 lo "
done
long=$(submit long "executable = /bin/sleep
transfer_executable = false
arguments = 3600
$runs")
comes
docker kill spark-vpn >/dev/null; leaves "the VPN's driver stopped" 90; up; comes
on_cm condor_off -fast -daemon CCB >/dev/null
sleep 20
docker ps --filter label=edu.wisc.chtc.htc-ep.job=true --format '{{.Networks}}' | grep -vx chtc-vpn && die "a job is on another network"
ok "without its broker a job has no other network"
logged ep '^policy: .* no job may start: the VPN has no connection'
on_the_machine || die "the job had to leave"
exit_broker
wait_for "jobs to be taken again" 180 slots 'JobsMayStart'

step "USE_OUTBOUND_CCB = true: HTCondor's own connections use the tunnel too"
on_cm condor_rm "$long" >/dev/null
agent down "$rendered"
# The slot's ad stays in the pool until it expires; from here on only ads heard of later count.
since=$(on_cm date +%s)
fresh="PartitionableSlot && LastHeardFrom > $since"
# The pool takes no other connection from the machine. The broker at the other end is beside it.
host "nsenter -t $(pid spark-cm) -n nft 'add table inet direct; add chain inet direct in { type filter hook input priority 0; }
      add rule inet direct in iifname eth0 tcp dport 9618 reject with tcp reset'"
docker run --rm --network bridge spark-test-desktop nc -w 2 -z $cm 9618 && die "the pool can still be reached directly"
render -set CCB_OUTBOUND_NEXT_HOP=wss://$cm/ccb/tunnel -set USE_OUTBOUND_CCB=true "$work/release-real"
host 'mkdir -p /host/run/htc-ep /host/run/htc-zygote/host; echo > /host/run/htc-ep/test-gpu-pids; echo "OwnerPaused = False" > /host/run/htc-zygote/host/owner'
up
wait_for "the slot in the pool" 120 slots "$fresh && JobNetwork == \"vpn\""
address() { on_cm condor_status -constraint "$fresh" -af MyAddress; }
first=$(address)
[[ $first == *CCBID=$cm:9618*collector#* && $first != *CCBID=*CCBID* ]] || die "the machine is not registered with the pool's CCB: $first"
net_hosts chtc-vpn
h=$(submit outbound "universe = docker
docker_image = $cm:5000/alpine:3.22
$probe")
finish "$h" Docker; contained outbound alpine; private
ep_report | grep -q '^JobsDone = [1-9]' || die "the report does not count the job: $(ep_report)"
ep_report | has -F "\"id\":\"$h.0\"" || die "the report does not list the job: $(ep_report)"
on_cm condor_off -fast -daemon CCB >/dev/null
logged ep '^ccb: .*upstream registration dropped'
exit_broker
i=$(submit again "executable = /bin/true
transfer_executable = false
$runs")
finish "$i" "after the broker at the other end came back"
[[ $(address) == "$first" ]] || die "the machine's address has changed: $(address)"
docker exec spark-ep /usr/local/lib/htc-ep/ep drain
wait_for "the slots to say that they drain" 60 slots 'Draining =?= True'

echo "PASS"
