# Design

```
 host network, NET_ADMIN        no network, host processes
 guard                          watch
   nftables rules                 idle time, GPU use, load, free memory
   │ /run/htc-ep/guard             │ /run/htc-ep/owner
   ▼                               ▼
 ep (network htc-ep, jobs' socket) ──────────── docker create ──▶ job containers
   startd, starter, hook, docker wrapper, evict                   (network chtc-jobs,
                                                                   none or chtc-vpn;
                                                                   cgroup htc-jobs.slice)
```

## Starting in order

The contract starts a component after the ones it names, but not after they are
ready. So `guard` and `watch` each write a file every few seconds with the
machine's uptime in it, and a file that is missing counts as "no", as does one
from the guard that is 15 seconds old or one from the watcher that is 30. The
startd accepts no job, and evicts a running one, unless

- the guard has checked that its rules are loaded,
- the network that `HTC_EP_JOB_NETWORK` names exists and has the expected driver and
  bridge, and the VPN plugin answers if that is the network,
- and the watcher says that the owner is away.

The rules stay in the kernel when the guard stops.

## A job's container

1. `prepare-job`, the starter's hook, turns every job into a Docker job. It sets
   the network from `HTC_EP_JOB_NETWORK`, clears what the job says about mounts, ports
   and helper commands, and holds a job whose image is in a registry at a private
   or local address. It prints constants and an image name that has matched the
   pattern for one.
2. `docker` stands in for the Docker command. It creates a container from a
   fixed set of options and takes only the name, size, environment, sandbox,
   image and command from the starter. It refuses options it does not know, and
   any network but the one that is set.

3. htc-zygote's socket for jobs (`docker_jobs` in the release) passes on only
   what jobs need: containers with the job label, made from `chtc-job/`,
   `htcondor.org/` or the release's own image, as a slot user, on `none` or the
   jobs' network, with only the sandbox and the cache's socket mounted.

The three do not depend on each other for the network, the mounts or the
capabilities.

The job gets no capabilities, `no-new-privileges`, its own process, IPC and
network namespaces, one mount (its sandbox, at the same path as on the host),
and a user number that nobody on the host has. All job containers are in the
cgroup `htc-jobs.slice` below `htc.slice` and are the kernel's first choice when
memory runs out.

**Images** are downloaded in the `ep` container, behind the guard's rules, and
then loaded into Docker. The Docker daemon itself uses the host's network and
follows redirects. Jobs' images are named `chtc-job/...` on the machine, so
they neither replace nor remove the owner's.

**`.sif` images** run in a container of the release's own image, which starts
Apptainer on the file. That container gets `/dev/fuse` and profiles that allow
user namespaces and mounts. Where FUSE does not work, the image is unpacked
first. `self-test` finds out which when `ep` starts, with a container made the
way a job's is, and also that such a container can be killed.

**The GPU** goes to the job through `--gpus all`, so that it gets the driver's
libraries as well as the devices. On a machine without a GPU, the containers
start without one, nobody counts as using it, and the machine takes
interruptible jobs that request no GPU.

## The owner's activity

`watch` reads GNOME's idle time from each desktop session's bus, the last use of
every terminal, the GPU's processes, the load and `MemAvailable`. A GPU process
belongs to the owner unless its cgroup is below `htc.slice`. Anything that cannot
be read counts as the owner being there.

It is separate from `ep` because it sees the host's processes, and `ep`, which
handles jobs' files, should not.

`/run/htc-zygote/host/owner` holds `OwnerPaused = True` or `False`. Missing means
paused. It also holds `NetworkMetered`, from NetworkManager. While the network is
metered no job starts, and jobs that are running finish; a network that is not
known to be metered is not.

`watch` reports `HostUtcOffset`, the machine's offset from UTC now, from
`/run/htc-zygote/host/localtime`, htc-zygote's copy of the machine's
`/etc/localtime`; an empty copy is UTC. `owner-probe` reads
`HTC_EP_LENDING_HOURS` in that time: outside the hours it makes jobs leave, in
the category `schedule`. A value it cannot read is a `fault`, and an unknown
offset is `unseen`; both make jobs leave. On the day the clocks change, the
hours are those of the clock on the wall.

## Memory

`cudaMalloc` memory on GB10 has been
[reported](https://forums.developer.nvidia.com/t/gb10-cudamalloc-memory-is-not-charged-to-the-process-or-its-cgroup-so-the-oom-killer-and-container-limits-cant-stop-a-unified-memory-freeze-580-17/387182)
not to be charged to the process or its cgroup, so no container's limit can be
relied on for it. `MemAvailable` does fall.

| Free memory | |
|---|---|
| below `EvictFreeMemory` | the startd evicts the job, which has a minute to save its work |
| below `HurryFreeMemory` | the startd kills the job |
| below `KillFreeMemory` | `evict` kills the starter and every job container through `cgroup.kill` |

`evict` does not use Docker, which may be too slow by then. It spares the startd,
because only the startd can tell the access point that the job is gone. If the
startd dies too, the access point waits out the job's lease, 40 minutes by
default. Jobs are evicted and never suspended, because a suspended job keeps its
memory.

When htc-zygote replaces the execution point, `ep drain` drains the machine with
`condor_drain -graceful`: its slots show `Draining = True`, no job starts, and a
running job may go on until 2 minutes before the `ep` component's
`drain_limit_seconds` (4 hours) from the start of the drain, or until the owner
needs the machine. A job that sets a smaller `MaxJobRetirementTime` leaves sooner.
When the execution point is stopped before that, as when the previous release
returns or the machine is paused, the drain is cancelled and a running job has a
minute to leave. `ep drain` writes what HTCondor answered to the container's log.

## Networks

| | Can reach |
|---|---|
| `htc-ep` | the pool and the internet, for HTCondor's own traffic, images and file transfers |
| `chtc-jobs` (`nat`) | the internet |
| `chtc-vpn` (`vpn`) | what the broker's exit allows; the cache is on it too |
| none (`none`) | nothing |

Jobs never reach the machine's networks, including its own VPNs. The rules on
the first two refuse traffic to the host, to every network the host is directly
on, to every network a route leads to through a point-to-point interface, such
as the host's VPN tunnels, to private, shared, loopback, link-local, multicast
and reserved ranges, to the host's gateways and the far ends of its
point-to-point links, to the other bridge and to port 25, and everything over
IPv6. Before those refusals, DNS to the host's resolvers on port 53 is allowed
wherever they are, and so are `HTC_EP_ALLOWED_NETWORKS`, the pool's port 9618
from `htc-ep` at any address unless `USE_OUTBOUND_CCB` is on, and, with `vpn`, the broker's port of
`CCB_OUTBOUND_NEXT_HOP` from `htc-ep` at the broker's public addresses and at
those in `HTC_EP_ALLOWED_NETWORKS`. Nothing outside can open a connection to
them. The pool reaches the startd through CCB.

The rules do not list the host's networks. They let a packet out only if its
route leads to one of the host's gateways, through the interface that the
gateway is on: the kernel sends a packet for a
network the host is directly on to its destination, not to a gateway, so it is
refused, even on a network that the host joined a moment ago. Each way a route
goes is judged by its interface. A gateway reached through a point-to-point
interface, or through an interface `guard` does not know, such as that of a
route over a nexthop object, does not count, nor does the far end of a
point-to-point address, so nothing but the exceptions leaves through one. A
network that a multipath route spreads over a tunnel and another way is refused
outright. A VPN over an Ethernet-like (TAP) interface, such as ZeroTier or
OpenVPN's tap, and IPsec by policy are treated as the LAN: the networks the
host is directly on through them are refused, and those behind their gateways
are reached. A packet for one of the host's own addresses goes to the
host, which refuses whatever comes from the bridges. The gateways are the only
list. `guard` reads them, and the networks behind the point-to-point
interfaces, from the kernel when the routes or the interfaces change, and a
gateway it has yet to add holds traffic back rather than letting it through.

`guard` also follows nftables' notifications, and loads the rules again as soon
as something else removes or changes them, as `nft flush ruleset` or a firewall
service that starts again would. It writes its report only once the kernel lists
the rules it loaded, and checks them every 5 seconds.

In `chtc-spark-vpn`, `htc-ccb` runs in `ep` as one of HTCondor's daemons, from
the start whatever `HTC_EP_JOB_NETWORK` says, and carries the cache's traffic and,
with `vpn`, the jobs' to the broker at the other end. The `vpn` component makes each
container's interface and hands it over. A job's only name server is the VPN's
gateway. When the plugin or the broker in `ep` is missing, a job has no network
and leaves. When the other end is missing, a job has no network until it
returns, and the startd takes no new one. HTCondor's own traffic, with the images and URLs that it downloads for
a job, uses `htc-ep` in both releases.

With `USE_OUTBOUND_CCB`, HTCondor's own connections go through `htc-ccb` and its
tunnel instead; images and URLs still use `htc-ep`. `OUTBOUND_CCB_ADDRESS` names
`htc-ccb` behind the container's shared port, and `CCB_ADDRESS` stays the pool's
collector. The machine's address then has one CCB in it, as without the setting.
`vpn-check` reads from the shared port's log
which address the pool's CCB gave, and has the shared port publish it at once
to the other daemons. The startd starts after that.

There are two releases because a component cannot depend on a variable: an idle
`vpn` component would still hold the host's network and `NET_ADMIN`, and Docker
cannot create a network whose driver is missing.

## The Pelican cache

`cache` keeps what jobs download from the OSDF on the machine. It is off until
`HTC_EP_PELICAN_CACHE_SIZE` gives it a size. It runs
`pelican-server serve --module localcache`, which is Pelican's own cache without
XRootD: it needs no root, no capability and no registration, and the federation
does not learn of it. `pelican.env` names the Pelican release.

```
 HTCondor's plugin (ep) ─┐   /run/htc-ep-cache/pelican.sock      cache (network htc-ep, or chtc-vpn)
 a job's own client ─────┴──▶ door ──▶ pelican-server ──▶ OSDF director, caches, origins
                                         │
                                         └─ volume htc-ep-pelican
```

**Clients reach it at a Unix socket**, not at an address. Docker keeps traffic
between its bridges apart, whatever the guard's rules allow, and with `vpn`
every packet of a job goes to the broker. The socket works for every
`HTC_EP_JOB_NETWORK` and needs no exception in the rules. A job's container gets
its directory read-only, if the cache is on.

**The door** is in front of Pelican. It passes on `GET`, `HEAD` and `PROPFIND` of
one object, without the query and with only the headers it knows. It refuses a
request with a token, so only public namespaces are served, and Pelican's calls
to fetch ahead and to evict. It refuses an object that is not cached and is
larger than a quarter of the cache, and a partial read of one that is not
cached. Nothing a job sends is stored: what is cached comes from the federation.

**Downloads** go out through `htc-ep` in `chtc-spark`. The guard's rules hold for
every connection, also for one to an address that a director or a redirect names:
private and local ones are refused. In `chtc-spark-vpn` the cache is on `chtc-vpn`,
with the VPN's gateway as its name server, and downloads through the broker's exit,
as jobs do. Its container starts once the broker in `ep` runs. It does not wait for
`ep` otherwise, and keeps its network while `ep` is replaced; when the `vpn`
component is replaced, so is the cache.

**HTCondor's downloads** go through `pelican_plugin`, which runs HTCondor's plugin
of that name with `PELICAN_CLIENT_PREFERREDCACHES` set to the socket and `+`. The
`+` adds the director's caches after it, which Pelican's client tries when the
cache refuses or does not answer. What still fails is downloaded again without
the cache. Only `osdf://` and `pelican://osg-htc.org/` URLs use it: a client gives
a preferred cache the path of an object but not its federation. For the same
reason a job's own client does not use it unasked. The job finds the value in
`HTC_EP_PELICAN_CACHE`.

**When it fails**, jobs download without it. `ep` does not wait for it. The program
in `cache` starts Pelican again when it ends, as it does when the federation
cannot be reached at the start, and does not itself end.

**Disk.** The cache gets its size, or half of what is free above `RESERVED_DISK` if
that is less. The startd measures free space once, when it starts, and keeps
back what the cache may still take then, as `cache-reserve` reports it each
time HTCondor's configuration is read. As the cache fills, free space falls by
as much as that does, so the startd offers the same. It keeps back nothing when
the cache is not running, or keeps its objects on another file system than the
sandboxes. `ep` waits up to a minute for the cache before it starts the startd.
Pelican evicts the least recently used objects at 89% of the size. The size is
not a hard limit for Pelican, so the program also looks: when the cache is over
it, or the free space comes within 2 GB of `RESERVED_DISK`, it deletes
everything and starts again. Turning the cache off deletes everything too, and
uninstalling removes the volume.

`/run/htc-ep-cache/status` has its size and use. A list of the cached objects in
the machine's ad would come from there, and protected namespaces would need the
door to pass tokens and the owner not to be able to read the volume.

## Logs

Each component writes to its standard output what one needs to find a fault from
afar. HTCondor's daemons write files, and `logs` copies them, so a daemon never
waits for a reader. `logs` cuts what could hold a job's arguments, environment
or output, and leaves out the rest after 300 lines in a minute from one file.

`owner-probe` decides whether jobs may start, must leave or must die, and the
startd's policy only follows. The reason is in the machine's ad and in the log.

`ep report` prints, for htc-zygote, the cores and GPUs of running jobs, the
bytes that file transfer moved since the container started (the startd's
`TotalTransferInputMB` and `TotalTransferOutputMB`, plus what it counted
before it last started, kept in `/run/htc-ep-local`), and `JobsBlockedBy` and
`JobsReason`. These are the categories that decide the machine's state (a
problem, then draining, then the lending hours, then the owner) and owner-probe's `JobsBlockedReason`
for them; `starting` before owner-probe has run; before the startd runs,
`selftest` or `vpn`.
It also counts the jobs that ran and ended since the container started, from
the startd's history: `JobsCut` if the startd preempted or drained the job,
its starter failed (`StarterExitStatus`), or it had not ended when its starter
did (no `JobDuration`); `JobsDone` if it ended on its own, whatever its exit
status. A job that never ran (no `JobPid`) counts as neither. It keeps how far
it has read each history file in `/run/htc-ep-local`, and tells a file by its
inode and its first ad's banner line. The report takes at most 12 seconds.

## When the execution point dies

Job containers outlive `ep`. They carry the label
`edu.wisc.chtc.htc-ep.job=true`, which the release names in `job_label`, and
htc-zygote removes them whenever `ep` is not running.
