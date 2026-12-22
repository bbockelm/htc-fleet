# htc-zygote

`htc-zygote` is a service on a machine that somebody owns. It connects the
machine to a fleet service and runs the containers of the signed release that
the service assigns, as far as the owner allows.

## For the owner

```
curl -fsSL https://fleet.example.org/install.sh | sh
```

This needs Linux with systemd and Docker 25 or later; for a Mac, see
[macOS](#macos), and for Windows, [Windows PCs](windows.md). It shows an address and a
code: open the address on any device, sign in, and check that the code and the
machine are yours. If staff have to approve machines that you add, it says so
and waits for them; it starts by itself once they do, also if you close it.
Run the same line again to upgrade.

### From a package

The service's Add a machine page offers RPM and deb packages, for x86_64 and
ARM, from the service's own apt and dnf repository. With apt:

```
sudo curl -fsSLo /etc/apt/sources.list.d/htc-fleet.sources https://fleet.example.org/repo/htc-fleet.sources
sudo apt update && sudo apt install htc-zygote=1.2.3-1
curl -fsS https://fleet.example.org/release-keys | sudo /usr/sbin/htc-zygote install -service https://fleet.example.org -release-keys -
sudo htc-zygote enroll
```

With dnf, the first two lines are:

```
sudo curl -fsSLo /etc/yum.repos.d/htc-fleet.repo https://fleet.example.org/repo/htc-fleet.repo
sudo dnf install htc-zygote-1.2.3-1
```

apt and dnf check the repository's signature with the service's repository
key, and dnf checks the RPM's with the keys that sign releases' RPMs. Upgrades
come with the system's own updates, or from the agent once automatic updates
are on; see [Updates of htc-zygote](#updates-of-htc-zygote). A service without a repository offers
the packages to download, with their SHA-256 sums; to upgrade, install the
newer package.

The package installs the program and the units, and starts nothing.
`htc-zygote install` keeps the service and the release keys that the service
trusts, then enables and starts `htc-zygote.service`. `enroll` shows the
address and the code. On an upgrade the running agent is reloaded, and
containers keep running. An enrollment is with the service that the settings
named when it was made. Once they name another, the machine goes on as it was
until that service answers: if it knows the machine, the enrollment and what
runs are the new service's; if it does not, the machine is not enrolled until
`enroll` connects it there. Until the answer, `status` shows the service that
the machine is enrolled with.

On a machine that has the installer's kind of installation, `install` from the
package removes the installer's program, command, guard and units, as `remove`
does, keeps the settings, the state and the enrollment, and restarts the
agent as the package's program; containers keep running. The installer's
program, run while the package is there, says to run the package's instead.

| `sudo htc-zygote ...` | |
|---|---|
| `status` | What the machine is doing, and why |
| `pause` | Work gets a minute to leave; then everything is stopped, until you resume |
| `resume` | Take work again. This also tries a release again that failed here |
| `logs [-f] [COMPONENT]` | The log of the agent or of one component |
| `policy` | What this machine allows |
| `enroll` | Connect the machine, if the installer did not |
| `key` | The machine's public key, if an administrator wants to register it |
| `remove` | Stop everything and delete all that was installed |

`systemctl stop htc-zygote` also stops everything. `systemctl reload` starts the
agent again, with its settings read anew, and leaves containers running.

## Settings

The settings are HTCondor configuration. htc-zygote reads its built-in
defaults, [`internal/agent/defaults.conf`](../internal/agent/defaults.conf),
then `/etc/htc-zygote/htc-zygote.conf`, then each file in its
`LOCAL_CONFIG_DIR`, `/etc/htc-zygote/config.d`, in name order; a setting in a
later file wins. `LOCAL_CONFIG_DIR_EXCLUDE_REGEXP` and `LOCAL_CONFIG_FILE` work
as in HTCondor, and `ZYGOTE.NAME` wins over `NAME`. An empty value of a
setting that is `True` or `False`, or a number, is its default, as in HTCondor;
an empty list allows nothing. `include`, a
`LOCAL_CONFIG_FILE` that is a command, and `$ENV()` and the other `$`
functions are refused. The agent refuses to run, and stops all components, if
any file it reads, or any directory above one, is not root's, can be changed by
anybody but root, or is a symbolic link, or if a file is not a regular file, or if a name that starts with
`ZYGOTE_` is not a setting. Names that start with `ZYGOTE_WSL_` are left to
`htc-wsl` on Windows ([windows/docs/DESIGN.md](../windows/docs/DESIGN.md)). One that starts with `FLEET_` or `FLEETD_` and is
not a setting is named in a warning.
`sudo htc-zygote status` lists the file and line of each setting in effect.

The installer runs `htc-zygote install -service URL -release-keys FILE`. It
copies each key to `/etc/htc-zygote/keys/ID.pub`, removes other `.pub` files
there, writes `/etc/htc-zygote/config.d/00-install.conf`, and writes
`/etc/htc-zygote/htc-zygote.conf` if it is not there:

```
# Written by "htc-zygote install". Files after this one win over it.
FLEETD_URL = https://fleet.example.org
FLEET_RELEASE_KEYS = /etc/htc-zygote/keys/0123456789abcdef.pub
```

An administrator's `/etc/htc-zygote/config.d/50-site.conf`:

```
ZYGOTE_ALLOWED_IMAGES = $(ZYGOTE_ALLOWED_IMAGES) ghcr.io/example/
ZYGOTE_ALLOW_HOST_PID = False
ZYGOTE_SEND_LOGS = False
```

| Setting | Default | |
|---|---|---|
| `FLEETD_URL` | none | The service, `https` |
| `FLEET_RELEASE_KEYS` | none | Keys that may sign a release or an update: each entry a key, `ml-dsa-87:...`, or the absolute path of a file with a key on each line |
| `AUTH_SSL_CLIENT_CAFILE` | none | The absolute path of a file of certificate authorities, in PEM, trusted for the service besides the system's; root's alone, like the configuration. On a Windows PC, a file on Windows that only SYSTEM and the administrators may change ([Windows PCs](windows.md#for-it)) |
| `ZYGOTE_ALLOWED_IMAGES` | `ghcr.io/htcondor/htc-ep`, `ghcr.io/bbockelm/htc-ep`, `ghcr.io/bbockelm/chtc-spark` | Repositories; an entry that ends in `/` allows every repository below it |
| `ZYGOTE_ALLOW_DOCKER_SOCKET` | `True` | Control of Docker |
| `ZYGOTE_ALLOW_DOCKER_JOBS` | `True` | A Docker socket for a component's jobs, with only what jobs need |
| `ZYGOTE_ALLOW_HOST_PID` | `True` | Seeing the machine's processes |
| `ZYGOTE_ALLOW_HOST_NETWORK` | `True` | The machine's own network |
| `ZYGOTE_ALLOW_GPUS` | `True` | |
| `ZYGOTE_ALLOW_WRITABLE_CGROUPS` | `False` | |
| `ZYGOTE_ALLOW_CUSTOM_PROFILES` | `True` | Seccomp and AppArmor profiles other than Docker's |
| `ZYGOTE_ALLOWED_CAPABILITIES` | `CHOWN`, `DAC_OVERRIDE`, `FOWNER`, `KILL`, `NET_ADMIN`, `SETGID`, `SETUID` | |
| `ZYGOTE_ALLOWED_DEVICES` | `/dev/fuse`, `/dev/net/tun` | |
| `ZYGOTE_ALLOWED_BINDS` | see `defaults.conf` | Host paths that containers may read, with everything below them |
| `ZYGOTE_ALLOWED_WRITABLE_BINDS` | see `defaults.conf` | Host paths that containers may write |
| `ZYGOTE_ALLOWED_NETWORK_DRIVERS` | none | Network drivers besides `bridge` and those a component provides |
| `ZYGOTE_REQUIRE_ISOLATION` | `False` | Refuse a release whose networks are not isolated |
| `ZYGOTE_ALLOWED_OPEN_NETWORKS` | none | IPv4 and IPv6 networks that an isolated network may be opened to |
| `ZYGOTE_ALLOWED_PROGRAMS` | none | Programs of the machine that a process may run; see [macOS](#macos) |
| `ZYGOTE_ALLOWED_CONFIG_DIRS` | none | Directories of the machine that a process may own |
| `ZYGOTE_ALLOWED_ENVIRONMENT` | none | Names of the environment that a process may set |
| `ZYGOTE_ALLOWED_USERS` | none | Accounts besides root that a process may run as |
| `ZYGOTE_ALLOWED_CONDOR_SETTINGS` | none | Names of HTCondor's configuration that a process's files may set |
| `ZYGOTE_ALLOWED_CONDOR_EXPRESSIONS` | none | Names that a process's files may set to one ClassAd expression |
| `ZYGOTE_SELF_UPDATE` | `Auto` | Take updates of htc-zygote from the service: `True`, `False` or `Auto`. On a Mac, and on Linux with htc-zygote from a deb or RPM, `Auto` leaves the choice to the machine's page; elsewhere it is `True` |
| `ZYGOTE_SEND_LOGS` | `True` | Send logs to the service |
| `ZYGOTE_LOG_BUFFER_MB` | `64` | Logs kept until the service has them, 4 to 65536 |

### Keys endorsed for a fleet

The service may send endorsements: documents signed by a key of
`FLEET_RELEASE_KEYS` that let another key sign releases of some names, such as
`example-*`, until a date, for some services or all. The machine keeps those
that a key of `FLEET_RELEASE_KEYS` signed in
`/var/lib/htc-zygote/endorsements.json`, and checks them against
`FLEET_RELEASE_KEYS` at every start. Of the endorsements of one key, the one
issued last is in effect; a revocation ends it. An endorsed key signs no update
of `htc-zygote` and endorses no other key. An endorsement or revocation of a
key of `FLEET_RELEASE_KEYS` itself has no effect. An endorsement issued more
than a day ahead of the machine's clock is refused; a
revocation is taken whenever it was issued, and what was taken is kept if the
clock goes back. The machine reads at most 256 endorsements of what the
service sends at once, revocations first, and logs a warning if it drops
some. Epochs are counted for each release name: a release is refused if the
machine has run a higher epoch of the same name. A release signed by a key that is not
endorsed, whose endorsement expired or was revoked, or whose name the
endorsement does not cover, is refused, and the machine's page says why.
`status` lists each key the machine trusts, where it came from, and what it may
sign. To trust only keys of your own, leave the service's keys out of
`FLEET_RELEASE_KEYS`.

Lists are separated by commas or spaces. A boolean is `True` or `False`, in any
case, and nothing else. Each setting of the policy replaces only its own
default; `htc-zygote policy` prints the policy in effect as these settings,
each with where it was set. When the policy lacks entries of the built-in one,
`status` and `policy` name them, and the service is told.

- `ZYGOTE_ALLOW_DOCKER_SOCKET` is control of the whole machine. A release that
  has it could go around everything else in the policy, so the signature is
  what protects the machine then.
- With `ZYGOTE_ALLOW_DOCKER_JOBS`, what a release's `docker_jobs` lets jobs
  have counts as the component's: its devices, capabilities, binds, the GPUs
  and its profiles must be allowed too. `ZYGOTE_ALLOW_DOCKER_SOCKET = False`
  with `ZYGOTE_ALLOW_DOCKER_JOBS = True` allows only the narrower socket.
- A component that asks for the GPUs gets them where the machine's NVIDIA
  driver lists a GPU in `/proc/driver/nvidia/gpus`, and starts without them
  where it lists none. One that started without them is replaced, drained
  first, once a GPU is listed, as after a driver that loads late; until then
  its status says that it started without the GPUs.
- An AppArmor profile must be named `htc-...` or `chtc-...`.
- Every directory above a bind source must belong to root and be writable only
  by root, and no part of the path may be a symbolic link.
- `ZYGOTE_REQUIRE_ISOLATION` refuses a release that has no isolation, a
  network of it that is not isolated, or a component on Docker's own `bridge`
  network or on the machine's network. This covers the release's own networks,
  not containers that a component with the Docker socket starts.
  `ZYGOTE_ALLOWED_OPEN_NETWORKS` lists the IPv4 and IPv6 networks that an isolated network
  may be opened to, by networks the release names or by a host name that
  resolves into a blocked range; without it, none. The pool's central
  manager, on 9618/tcp only, is reachable wherever it is.

### Settings of earlier releases

Earlier releases kept the settings in JSON. This release reads them as well:

- Without `/etc/htc-zygote/htc-zygote.conf`, the agent reads the service and
  release keys that an earlier `install` kept in
  `/var/lib/htc-zygote/settings.json`. On its first start it writes
  `htc-zygote.conf`, `config.d/00-install.conf` and the keys from them, and
  leaves `settings.json` for an earlier version. `install` also keeps writing
  `settings.json`, and a copy in `/etc/htc-zygote/config.json` where there is
  no such file or only an earlier copy. `00-install.conf` records the hash of
  the `settings.json` it was written from; if an earlier version's `install`
  changes `settings.json`, the next start writes `00-install.conf` again, with
  a warning.
- `/etc/htc-zygote/config.json`, if an administrator wrote it, is read in this
  release only, with a warning. Each setting it has wins over the
  configuration, and its `allow` replaces the whole policy: what it leaves out
  is not allowed. `status` prints its settings as HTCondor configuration, every
  setting of the policy included, for a file in `config.d`. The members are
  `service`, `release_keys`, `allow` (`images`, `docker_socket`, `docker_jobs`, `host_pid`,
  `host_network`, `gpus`, `writable_cgroups`, `custom_profiles`,
  `capabilities`, `devices`, `binds` as `{"path", "writable"}`,
  `network_drivers`, `isolation` as `{"required", "open_nets"}`),
  `self_update`, `send_logs` and `log_buffer_mb`. A copy that `install` wrote is
  not read.

The service does not assign a release that the reported policy refuses; the
machine keeps what it has, and the service shows why.

Docker is reached at `/run/docker.sock`, and the agent's containers are named
`htc-...`. The directories are under [Files](#files).
`docker_socket_path`, `state_dir`, `run_dir` and `container_prefix` are no
longer settings. Until the next release, `config.json` may still have them with
these values, with a warning. A file with any other value is refused by every
command, `install` included, before it changes anything; running containers
are left as they are.

## What the service is told

**Status.** What runs and since when, what went wrong, and the machine's name,
processors, memory, disk, GPUs and versions. Where each setting comes from, as
`status` lists it, and the policy in effect, unless it is too large. Always.

**Audit trail.** What the agent did to the machine, when, and on whose word.
Always: this cannot be turned off. The events are:

| `app.zygote.` ... | |
|---|---|
| `key.created`, `host.enrolled`, `host.revoked` | The machine's key, and its standing with the service |
| `host.awaiting`, `host.not_approved` | Its owner accepted it and staff have yet to approve it, or did not (`refused` or `lapsed`) |
| `agent.started`, `agent.stopped` | With the version |
| `config.changed`, `config.refused` | The knobs of the settings that changed, such as `ZYGOTE_ALLOW_GPUS`, not their values |
| `owner.paused`, `owner.resumed` | With the user ID of the person who signed in or called `sudo`, if known |
| `instructions.received` | Release and update by digest, and the names of changed values |
| `release.accepted`, `.refused`, `.switched`, `.proven`, `.rolled_back` | |
| `update.installed`, `.proven`, `.refused`, `.rolled_back` | Updates of `htc-zygote` |
| `component.started`, `.stopped`, `.failed` | With the container |
| `component.draining` | A component began to drain before it stops, with why and the seconds it may take (`LimitSeconds`) |
| `component.altered`, `component.removed` | Somebody else did something to a container, such as running a command in it |
| `jobs.removed` | Containers that jobs left behind |
| `jobs.stopped` | `htc-zygote stop-jobs` stopped the components that run jobs, after repeated crashes or when run by hand, with why and the components |
| `jobs.held`, `jobs.resumed` | After repeated crashes, the components that run jobs stay stopped, and later start again |
| `jobs.refused` | A request on a component's socket for jobs that did not go on to Docker, with why; at most one a minute for each reason, with how many more there were |
| `token.obtained` | The pool token's ID |
| `service.unreachable`, `service.reachable` | After 15 minutes of silence |
| `audit.lost`, `logs.lost`, `activity.lost` | Something was deleted or dropped before the service had it |

**Activity.** When the machine was working, ready, in use by its owner, paused,
updating or in trouble, each with a short reason; and for each hour, the
core-hours and GPU-hours that jobs had, how many jobs finished or had to stop,
and the bytes they moved. Always. It is measured every 30 seconds. It names no
job, person or access point, and leaves out the reasons that components give in
their own words. A machine whose release has no component with a `report` is
only paused, updating or in trouble, or else off.

**Logs.** What the agent and the components print, as `htc-zygote logs` shows it.
The output and files of jobs are not part of that. This is on unless `ZYGOTE_SEND_LOGS`
is `False`; then logs are neither sent nor collected, and those that waited to be
sent are deleted.

- Tokens and codes that the agent knows are removed from all of this. It cannot
  know a secret that a component has from elsewhere.
- What the service does not have yet stays on the machine, also after a restart:
  up to about 40 MB of the audit trail, 8 MB of activity, and
  `ZYGOTE_LOG_BUFFER_MB` of logs. Then the oldest go first.
- A component that prints more than 16 KB a second for long loses lines. A line
  in the log says how many. Lines are cut at 8 KB.
- Nothing is sent before the machine is enrolled, or after the service has
  removed it.
- `status` shows whether logs are sent, and how much waits.

The audit trail is in `/var/lib/htc-zygote/audit/journal`, one record in each
line, each with the hash of the one before. Older files are compressed.

## What a release can rely on

- Containers are named `htc-COMPONENT`, with the machine's short host name
  inside. Networks and volumes have the names the release gives them. If
  somebody else made one with that name, the component does not start.
- All containers are in `htc.slice`. Containers that a component starts through
  the Docker socket are not, unless it starts them with
  `--cgroup-parent htc.slice`. Those it starts through its socket for jobs are.
- `command` replaces the image's command, not its entrypoint.
- `/run/htc-zygote/host/owner` contains `OwnerPaused = False` or
  `OwnerPaused = True`, and `NetworkMetered = True` when NetworkManager's
  `Metered` property is yes or guess-yes (as for a phone's hotspot or a mobile
  broadband modem) and `False` otherwise, without NetworkManager too. In
  htc-wsl's distribution it is always `False`. Mount the directory, not the
  file.
- `/run/htc-zygote/host/localtime` is a copy of the machine's
  `/etc/localtime`, made when htc-zygote starts; it is empty if the machine
  has none, which is UTC, and missing if it cannot be read.
- A component is replaced together with every component that comes `after` it,
  and with the networks it provides the driver for. Those that depend on it are
  drained and stopped first. If it stops while they drain, its new version
  starts once they have gone, and its old networks are removed once a version of
  it runs again.
- Changing a `reload` file, or the pool token, runs `reload` in the container.
  Changing anything else in a component replaces it.
- `drain` may run more than once. A component that was drained is always
  replaced, even if it is wanted again. `drain_limit_seconds` of 0 does not wait.
- Containers with the `job_label` are removed whenever the component is not
  running. It needs `docker_socket` or `docker_jobs`.
- `docker_jobs` gives the component a Docker socket of its own at
  `/run/htc-zygote-docker/docker.sock`, which `DOCKER_HOST` names, instead of
  Docker's. Mount nothing else there. On it the component may make, run, stop
  and remove containers for its jobs, run commands in them, copy files in and
  out, and list, tag, load and remove images. It sees only containers with
  its `job_label`, `KEY=VALUE` here, which each container it makes gets, and
  other objects are not found. Docker's events and lists show only those
  containers; images, only those whose names `images` allows. `job_label` is
  required. A job's container has:
  - an image named by `images` (`chtc-job/` allows every name below it), or
    the component's own; an ID does not count. Images are loaded, not
    pulled, and a loaded archive may name only such images. The image may
    have no label starting `org.htcondor.zygote.`, nor the key of any
    component's `job_label`, and no `NVIDIA_` variable but
    `NVIDIA_VISIBLE_DEVICES`, `NVIDIA_DRIVER_CAPABILITIES`,
    `NVIDIA_REQUIRE_*`, `NVIDIA_DISABLE_REQUIRE` and `NVIDIA_PRODUCT_NAME`.
    The container is made from the image's ID as it was when checked;
  - a name that does not start with `htc-` and is not a component's, and no
    label of another component's jobs;
  - a user, `UID:GID` in numbers, at least `min_uid` and 1;
  - one of `networks`, which may be `none` or networks of the release, and
    name servers from `dns` only;
  - a limit on its processes, no restart policy, and logs `none`, `local` or
    `json-file`;
  - no capabilities but those of `cap_add`, `no-new-privileges`, and a cgroup
    within `htc.slice`: a slice such as `htc-jobs.slice` where Docker's
    cgroup driver is systemd, a path below `/htc.slice` where it is
    cgroupfs;
  - binds only of paths at or below one of `binds`, read-only unless it is
    `writable`, and without propagation, each at a target that is an
    absolute path with no `.`, `..`, doubled slash or slash at its end.
    Each goes to Docker as a mount of a local volume of the `binds` path,
    `htc-bind-COMPONENT-HASH`, which the agent makes as the component
    starts and removes once the component and its jobs are gone; what is
    below the path is a subpath of the volume, which Docker opens with no
    symbolic link followed. Nothing from the image is copied into it. A
    path in `binds` must be a bind mount of the component, or below a
    read-only one; it may not be below a writable bind mount of any
    component unless it is that mount's path. The agent does not make the
    volume of a path that is reached through a symbolic link, or that is
    not a directory. If a volume of another origin has the name, the
    component's status names it and says to remove it with
    `docker volume rm`. A job may not name these volumes, nor any other;
  - devices from `devices`; the GPUs, with `gpus`; environment names starting
    with `NVIDIA_` only as `env` lists them. Without `gpus` it gets
    `NVIDIA_VISIBLE_DEVICES=void`, and it always gets the
    `NVIDIA_DRIVER_CAPABILITIES` of `env`, or `compute,utility`, unless it
    sets them;
  - the volumes that Docker makes for the image's `VOLUME`s, and no others;
  - Docker's seccomp profile, or `seccomp`, exactly; Docker's AppArmor
    profile, or the component's own with `apparmor`;
  - none of the machine's namespaces, privileges, runtimes, sysctls or
    ulimits.
  A command run in it is not privileged, runs as its user, and is not
  detached. Versions 1.44 to 1.52 of Docker's API are served, and a request
  that names none may only read; a create that mounts a subpath goes to
  Docker as 1.45. A create may not ask for a platform. A body may not name
  a field twice, in any case. A request's head may be 64 KiB, the body of a
  create 1 MiB; a component may have 64 connections open at once whose
  requests are still being read and checked, and 4096 whose requests went
  on to Docker, such as the attach and wait of each job's container. The
  socket needs Docker 26 or later: with an older Docker the component runs
  without it, its status says `Docker jobs need Docker 26 or later`, and it
  is made again with the socket once Docker is new enough, or without it
  once Docker is older than that, as after a downgrade. Until then, while
  Docker serves an API older than 1.45, the socket refuses to start a
  job's container, and to make one with binds. A request that is
  refused is answered with 403 and the reason, and recorded. The socket,
  and the streams through it, such as a job's output, outlast a reload or an
  update of the agent; after a crash the socket comes back, its streams do
  not. Hosts from
  before `docker_jobs` refuse a release that has it, and the service holds it
  from them.
- `report` runs in the container every 30 seconds. It prints lines of
  `Name = Value`: `CpusBusy` and `GpusBusy` (what running jobs have),
  `JobsDone`, `JobsCut`, `BytesIn` and `BytesOut` (whole numbers since the
  container started), `JobsBlockedBy` (why no job may start: any of `owner`,
  `memory`, `disk`, `load`, `metered`, `schedule`, `draining`, `starting`,
  `fault`, `unseen`, `selftest` and `vpn`, and `other` stands for any other;
  empty when jobs may start; `schedule`, outside the hours the machine is lent,
  makes it paused), `JobsReason` (the same for people; control characters are removed
  and it is cut at 300 bytes) and `Jobs` (the last jobs that ended, newest
  first: a JSON array of objects with `ap`, the access point's name, `id`, the
  job's `cluster.proc`, `project`, `start` and `end`, in seconds since 1970,
  and `ended`, `done` or `cut`; at most 20 are read, a job without `id`, `end`
  or `ended` is left out, and so is an `ap` or `project` of over 128 bytes or
  with control characters). Other names are ignored. Standard output and
  standard error are read together; a report that writes 4096 bytes or more
  fails, and htc-zygote stops reading it. A report that runs for over 20
  seconds is shown as hanging, and the next starts only once it ends; a
  process's report is killed then. A report that hangs holds back neither
  updates of htc-zygote nor stopping. The state of the machine takes its reason from
  the report whose category decides it. `status` shows what the reports say.
  It runs once more after `idle` succeeds, before the container stops.
  htc-zygote sends each job of `Jobs` to the service once. Hosts from before
  `Jobs` ignore it.
  Hosts from before `report` refuse a release that has it. The service sends
  such a release only to a host that reports the release features it knows,
  which versions up to v0.1.0-rc.13 do not.
- `dns` lists a container's name servers, as IP addresses, which it asks
  through its own network; a loopback address is refused. Without it the
  container has Docker's. Hosts from before `dns` refuse a release that has
  it, and the service holds it from them as it does a release with `report`.
- For a release with [`isolation`](../release/isolation.go), htc-zygote loads
  its rules, the nftables table `inet htc_zygote`, before it makes any of the
  release's networks or starts any of its components. It keeps them as the
  routes, the name servers and the addresses of the zones' hosts change; it
  looks the hosts up every 10 seconds, IPv4 and IPv6, and makes no rules for a
  release before its hosts have been looked up.
- The table isolates the zones of the release that runs and of every other
  release whose containers still run, as while jobs drain after a switch or a
  return to the previous release. Where two releases have a zone on the same
  bridge, the zone of the release that runs is used. What any of them blocks
  is blocked from every zone. The tables the release
  supersedes are deleted once nothing of another release runs.
- When nothing isolated runs any more, htc-zygote deletes the table; at start,
  it does so if an earlier run loaded one. The table stays while containers
  of jobs that could not be removed, or containers of a release it does not
  know, run. It also stays when htc-zygote stops or updates itself; `remove`
  deletes it, unless a container could not be stopped and removed. A
  deletion that fails is tried again every 10 seconds, and is the machine's
  `isolation_problem` until it succeeds.
- A new release whose isolation is not in place for 2 minutes, while
  something is wrong, fails, and the previous one returns; on a machine that
  cannot isolate at all, at once. Without a previous release, it waits.
- On Linux, a process of its own, `htc-zygote isolate`, keeps the rules. It
  runs the same program file as the agent, with `CAP_NET_ADMIN` alone, no new
  privileges, a nice value of 10, a 256 MiB data limit and 256 files; the agent
  keeps `CAP_NET_ADMIN` out of its own effective set. The agent starts the
  process again when it exits, sends nothing for 30 seconds, sends something
  that is not a message, or, while a release is isolated, makes no pass for 1
  minute, or before the first pass neither a pass nor a lookup for 5 minutes;
  it waits 1 second at first, doubling to 1 minute, and from 1 second again
  after a process that ran for 2 minutes. Until a new process has made a pass,
  the isolation is not in place, `isolation_problem` says why, the report is
  withdrawn, and the rules in the kernel stay. When the agent stops, starts
  again or is replaced, the process ends with it and the rules stay; the next
  agent starts its own.
- While the rules are in place, `/run/htc-zygote/host/isolation` holds
  `Time` (seconds since boot, as `/proc/uptime`), `BlockedNets` and
  `Gateways` (IPv4), and `BlockedNets6` and `Gateways6` (IPv6, each gateway
  as `ADDRESS%INTERFACE`), rewritten every 5 seconds. It is deleted while
  they are not, and when nothing is isolated any more; it stays when
  htc-zygote stops.
- Jobs never reach the machine's networks, including its own VPNs. A zone's
  exceptions are reached wherever they are: the pool on port 9618 at any
  address, the name servers on port 53, the zone's networks, and the zone's
  hosts at public addresses or in `ZYGOTE_ALLOWED_OPEN_NETWORKS`. A VPN is
  recognised by its point-to-point interface, as tun, WireGuard and PPP
  interfaces are. A VPN over an Ethernet-like (TAP) interface, such as
  ZeroTier or OpenVPN's tap, and IPsec by policy are treated as the LAN: the
  networks the host is directly on through them are refused, and those behind
  their gateways are reached.
- A zone's containers leave only through one of the host's gateways. A
  gateway counts only on the interface that leads to it, over IPv4 and IPv6.
  Without an IPv6 one,
  only the zone's exceptions leave over IPv6. Each way a route goes is
  judged by its interface: a gateway reached through a zone's bridge, a
  point-to-point interface, or an interface the host does not list (as for a
  route over a nexthop object) is not one of the host's gateways, over IPv4
  or IPv6, and neither is the far end of a point-to-point address.
- The networks the host is directly on are those its routes reach without a
  gateway through an interface that is not point-to-point. The networks its
  routes reach through a point-to-point interface, the fixed private, special
  and reserved ranges, and the far end of a point-to-point address are
  refused too, and listed in `BlockedNets` and `BlockedNets6`. A network
  that a multipath route spreads over a tunnel and another way is refused
  outright.
- Over IPv6, the networks refused are the fixed ranges, the networks the
  host is directly on and the gateways. The site's other IPv6 networks, and
  a NAT64 prefix of its own, are refused only if the release's `block` lists
  them.
- On a host that reaches IPv4 through DNS64, a zone's host resolves to
  addresses in 64:ff9b::/96. They are refused unless they lie in
  `ZYGOTE_ALLOWED_OPEN_NETWORKS` or the host is the pool.
- htc-zygote reads release formats 1 and 2, and reports both. In format 2 the
  variables are HTCondor configuration names, and a file with a `layer` is
  written by htc-zygote as `NAME = value` lines: `defaults` has each
  variable's default, `profile` the values of the machine's profile, and
  `machine` the machine's own values. A `profile` or `machine` layer marked
  `reload` has the values of the variables marked `reload`, and the other has
  the rest, so that a change of those values reloads the component.

A new release counts as good once every component has run for a minute without
exiting. If a component fails three times before that, the previous release
returns, and the new one is not tried again until the service assigns another or
the owner resumes. The release's epoch counts only once it is good.

## When things go wrong

| | |
|---|---|
| Service out of reach | Everything goes on until the release's offline limit |
| Agent crashes | Containers go on; the agent adopts them |
| Agent crashes 3 times in 10 minutes, in one boot | The components that run jobs and the jobs' containers stop: on Linux at once, through `htc-zygote stop-jobs`, which systemd runs after each crash; on a Mac at the next start. They start again once the agent has run 5 minutes and the isolation is in place. An update on trial does not count, nor does a stop, a reload, an update or a refusal of the settings |
| The program itself cannot run, so neither can `stop-jobs` | Containers go on, and the rules in the kernel stay as they are |
| A part of the agent panics | That part fails as it would on an error and starts again; the panic and its stack go to the service at most every 5 minutes |
| Isolation process fails | The rules stay; it starts again; nothing isolated starts meanwhile |
| Component exits | Its jobs are removed; it starts again after 5 seconds, then 10, up to 5 minutes |
| Image cannot be downloaded | The running release goes on; nothing is drained |
| Machine removed from the service | Everything stops at once |

## Updates of htc-zygote

An agent that the installer put in place updates itself when the service passes
on a signed update. Containers keep running. The new version has two starts of
up to two minutes to reach Docker and the service; otherwise the shell script
`/usr/local/lib/htc-zygote/guard`, which systemd runs before each start, puts the
previous version back.

An update replaces the program only. Once it works, it has `systemd-run`
rewrite a unit, slice or guard of another version. If that fails, it goes on
with the old ones and reports, as a problem with its installation, that the
installer must be run again. The update counts as installed either way.

An agent from a deb or RPM is left to the package manager, which upgrades it
from the service's repository, until its owner, or staff, turns on automatic
updates on the machine's page; it is off until then. While it is off, the
machine's page shows the commands that upgrade it. `ZYGOTE_SELF_UPDATE = False`
forbids it and `True` turns it on, whatever the page says; `Auto`, the
default, leaves it to the page. `self_update` is then `package`, `package-on`,
`package-local` or `off`, as on a Mac. With it on, and an update whose signed list of packages names the
machine's package, whose epoch is not below the highest installed, and with no
component being changed, the agent has `systemd-run` start
`htc-zygote upgrade-package` in the transient unit `htc-zygote-upgrade`, which
runs, with the version of the update's package:

```
apt-get update -o Dir::Etc::SourceList=/etc/apt/sources.list.d/htc-fleet.sources -o Dir::Etc::SourceParts=- -o APT::Get::List-Cleanup=0 -o DPkg::Lock::Timeout=300
apt-get install --yes --no-install-recommends --no-remove --allow-downgrades -o DPkg::Lock::Timeout=300 -o Dpkg::Options::=--force-confdef -o Dpkg::Options::=--force-confold htc-zygote=VERSION
```

or

```
dnf --assumeyes --refresh --repo=htc-fleet --setopt=install_weak_deps=False install htc-zygote-VERSION
```

with `DEBIAN_FRONTEND=noninteractive` and `NEEDRESTART_SUSPEND=1`. The
package's script reloads the agent, whose new version reports the update as
installed; containers keep running. A version that the package manager fails
to install, or that takes more than 15 minutes, is not tried again; the
machine's page shows why. On a machine without systemd, or without
`/usr/bin/apt-get` for a deb or `/usr/bin/dnf` for an RPM, the agent leaves
upgrades to the package manager. The
agent keeps the output in `/var/lib/htc-zygote/package/` while it runs.

A Mac installs the Mac package of an update itself once its owner, or staff,
turns on automatic updates on the machine's page; it is off for every Mac
until then. `ZYGOTE_SELF_UPDATE = False` on the Mac forbids it and `True` turns it
on, whatever the page says, and the page shows that; `Auto`, the default,
leaves it to the page. The agent downloads the package from the service and installs it only
if its SHA-256 is the one that the signed update lists, `pkgutil` finds it
signed by the Developer ID Installer of the team that signs the releases, the
update's epoch is not below the highest installed, and no component is being
changed. It runs `installer -pkg FILE -target /` in a session of its own; the
package's script starts the new version, which reports the update as
installed. A package that fails the signature check, or whose installer fails
or takes more than an hour, is not tried again; the machine's page shows why.
A Mac's agent keeps the package in `/private/var/db/htc-zygote/package/` while
it is installed.

## Files

| | |
|---|---|
| `/etc/htc-zygote/htc-zygote.conf` | The configuration's first file, from `install` |
| `/etc/htc-zygote/config.d/` | `00-install.conf` from `install`, and the administrator's files |
| `/etc/htc-zygote/keys/` | Release keys from `install` |
| `/etc/htc-zygote/config.json` | Settings of earlier releases, if the administrator has any |
| `/var/lib/htc-zygote/` | Service and release keys that `install` kept in JSON, host key, state, pool token, audit trail, logs and activity that wait to be sent, and the files made for containers |
| `/run/htc-zygote/` | Control socket, and what containers may know about the machine |
| `/usr/local/lib/htc-zygote/` | Program, previous version and guard |
| `/usr/local/sbin/htc-zygote` | Link to the program |
| `/etc/systemd/system/htc-zygote.service`, `htc.slice` | Units |

A package has `/usr/sbin/htc-zygote` and the units in `/usr/lib/systemd/system`
instead of the last three. `htc-zygote package-files DIR` writes the units, or
on a Mac the LaunchDaemon.

## macOS

On an Apple-silicon Mac, htc-zygote runs releases whose `platform` is
`darwin/arm64`, and refuses others. Such a release holds only components of
`kind` `process`, and neither networks nor `isolation`. Docker is not used.

A process component runs a `program` that is already installed, given by its
absolute path, with `command` as its arguments, as `user` (root if empty). It
has `after`, `env`, `files` in `config_dir`, `token_file`, `reload`, `drain`,
`idle`, `report`, `drain_limit_seconds` and `stop_timeout_seconds` as a
container has. The first word of `reload`, `drain`, `idle` and `report` is an
absolute path.

- Each component is the launchd job `edu.wisc.chtc.htc-fleet.COMPONENT` in the
  system domain. Its plist is in `/private/var/db/htc-zygote/launchd`, not in
  `/Library/LaunchDaemons`: it keeps running when htc-zygote restarts, and
  does not start by itself after a reboot. `KeepAlive` is on, `ExitTimeOut` is
  `stop_timeout_seconds`, and the environment is `env` and nothing else.
- Components start in the order of `after`. A component runs while launchd
  reports a process for it. launchd starts one that exits again, and
  htc-zygote counts the exit as it counts a container's.
- htc-zygote stops a component with `launchctl bootout`, and kills it after
  `stop_timeout_seconds`.
- `config_dir` and the directory of `token_file` belong to the component.
  htc-zygote makes them, keeps only the release's files in them, and deletes
  them when the component goes away. No two components of a release may share
  them. Both belong to root. The directory of `token_file` has mode `0700`,
  or `0711` for a component with `user`, whose account owns the token, mode
  `0600`.
- `reload`, `drain`, `idle` and `report` run on the host as root, with `env` and
  `PATH=/usr/bin:/bin:/usr/sbin:/sbin`.
- Output goes to `/private/var/run/htc-zygote/logs/edu.wisc.chtc.htc-fleet.COMPONENT.log`,
  which is cut short past 10 MB. `htc-zygote logs COMPONENT` shows it, and the
  service gets it as it gets a container's.

Six settings of the policy are for processes, all empty by default. The
package writes them to `/etc/htc-zygote/config.d/10-mac.conf` on every install
and upgrade; a later file, such as `50-site.conf`, overrides them:

```
ZYGOTE_ALLOWED_PROGRAMS = /opt/htc-mac/bin/htc-mac, /opt/htc-mac/libexec/start-condor, \
    /opt/htc-mac/libexec/reload-condor
ZYGOTE_ALLOWED_CONFIG_DIRS = /private/var/htc-mac/pool.d, /private/var/htc-mac/tokens.d
ZYGOTE_ALLOWED_ENVIRONMENT =
ZYGOTE_ALLOWED_USERS =
ZYGOTE_ALLOWED_CONDOR_SETTINGS = COLLECTOR_HOST, USE_OUTBOUND_CCB, CCB_OUTBOUND_NEXT_HOP
ZYGOTE_ALLOWED_CONDOR_EXPRESSIONS = AllowedJobs
```

- `ZYGOTE_ALLOWED_PROGRAMS` must hold each `program` and the first word of
  each `reload`, `drain`, `idle` and `report`, spelled exactly. None may lie in a
  directory of `ZYGOTE_ALLOWED_CONFIG_DIRS` or of the release, in any case of
  its letters.
- `ZYGOTE_ALLOWED_CONFIG_DIRS` must hold each `config_dir` and the directory of
  each `token_file`.
- `ZYGOTE_ALLOWED_ENVIRONMENT` must hold each name in `env`. A process may
  never set `PATH`, `IFS`, `ENV`, `BASH_ENV`, `HOME`, `TMPDIR`, `SHELL` and
  other variables of the shells, `PERLLIB`, `CLASSPATH`, `CONDOR_CONFIG`,
  `SSL_CERT_FILE`, `SSL_CERT_DIR`, the proxy variables such as `HTTPS_PROXY`,
  or a name that starts with `DYLD_`, `LD_`, `PYTHON`, `PERL5`, `PERL_`,
  `RUBY`, `NODE_`, `LUA_`, `BASH_FUNC_`, `MALLOC`, `GIT_` or `_CONDOR_`, in
  any case, whatever this setting says.
- `ZYGOTE_ALLOWED_USERS` must hold each `user`, `root` included. A process
  without `user` runs as root.
- `/etc`, `/tmp` and `/var` are the same as `/private/etc`, `/private/tmp`
  and `/private/var` in all of these. Paths of processes and of these
  settings are printable ASCII.
- A process's `files` are HTCondor configuration, checked with the values
  filled in. Each line is blank, a comment, or `NAME = value` with a name of
  `ZYGOTE_ALLOWED_CONDOR_SETTINGS` or `ZYGOTE_ALLOWED_CONDOR_EXPRESSIONS`, in
  any case, and no subsystem or local name before it. `include`, `use`, `if`, `@=`, `+=` and other statements
  are refused, as are a line that ends in `\` and a control character other
  than tab. Macros in a value, such as `$(NAME)` and `$ENV()`, run nothing.
- The value of a name of `ZYGOTE_ALLOWED_CONDOR_EXPRESSIONS` is one ClassAd
  expression, read as new and as old ClassAds, that stays one in
  parentheses. It holds no `$` or `\`, and no `//` or `/*`, even in a string.
  Outside strings, no `true`, `false`, `undefined`, `error`, `is` or `isnt`,
  in any case, follows a `.`.
  `AllowedJobs = True) || (True` is refused, and
  `AllowedJobs = TARGET.Owner == "a)"` is not.
- The value of a name of `ZYGOTE_ALLOWED_CONDOR_SETTINGS` holds no `"` or `\`.
- A process's `files` are not executable.
- Each program, and every directory above it or above a config directory,
  must belong to root and be writable by root alone, and have no access
  control entry that lets another user write to it or delete from it.

HTCondor on a Mac reads `pool.d/pool.conf` as root. The policy check refuses
a release whose `pool.d` file holds anything but the settings above before
htc-zygote writes it; `start-condor` and `reload-condor` check `pool.d` again.

The package `htc-mac-VERSION.pkg` installs htc-zygote, its LaunchDaemon, the
release keys, `htc-mac`, HTCondor and `htc-ccb`, and writes `10-mac.conf`. Its
`preinstall` and `postinstall` fail unless `/opt/htc-zygote/htc-zygote` and
each directory above it that exists belong to root, are writable by root
alone, have no access control list and are not links. When `postinstall`
fails, it removes the LaunchDaemon. Then:

```
sudo htc-zygote install -service URL -release-keys /opt/htc-zygote/release-keys
```

The service's Add a machine page offers the package of the service's release
with Download for Mac, and Add this Mac, the link
`htc-fleet://connect?service=URL`. Under Use Terminal instead are the
commands that download it, check its SHA-256, install it with
`sudo installer -pkg FILE -target /`, run `install` with the service's
release keys, and show the machine's code. A release whose package is not yet
signed has `htc-mac-VERSION-arm64-unsigned.pkg`, which the page shows to staff
alone, marked as for testing. macOS may refuse an unsigned package downloaded
in a browser; `xattr -d com.apple.quarantine FILE` lets it install. One
downloaded with `curl` has no such mark.

On a Mac the agent also listens on `console.sock`, which answers only the user
logged in at the screen, as the socket's peer credentials tell, and only with
the status, pause and resume, and the end of an enrollment that the user
follows. A pause or resume there is recorded as `sudo htc-zygote pause` by
that user records it. A resume there lifts only a pause made there, by any
user at the screen; a pause made with `sudo htc-zygote pause` stays until
`sudo htc-zygote resume`, which also tries a failed release again. The status
says who paused.

`htc-zygote connect -service URL -for UID`, as root, changes nothing if the
Mac is connected to another fleet, by the agent's word or, if it does not
answer, by its state; if it waits for a fleet's staff to approve it; if an
administrator's settings name another fleet; if the Mac waits for the service
of its settings to answer; or if the service does not answer as a fleet. For
the fleet whose staff it waits for, it says so. Otherwise it runs `install` with the
package's release keys unless the agent is set up for that service, starts an
enrollment that goes on by itself, and returns once the enrollment has begun,
or after 20 seconds. `console.sock` shows its code to user `UID` alone.

`install` bootstraps the LaunchDaemon `edu.wisc.chtc.htc-zygote`, or makes a
running agent start the program on disk again. A new version of the package
does the same once `install` has run. `self_update` is `package`;
`package-on` once the owner has turned on automatic updates on the service;
`package-local` with `ZYGOTE_SELF_UPDATE = True`; `off` with
`ZYGOTE_SELF_UPDATE = False`. See
[Updates of htc-zygote](#updates-of-htc-zygote).
`sudo launchctl kickstart -k system/edu.wisc.chtc.htc-zygote` restarts the
agent and its components; `remove` stops both for good, and keeps the
package's `10-mac.conf`.

| On a Mac | |
|---|---|
| `/etc/htc-zygote/htc-zygote.conf`, `config.d/` | Settings, as on Linux; `config.d/10-mac.conf` is the package's |
| `/private/var/db/htc-zygote/` | As `/var/lib/htc-zygote/`, and the components' launchd jobs in `launchd/` |
| `/private/var/run/htc-zygote/` | Control socket, `console.sock`, and the components' output in `logs/` |
| `/opt/htc-zygote/htc-zygote` | Program |
| `/opt/htc-zygote/release-keys` | The package's release keys |
| `/opt/htc-mac/etc/config.d/` | Settings of `htc-mac`, such as whose jobs may run: [macmini/docs/DESIGN.md](../macmini/docs/DESIGN.md#what-a-lab-decides) |
| `/usr/local/bin/htc-zygote` | Link to the program |
| `/Library/LaunchDaemons/edu.wisc.chtc.htc-zygote.plist` | LaunchDaemon |
| `/private/var/log/htc-zygote.log` | The agent's log, which `htc-zygote logs` shows |

With its status, htc-zygote tells the service the machine's platform, and on a
Mac its model and serial number. The service does not yet choose releases by
platform: a Mac that is offered a release for Linux refuses it, and says so.

### The HTC Fleet app

The package installs `/Applications/HTC Fleet.app`, a menu bar app. After an
install in Installer it opens for the user at the screen and offers Connect,
unless the Mac is connected or a file of an administrator's names its fleet
(`FLEETD_URL` in `htc-zygote.conf` or in `config.d`, but for
`00-install.conf`); then it opens in the menu bar alone. `sudo installer`
opens it only to restart a copy that ran before. The menu shows the fleet,
whether the Mac lends, is paused or does not work and why, and offers
Connect, Pause Lending, Resume Lending, Open Machine Page and Open at Login.
Resume Lending is not offered for a pause that an administrator made, nor
Connect while the Mac waits for the fleet of its settings to answer or for a
fleet's staff to approve it.
Quitting the app leaves the Mac lending. Pause and resume need no
administrator. `remove` turns Open at Login off, and clears the app's
settings, for the user at the screen; other accounts keep theirs.

Connect, and Add this Mac, show the fleet's address, which must be https,
and do nothing until the person clicks Connect. macOS then asks for an
administrator's name and password, and runs `htc-zygote connect` as root.
The app shows the code, with Open in Browser, until the Mac is connected;
until then Cancel stops it. A link to another fleet while the app asks about
one is left aside, and the app says so. While the Mac waits for a fleet's
staff, a link to that fleet shows the wait, and a link to another says that
the Mac waits for approval at the first.

macOS (13 and later) shows a notice "Background Items Added" for the
LaunchDaemon `edu.wisc.chtc.htc-zygote` when it starts, and for HTC Fleet
when it opens at login. Both are listed in System Settings > General > Login
Items & Extensions; turning htc-zygote off there stops the Mac lending, and
turning HTC Fleet off only keeps the app from opening at login.
`background.mobileconfig` keeps the daemons on, without the notice, on Macs
that an MDM manages.

## Tests

```
go test -race ./...                              # any machine
go test -tags e2e -timeout 60m -v ./e2e          # needs Docker
CGO_ENABLED=0 go test -c -tags kernel -o agent.test ./internal/agent
sudo ./agent.test -test.run Kernel               # the isolation process, as root
E2E_MAC_PKG=dist/htc-mac.pkg go test -tags e2e -count=1 -v ./e2e/mac
```

The last installs the package on the Mac for good, so it is for a machine made
for the test, such as a CI runner; the workflow `HTCondor for macOS` runs it.
`go test ./macmini/package` runs `start-condor`, `reload-condor` and the
package's `open-app` below a temporary directory. The condor component's
`report` is `htc-mac report`. In `macmini/app`, `swift run FleetCoreChecks`
runs the app's checks.
