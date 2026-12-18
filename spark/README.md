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
| `ep` | HTCondor's execution point |

All of them run one image, `htc-ep`. Two releases are made from it: `chtc-spark`, and
`chtc-spark-vpn`, which needs a broker. [docs/DESIGN.md](docs/DESIGN.md)
explains how the parts work together.

## What the owner should know

- Jobs start after 15 minutes without keyboard, mouse or terminal input, and
  with nothing of the owner's on the GPU.
- When the owner comes back, a job gets up to a minute to save its work and
  leave.
- 24 GB of memory and 100 GB of disk are kept for the owner.
- A program of the owner's that holds the GPU, such as a model server, keeps
  jobs away for as long as it runs.
- Jobs cannot see the owner's files, processes or containers. They cannot reach
  the machine or its local network, and nothing can connect to them. With
  `job_network = nat` they reach the internet from the owner's address.
- Jobs share the machine's kernel and GPU driver. A flaw in either could let a
  job out.

The machine needs Linux on ARM, Docker 23 or later with the NVIDIA Container
Toolkit, systemd, cgroup v2 and nftables. Jobs reach the internet only through a
gateway: where the default route has none, as with some VPNs, they reach nothing.

## Variables

| | Default | |
|---|---|---|
| `pool` | `cm.chtc.wisc.edu` | The central manager |
| `job_network` | `nat` | `nat`: the internet, but not this machine or its networks. `none`: nothing. `chtc-spark-vpn` has `vpn` and `none`, with `vpn` the default. |
| `broker` | | `chtc-spark-vpn` only, required: the far end of the tunnel, such as `wss://ccb.example.org/ccb/tunnel` |
| `idle_minutes` | 15 | Minutes without the owner before a job may start |
| `owner_memory_mb` | 24576 | Memory that jobs are never offered |
| `owner_disk_mb` | 102400 | Free disk space below which no job runs |
| `start_free_mb` | 32768 | Free memory needed before a job starts |
| `evict_free_mb` | 16384 | Free memory below which the job is asked to leave |
| `hurry_free_mb` | 10240 | Free memory below which the startd kills the job |
| `kill_free_mb` | 6144 | Free memory below which jobs are killed without the startd or Docker |
| `allow_nets` | | Private or local networks that jobs may reach anyway |
| `block_nets` | | More networks that jobs may not reach |
| `default_image` | the release's own | The image for jobs that name none |
| `only_jobs_with` | | If set, only jobs that set this attribute to true start here, such as `+WantTestMachines = true` |

Changes to `idle_minutes`, `block_nets` and the `_free_mb` thresholds take effect
at once. The others replace the execution point's container once the running job
has finished, or after four hours.

## On the machine

| | |
|---|---|
| `/run/htc-ep` | What `guard` and `watch` report to `ep` |
| `/var/lib/htc-ep/execute` | Jobs' sandboxes |
| Docker networks `htc-ep` and `chtc-jobs` (`chtc-vpn` with the VPN) | Bridges `htc-ep0` and `chtc-jobs0` |
| nftables table `inet htc_ep` | The firewall. It stays when `guard` stops. Jobs reach only what is behind one of the machine's gateways, so a network the machine joins is out of their reach at once. |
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

Jobs' arguments, environments, files and output are left out, as are the token
and the query part of URLs.

## For CHTC staff

The pool token needs the identity `EP@POOL` and only the `ADVERTISE_STARTD`
authorization.

The machine advertises `IsDesktop`, `BackfillSlot`, `HasSIF`, `SifMethod`
(`fuse` or `unpacked`), `JobNetwork` and `JobsReason`, which says why it takes
jobs or does not. It runs jobs that set `+is_resumable = true` and request a
GPU; a machine without a GPU runs such jobs that request none. On a DGX Spark,
jobs also need `requirements = (Arch == "aarch64")` and software built for
ARM, and the GPU shares the machine's memory, so `request_memory` should cover
CPU and GPU memory together.

Plain, `docker` and `container` universe jobs work, the last with `docker://`
and `.sif` images. These do not work: images in private registries, images in
registries on private networks, `container_service_names`,
`condor_ssh_to_job`, `condor_chirp`, jobs' own transfer plugins, and
pre- and post-commands.

## Build and release

```sh
. ./ccb.env
docker buildx build --platform linux/arm64,linux/amd64 --push -t ghcr.io/OWNER/htc-ep:1.2 \
    --build-arg CCB_VERSION=$CCB_VERSION \
    --build-arg CCB_SHA256_ARM64=$CCB_SHA256_ARM64 --build-arg CCB_SHA256_AMD64=$CCB_SHA256_AMD64 .
tools/release       --image ghcr.io/OWNER/htc-ep@sha256:... --version 1.2 --epoch 1 out/chtc-spark
tools/release --vpn --image ghcr.io/OWNER/htc-ep@sha256:... --version 1.2 --epoch 1 out/chtc-spark-vpn
htc-release check out/chtc-spark
```

The `CCB_` arguments name a [golang-ccb](https://github.com/bbockelm/golang-ccb)
release and the SHA-256 of its `linux` archives, from [`ccb.env`](ccb.env). Without them the image builds
but has no VPN, and only `chtc-spark` can be used. `tools/release` writes a
finished directory; nothing in it is edited by hand.

The broker at the far end of the VPN is an `htc-ccb` with `CCB_CARRIER_LISTEN`,
`CCB_OUTBOUND_PROXY = True` and `CCB_VPN_EXIT = True`. It must accept the
machines' token: `CCB.ALLOW_DAEMON = EP@POOL/*`.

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
| `tests/e2e.sh` | Docker, Go 1.27, Python 3 | 20 min |

`tests/firewall.sh` runs the real guard and sends traffic through its rules
while the machine's networks, routes and rules change. `tests/e2e.sh` builds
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
