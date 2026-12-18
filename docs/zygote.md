# htc-zygote

`htc-zygote` is a service on a machine that somebody owns. It connects the
machine to a fleet service and runs the containers of the signed release that
the service assigns, as far as the owner allows.

## For the owner

```
curl -fsSL https://fleet.example.org/install.sh | sh
```

This needs Linux with systemd and Docker 25 or later. It shows an address and a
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
key, and dnf checks the RPM's with the key that signs releases' RPMs. Upgrades
come with the system's own updates. A service without a repository offers
the packages to download, with their SHA-256 sums; to upgrade, install the
newer package.

The package installs the program and the units, and starts nothing.
`htc-zygote install` keeps the service and the release keys that the service
trusts, then enables and starts `htc-zygote.service`. `enroll` shows the
address and the code. On an upgrade the running agent is reloaded, and
containers keep running. The package has the key that signs releases' RPMs in
`/usr/share/htc-zygote/htc-fleet-packages.asc`.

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
`ZYGOTE_` is not a setting. One that starts with `FLEET_` or `FLEETD_` and is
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
| `FLEET_RELEASE_KEYS` | none | Keys that may sign a release: each entry a key, `ml-dsa-87:...`, or the absolute path of a file with a key on each line |
| `ZYGOTE_ALLOWED_IMAGES` | `ghcr.io/bbockelm/htc-ep`, `ghcr.io/bbockelm/chtc-spark` | Repositories; an entry that ends in `/` allows every repository below it |
| `ZYGOTE_ALLOW_DOCKER_SOCKET` | `True` | Control of Docker |
| `ZYGOTE_ALLOW_HOST_PID` | `True` | Seeing the machine's processes |
| `ZYGOTE_ALLOW_HOST_NETWORK` | `True` | The machine's own network |
| `ZYGOTE_ALLOW_GPUS` | `True` | |
| `ZYGOTE_ALLOW_WRITABLE_CGROUPS` | `False` | |
| `ZYGOTE_ALLOW_CUSTOM_PROFILES` | `True` | Seccomp and AppArmor profiles other than Docker's |
| `ZYGOTE_ALLOWED_CAPABILITIES` | `CHOWN`, `DAC_OVERRIDE`, `FOWNER`, `KILL`, `NET_ADMIN`, `SETGID`, `SETUID` | |
| `ZYGOTE_ALLOWED_DEVICES` | `/dev/net/tun` | |
| `ZYGOTE_ALLOWED_BINDS` | see `defaults.conf` | Host paths that containers may read, with everything below them |
| `ZYGOTE_ALLOWED_WRITABLE_BINDS` | see `defaults.conf` | Host paths that containers may write |
| `ZYGOTE_ALLOWED_NETWORK_DRIVERS` | none | Network drivers besides `bridge` and those a component provides |
| `ZYGOTE_REQUIRE_ISOLATION` | `False` | Refuse a release whose networks are not isolated |
| `ZYGOTE_ALLOWED_OPEN_NETWORKS` | none | IPv4 and IPv6 networks that an isolated network may be opened to |
| `ZYGOTE_SELF_UPDATE` | `True` | Take updates of htc-zygote from the service |
| `ZYGOTE_SEND_LOGS` | `True` | Send logs to the service |
| `ZYGOTE_LOG_BUFFER_MB` | `64` | Logs kept until the service has them, 4 to 65536 |

Lists are separated by commas or spaces. A boolean is `True` or `False`, in any
case, and nothing else. Each setting of the policy replaces only its own
default; `htc-zygote policy` prints the policy in effect as these settings,
each with where it was set. When the policy lacks entries of the built-in one,
`status` and `policy` name them, and the service is told.

- `ZYGOTE_ALLOW_DOCKER_SOCKET` is control of the whole machine. A release that
  has it could go around everything else in the policy, so the signature is
  what protects the machine then.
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
  `service`, `release_keys`, `allow` (`images`, `docker_socket`, `host_pid`,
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
| `component.altered`, `component.removed` | Somebody else did something to a container, such as running a command in it |
| `jobs.removed` | Containers that jobs left behind |
| `token.obtained` | The pool token's ID |
| `service.unreachable`, `service.reachable` | After 15 minutes of silence |
| `audit.lost`, `logs.lost` | Something was deleted or dropped before the service had it |

**Logs.** What the agent and the components print, as `htc-zygote logs` shows it.
The output and files of jobs are not part of that. This is on unless `ZYGOTE_SEND_LOGS`
is `False`; then logs are neither sent nor collected, and those that waited to be
sent are deleted.

- Tokens and codes that the agent knows are removed from all of this. It cannot
  know a secret that a component has from elsewhere.
- What the service does not have yet stays on the machine, also after a restart:
  up to about 40 MB of the audit trail, and `ZYGOTE_LOG_BUFFER_MB` of logs. Then the
  oldest go first.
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
  `--cgroup-parent htc.slice`.
- `command` replaces the image's command, not its entrypoint.
- `/run/htc-zygote/host/owner` contains `OwnerPaused = False` or
  `OwnerPaused = True`. Mount the directory, not the file.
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
  running. It needs `docker_socket`.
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
- While the rules are in place, `/run/htc-zygote/host/isolation` holds
  `Time` (seconds since boot, as `/proc/uptime`), `BlockedNets` and
  `Gateways` (IPv4), and `BlockedNets6` and `Gateways6` (IPv6, each gateway
  as `ADDRESS%INTERFACE`), rewritten every 5 seconds. It is deleted while
  they are not, and when nothing is isolated any more; it stays when
  htc-zygote stops.
- Over IPv6, a zone's containers leave only through one of the host's IPv6
  gateways, on the interface that leads to it. Without one, only the zone's
  exceptions (its hosts, the IPv6 name servers on port 53, its networks)
  leave over IPv6. A gateway reached through a zone's bridge is not one of
  the host's gateways, over IPv4 or IPv6.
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
| Component exits | Its jobs are removed; it starts again after 5 seconds, then 10, up to 5 minutes |
| Image cannot be downloaded | The running release goes on; nothing is drained |
| Machine removed from the service | Everything stops at once |

## Updates of htc-zygote

An agent that the installer put in place updates itself when the service passes
on a signed update. Containers keep running. The new version has two starts of
up to two minutes to reach Docker and the service; otherwise the shell script
`/usr/local/lib/htc-zygote/guard`, which systemd runs before each start, puts the
previous version back.

An update replaces the program only. If it expects another unit, slice or guard,
it goes on with the old ones and reports that the installer must be run again.

An agent from a package is left to the package manager, which upgrades it
from the service's repository.

## Files

| | |
|---|---|
| `/etc/htc-zygote/htc-zygote.conf` | The configuration's first file, from `install` |
| `/etc/htc-zygote/config.d/` | `00-install.conf` from `install`, and the administrator's files |
| `/etc/htc-zygote/keys/` | Release keys from `install` |
| `/etc/htc-zygote/config.json` | Settings of earlier releases, if the administrator has any |
| `/var/lib/htc-zygote/` | Service and release keys that `install` kept in JSON, host key, state, pool token, audit trail, logs that wait to be sent, and the files made for containers |
| `/run/htc-zygote/` | Control socket, and what containers may know about the machine |
| `/usr/local/lib/htc-zygote/` | Program, previous version and guard |
| `/usr/local/sbin/htc-zygote` | Link to the program |
| `/etc/systemd/system/htc-zygote.service`, `htc.slice` | Units |

A package has `/usr/sbin/htc-zygote` and the units in `/usr/lib/systemd/system`
instead of the last three. `htc-zygote package-files DIR` writes the units.

## Tests

```
go test -race ./...                              # any machine
go test -tags e2e -timeout 60m -v ./e2e          # needs Docker
```
