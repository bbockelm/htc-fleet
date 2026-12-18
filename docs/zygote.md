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
ARM, with their SHA-256 sums and the commands that install them. With a deb:

```
curl -fLO https://fleet.example.org/download/packages/htc-zygote_1.2.3-1_amd64.deb
echo 'SHA256  htc-zygote_1.2.3-1_amd64.deb' | sha256sum -c
sudo apt install ./htc-zygote_1.2.3-1_amd64.deb
printf '%s\n' KEY... | sudo /usr/sbin/htc-zygote install -service https://fleet.example.org -release-keys -
sudo htc-zygote enroll
```

With an RPM, `sudo dnf install ./htc-zygote-1.2.3-1.x86_64.rpm` takes the place
of `apt`. The package installs the program and the units, and starts nothing.
`htc-zygote install` keeps the service and the release keys that the service
trusts, then enables and starts `htc-zygote.service`. `enroll` shows the
address and the code. To upgrade, install the newer package; the running agent
is reloaded, and containers keep running.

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

The installer runs `htc-zygote install -service URL -release-keys FILE`, which
keeps the service and the release keys in `/var/lib/htc-zygote/settings.json`.
Only `install` writes that file; nothing the service sends changes it. Running
`install` again with other values replaces them, but where the settings file
below has `service` or `release_keys`, the file's stay in effect.

Where there is no settings file, `install` also writes the same two settings
to `/etc/htc-zygote/config.json`, for versions from before `settings.json` in
case an update is taken back. A later `install` changes that file only while
it is still that copy, byte for byte; `status` counts it as from
`htc-zygote install`. A file that anybody else wrote is never changed.

`/etc/htc-zygote/config.json` is optional, for configuration management such as
Puppet. Every setting in it is optional, and each one it has wins over what
`install` kept and over the default. A file that is not there is not an error.
Each member must be spelled as below, in lower case, and appear once. The agent
refuses to run, and stops all components, if the file cannot be read, has a
member that is not a setting, or anybody but root can change it. `sudo htc-zygote status` lists where each
setting in effect came from: the file, `htc-zygote install`, or the default.

```json
{
  "service": "https://fleet.example.org",
  "release_keys": ["ml-dsa-87:..."],
  "self_update": true,
  "send_logs": true,
  "log_buffer_mb": 64,
  "allow": {
    "images": ["docker.io/htcondor/execute", "ghcr.io/example/"],
    "docker_socket": true,
    "host_pid": false,
    "host_network": false,
    "gpus": true,
    "writable_cgroups": true,
    "custom_profiles": true,
    "capabilities": ["CHOWN", "SETUID"],
    "devices": ["/dev/fuse"],
    "binds": [{"path": "/run/htc-zygote/host"}, {"path": "/srv/jobs", "writable": true}],
    "network_drivers": [],
    "isolation": {"required": false, "open_nets": ["10.1.2.0/24"]}
  }
}
```

`service` and `release_keys` must come from the file or from `install`. The
values above of the three settings after them are the defaults. Without `allow`, the default in
[`policy/default.json`](../policy/default.json) applies; with it,
only what it lists is allowed.
When `allow` in the file lacks entries of the built-in policy, `status` and
`policy` name them, and the service is told.

- An image entry that ends in `/` allows every repository below it.
- `docker_socket` is control of the whole machine. A release that has it could
  go around everything else in the policy, so the signature is what protects the
  machine then.
- A component that asks for the GPUs gets them where the machine's NVIDIA
  driver lists a GPU in `/proc/driver/nvidia/gpus`, and starts without them
  where it lists none. One that started without them is replaced, drained
  first, once a GPU is listed, as after a driver that loads late; until then
  its status says that it started without the GPUs.
- `custom_profiles` allows seccomp and AppArmor profiles other than Docker's. An
  AppArmor profile must be named `htc-...` or `chtc-...`.
- Every directory above a bind source must belong to root and be writable only
  by root, and no part of the path may be a symbolic link.
- The network driver `bridge`, and drivers that a component of the release
  provides, are always allowed. Others need an entry in `network_drivers`.
- `isolation` is about a release's isolated networks, which it declares in
  its own `isolation`. With `required`, a release is refused if it has no
  isolation, if any network of it is not isolated, or if a component is on
  Docker's own `bridge` network or on the machine's network. This covers the
  release's own networks, not containers that a component with the Docker
  socket starts. `open_nets` lists the IPv4 and IPv6 networks that an
  isolated network may be opened to, by networks the release names or by a
  host name that resolves into a blocked range; without it, none. The pool's central
  manager, on 9618/tcp only, is reachable wherever it is.
  Versions from before `isolation` refuse settings that have it.

The service does not assign a release that the reported `allow` refuses; the
machine keeps what it has, and the service shows why.

Docker is reached at `/run/docker.sock`, and the agent's containers are named
`htc-...`. The directories are under [Files](#files).
`docker_socket_path`, `state_dir`, `run_dir` and `container_prefix` are no
longer settings. Until the next release, a file may still have them with the
values above, with a warning. A file with any other value is refused by every
command, `install` included, before it changes anything; running containers
are left as they are.

## What the service is told

**Status.** What runs and since when, what went wrong, and the machine's name,
processors, memory, disk, GPUs and versions. Where each setting comes from, as
`status` lists it, and the `allow` in effect, unless it is too large. Always.

**Audit trail.** What the agent did to the machine, when, and on whose word.
Always: this cannot be turned off. The events are:

| `app.zygote.` ... | |
|---|---|
| `key.created`, `host.enrolled`, `host.revoked` | The machine's key, and its standing with the service |
| `host.awaiting`, `host.not_approved` | Its owner accepted it and staff have yet to approve it, or did not (`refused` or `lapsed`) |
| `agent.started`, `agent.stopped` | With the version |
| `config.changed`, `config.refused` | The names of the settings that changed, not what they are |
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
The output and files of jobs are not part of that. This is on unless `send_logs`
is `false`; then logs are neither sent nor collected, and those that waited to be
sent are deleted.

- Tokens and codes that the agent knows are removed from all of this. It cannot
  know a secret that a component has from elsewhere.
- What the service does not have yet stays on the machine, also after a restart:
  up to about 40 MB of the audit trail, and `log_buffer_mb` of logs. Then the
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
  addresses in 64:ff9b::/96. They are refused unless they lie in `open_nets`
  or the host is the pool.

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

An agent from a package is left to the package manager.

## Files

| | |
|---|---|
| `/etc/htc-zygote/config.json` | Settings, if the administrator has any |
| `/var/lib/htc-zygote/` | Service and release keys from `install`, host key, state, pool token, audit trail, logs that wait to be sent, and the files made for containers |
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
