# The Spark release

An [htc-fleet](https://github.com/bbockelm/htc-fleet) release that lends an
NVIDIA DGX Spark, or another GB10 machine, to the
[CHTC](https://chtc.cs.wisc.edu) pool while its owner is away. Every job runs in
a Docker container of its own.

| Component | |
|---|---|
| `guard` | Keeps jobs and HTCondor off the machine and its local networks. Nothing else starts before it. |
| `watch` | Sees whether the owner is using the machine, and how much memory is free |
| `vpn` | Carries jobs' traffic through a broker (`chtc-spark-vpn` only) |
| `cache` | Keeps public objects of the [OSDF](https://osg-htc.org/services/osdf) that jobs download, if it is given disk space |
| `ep` | HTCondor's execution point |

All of them run one image, `htc-ep`. Two releases are made from it: `chtc-spark`, and
`chtc-spark-vpn`, which needs a broker. [docs/DESIGN.md](docs/DESIGN.md)
explains how the parts work together.

## What the owner should know

- Jobs start after 15 minutes without keyboard, mouse or terminal input, and
  with nothing of the owner's on the GPU.
- When the owner comes back, a job gets up to a minute to save its work and
  leave.
- No job starts while NetworkManager counts the network as metered (set so, or
  guessed, as for a phone's hotspot or a mobile broadband modem). Jobs that are
  running finish. Without NetworkManager the network is not metered.
- 24 GB of memory and 100 GB of disk are kept for the owner.
- A program of the owner's that holds the GPU, such as a model server, keeps
  jobs away for as long as it runs.
- Jobs cannot see the owner's files, processes or containers. They cannot reach
  the machine or its local network, and nothing can connect to them. With
  `HTC_EP_JOB_NETWORK = nat` they reach the internet from the owner's address.
- Jobs share the machine's kernel and GPU driver. A flaw in either could let a
  job out.

The machine needs Linux on ARM, Docker 23 or later with the NVIDIA Container
Toolkit, systemd, cgroup v2 and nftables. Jobs never reach the machine's
networks, including its own VPNs. The exceptions: the execution point reaches
the pool on port 9618 at any address, unless `USE_OUTBOUND_CCB` is on, and the
broker on its port at public
addresses or in `HTC_EP_ALLOWED_NETWORKS`; jobs and the execution point reach
`HTC_EP_ALLOWED_NETWORKS`, and the machine's name servers on port 53. A VPN is
recognised by its point-to-point interface, as tun, WireGuard and PPP
interfaces are. A VPN over an Ethernet-like (TAP) interface, such as ZeroTier
or OpenVPN's tap, and IPsec by policy are treated as the LAN: the networks the
machine is directly on through them are refused, and those behind their
gateways are reached. Jobs reach the internet only through a gateway that is not behind a
point-to-point interface: where the default route has none, they reach
nothing.

## Settings

The releases' settings are HTCondor configuration, declared in
[`release/variables.info`](release/variables.info). A profile sets them as an
execution point's configuration would:

```
FLEET_RELEASE = chtc-spark/1.2
START = $(START) && (TARGET.WantTestMachines =?= true)
StartIdleTime = 2 * $(MINUTE)
SETTABLE_ATTRS_OWNER = StartIdleTime
```

With this profile a machine's owner may set `StartIdleTime` to 2 minutes or
longer. An owner may only choose values that give the pool the same as the
profile or less; [htc-fleetd's documentation](../docs/fleetd.md#the-repository)
lists them.

| | Default | |
|---|---|---|
| `CONDOR_HOST` | `cm.chtc.wisc.edu` | The central manager |
| `START` | `$(START)` | When a job may start. The release's own conditions apply as well. |
| `HTC_EP_JOB_NETWORK` | `nat` | `nat`: the internet, but not this machine or its networks. `none`: nothing. `chtc-spark-vpn` has `vpn` and `none`, with `vpn` the default. |
| `CCB_OUTBOUND_NEXT_HOP` | | `chtc-spark-vpn` only, required: the far end of the tunnel, such as `wss://ccb.example.org/ccb/tunnel` |
| `USE_OUTBOUND_CCB` | `false` | `chtc-spark-vpn` only. `true`: HTCondor's daemons reach the pool and access points through the tunnel as well ([below](#htcondors-own-connections)). |
| `StartIdleTime` | `15 * $(MINUTE)` | Seconds without the owner before a job may start |
| `HTC_EP_LENDING_HOURS` | | When jobs may run, in the machine's time zone, such as `Mon-Fri 18:00-08:00, Sat-Sun`; empty for any hour. Outside these hours no job starts and a running job leaves. [htc-fleetd's documentation](../docs/fleetd.md#the-repository) has the syntax. |
| `DrainRetirement` | 14280 | Seconds from the start of a drain, as when the execution point is replaced, that a running job may go on; at most 14280 |
| `RESERVED_MEMORY` | 24576 | Memory, in MB, that jobs are never offered |
| `RESERVED_DISK` | 102400 | Free disk space, in MB, below which no job runs |
| `HTC_EP_PELICAN_CACHE_SIZE` | 0 | Disk space, in MB, for a cache of public OSDF objects, such as models; 0: no cache. It gets half of the space that is free above `RESERVED_DISK` if that is less, and at least 1024. In `chtc-spark-vpn` it downloads through the VPN's exit. |
| `StartFreeMemory` | 32768 | Free memory, in MB, needed before a job starts |
| `EvictFreeMemory` | 16384 | Free memory, in MB, below which the job is asked to leave |
| `HurryFreeMemory` | 10240 | Free memory, in MB, below which the startd kills the job |
| `KillFreeMemory` | 6144 | Free memory, in MB, below which jobs are killed without the startd or Docker |
| `HTC_EP_ALLOWED_NETWORKS` | | Private or local networks, or networks of the machine's VPNs, that jobs may reach anyway. The pool's `CONDOR_HOST` needs none, and the broker of `CCB_OUTBOUND_NEXT_HOP` none at a public address. |
| `HTC_EP_BLOCKED_NETWORKS` | | More networks that jobs may not reach |
| `HTC_EP_DEFAULT_IMAGE` | `docker://` the release's own image | The image for jobs that name none |

`chtc-wsl` and `chtc-wsl-vpn`, for [Windows PCs](../windows/docs/DESIGN.md), have other
defaults. There the memory is the virtual machine's, and each memory setting is at most
a share of it, whatever it is set to:

| | Default | At most |
|---|---|---|
| `RESERVED_MEMORY` | 4096 | 1/8, or 1536 if that is more |
| `StartFreeMemory` | 8192 | 1/4 |
| `EvictFreeMemory` | 1024 | 1/16 |
| `HurryFreeMemory` | 768 | 1/24 |
| `KillFreeMemory` | 512 | 1/32 |
| `RESERVED_DISK` | 8192 | |

htc-zygote writes the release's defaults, the profile's values and the machine's
own values to `condor.d/30-defaults.conf`, `40-profile.conf` and
`50-machine.conf` (and `41-` and `51-`, below); `condor_config_val -v` in the `ep` container shows which one
set a value. `90-release.conf` adds the release's own conditions to `START`.

Settings marked `reload=true` in `variables.info` (`START`, `StartIdleTime`,
`HTC_EP_LENDING_HOURS`, `DrainRetirement`, the `*FreeMemory` thresholds and the two network lists) are written to
`41-profile.conf` and `51-machine.conf`, and a change of them takes effect at
once. A change of any other setting replaces the execution point's container
once the running job has finished, or after four hours. `CONDOR_HOST` and the
network lists reach the firewall at once.

### HTCondor's own connections

With `USE_OUTBOUND_CCB = true` in `chtc-spark-vpn`, the execution point's
daemons make every connection through the tunnel: to the collector, to the
pool's CCB, and to the access points' schedds and shadows. The machine is
registered with the pool's CCB as before, so access points need no change. They
must be in the `CCB_OUTBOUND_TARGET_ALLOWLIST` of the broker at the other end
and accept connections from it. An access point that can itself be reached only
through a CCB cannot use the machine.

- The startd starts once the pool's CCB has given the machine its address.
- When the tunnel is lost, the machine registers again with the same address if
  the broker at the other end has kept its own. Otherwise it gets a new one.
- A running job that was connected to its shadow through a tunnel that was lost
  goes on, but a shadow of HTCondor 26.1 does not take its output afterwards,
  and the job runs again.
- Images, and files that a job names by URL, are still fetched directly.
- If the pool is at a private address, an execution point that is still draining
  when the setting is turned on can make no new connection to it.

## On the machine

| | |
|---|---|
| `/run/htc-ep` | What `guard` and `watch` report to `ep` |
| `/var/lib/htc-ep/execute` | Jobs' sandboxes |
| `/run/htc-ep/firewall` | A copy of the guard's report, for `cache` |
| `/run/htc-ep-cache` | The Pelican cache's socket, for jobs, and its size and use; only `cache` writes above it |
| Docker volume `htc-ep-pelican` | The objects that the Pelican cache has. Uninstalling htc-zygote removes it. |
| Docker networks `htc-ep` and `chtc-jobs` (`chtc-vpn` with the VPN) | Bridges `htc-ep0` and `chtc-jobs0` |
| nftables table `inet htc_ep` | The firewall. It stays when `guard` stops. Jobs reach only what is behind one of the machine's gateways, other than those through a point-to-point interface, so a network or VPN the machine joins is out of their reach at once. |
| AppArmor profiles `htc-ep` and `htc-ep-watch` | |

Earlier releases used `/run/chtc-spark`, `/var/lib/chtc-spark`, the
network `chtc-ep`, the table `inet chtc_spark` and the profiles `chtc-spark` and
`chtc-spark-watch`. `guard` removes the old table, and its rules also cover the
old `chtc-ep0` while the old `ep` drains. The old network goes when the old `ep`
does. The old directories are left in place and can be deleted after the
update. The old profiles stay loaded until the next reboot; uninstalling
htc-zygote does not unload them either.

After going back to an earlier release, by hand or because htc-zygote rolled
back, the earlier `guard` loads `inet chtc_spark` again but leaves
`inet htc_ep` in place, with the settings it had. Remove it with
`nft delete table inet htc_ep`, or reboot.

## What is sent to the service

htc-zygote forwards each component's standard output. That is HTCondor's daemon
logs, the firewall's and the VPN's messages, and a line for each of these: the
owner comes or goes, jobs may start, must wait or must leave and why, a job's
container ends, an image is downloaded. These name jobs, their owners, their
executables and images, and give the machine's addresses and its idle time.
The service shows the machine's owner `a user` where HTCondor names a job's
user in a known form; staff see the lines as sent.

Jobs' arguments, environments, files and output are left out, as are the token
and the query part of URLs.

## For CHTC staff

The pool token needs the identity `EP@POOL` and only the `ADVERTISE_STARTD`
authorization.

The machine advertises `IsDesktop`, `BackfillSlot`, `HasSIF`, `SifMethod`
(`fuse` or `unpacked`), `JobNetwork`, `JobsReason`, which says why it takes
jobs or does not, and `JobsBlockedBy`, the same as categories: `owner`,
`unseen`, `memory`, `disk`, `load`, `schedule`, `fault`, `vpn` and `draining`, and
`JobsBlockedReason`, the reasons of those categories that come first: a
problem, then draining, then the lending hours, then the owner. `HostUtcOffset`
is the machine's time zone, in seconds east of UTC. It runs jobs that set `+is_resumable = true` and request a
GPU, or, on a machine without a GPU, any jobs that set it. On a DGX Spark,
jobs also need `requirements = (Arch == "aarch64")` and software built for
ARM, and the GPU shares the machine's memory, so `request_memory` should cover
CPU and GPU memory together.

With `HTC_EP_PELICAN_CACHE_SIZE` set, HTCondor downloads `osdf://` and
`pelican://osg-htc.org/` URLs in `transfer_input_files` through the machine's
cache. A job whose program runs a Pelican client itself can use it as well:

```sh
PELICAN_CLIENT_PREFERREDCACHES=$HTC_EP_PELICAN_CACHE pelican object get osdf:///PATH FILE
```

`HTC_EP_PELICAN_CACHE` is set only where there is a cache and `HTC_EP_JOB_NETWORK`
is not `none`, and it is for objects
of the OSDF only: for another federation's object the cache gives the OSDF's of
the same path. Objects that need a token, and those larger than a quarter of the
cache, are downloaded without it. The machine's owner can read what is cached.

Plain, `docker` and `container` universe jobs work, the last with `docker://`
and `.sif` images. These do not work: images in private registries, images in
registries on private networks, `container_service_names`,
`condor_ssh_to_job`, `condor_chirp`, jobs' own transfer plugins, and
pre- and post-commands.

## Build and release

```sh
. ./ccb.env; . ./pelican.env
docker buildx build --platform linux/arm64,linux/amd64 --push -t ghcr.io/OWNER/htc-ep:1.2 \
    --build-arg CCB_VERSION=$CCB_VERSION \
    --build-arg CCB_SHA256_ARM64=$CCB_SHA256_ARM64 --build-arg CCB_SHA256_AMD64=$CCB_SHA256_AMD64 \
    --build-arg PELICAN_VERSION=$PELICAN_VERSION \
    --build-arg PELICAN_SHA256_ARM64=$PELICAN_SHA256_ARM64 --build-arg PELICAN_SHA256_AMD64=$PELICAN_SHA256_AMD64 .
tools/release       --image ghcr.io/OWNER/htc-ep@sha256:... --version 1.2 --epoch 1 out/chtc-spark
tools/release --vpn --image ghcr.io/OWNER/htc-ep@sha256:... --version 1.2 --epoch 1 out/chtc-spark-vpn
tools/release --wsl --image ghcr.io/OWNER/htc-ep@sha256:... --version 1.2 --epoch 1 out/chtc-wsl    # and --wsl --vpn
tools/release --mac --version 1.2 --epoch 1 out/chtc-mac
htc-release check out/chtc-spark
```

The `CCB_` arguments name a [golang-ccb](https://github.com/bbockelm/golang-ccb)
release and the SHA-256 of its `linux` archives, from [`ccb.env`](ccb.env). Without them the image builds
but has no VPN, and only `chtc-spark` can be used. The `PELICAN_` arguments do the
same for `pelican-server`, from [`pelican.env`](pelican.env); without them there is
no cache. `tools/release` writes a
finished directory; nothing in it is edited by hand.

The broker at the far end of the VPN is an `htc-ccb` with `CCB_CARRIER_LISTEN`,
`CCB_OUTBOUND_PROXY = True` and `CCB_VPN_EXIT = True`. It must accept the
machines' token: `CCB.ALLOW_DAEMON = EP@POOL/*`. For machines with
`USE_OUTBOUND_CCB`, its `CCB_OUTBOUND_TARGET_ALLOWLIST` must name the pool and the
access points. The Pelican cache of `chtc-spark-vpn` downloads through it too: a
`CCB_VPN_TARGET_ALLOWLIST` there must allow the OSDF's directors, caches and
origins.

Raise the epoch only to stop machines from going back to an older release.

A release is signed by a GitHub Actions job that waits for a person's approval.
The approver first compares the image digest with the one that the build
published, then reads what else changes since the last signed release, as shown
by:

```sh
tools/release-diff LAST-SIGNED-RELEASE out/chtc-spark    # or "none" for the first
```

## Test

| | Needs | Takes |
|---|---|---|
| `python3 -m unittest discover tests` | Python 3 | 1 s |
| `shellcheck tests/*.sh files/ep` | shellcheck | 1 s |
| `tests/firewall.sh` | Docker | 20 s |
| `tests/cache.sh` | Docker | 2 min |
| `tests/e2e.sh` | Docker, Go 1.27, Python 3 | 20 min |

`tests/firewall.sh` runs the real guard and sends traffic through its rules
while the machine's networks, routes and rules change. `tests/cache.sh` runs the
cache against a small Pelican federation in a container. `tests/e2e.sh` builds
the image, starts the components from rendered releases as htc-zygote does, and
runs jobs in a throwaway pool, with the GPU and the owner simulated. It takes
over the names the release uses, so it must not run on a machine that runs the
release.

| Setting for `tests/e2e.sh` | |
|---|---|
| `ZYGOTE=DIR` | The htc-zygote module. Default: the parent directory if it holds one, otherwise `~/projects/htc-fleet`. |
| `CCB=DIR` | Where `htc-ccb` and `htc-ccb-vpn` for Linux are. Without them the VPN is tested only with a driver that fails. |
| `STRICT=1` | Fail instead of skipping a check, such as those that need FUSE or AppArmor |
| `MAY_SKIP=TEXT` | With `STRICT`, still skip a check whose reason contains TEXT |
| `KEEP=1` | Leave everything running at the end |
