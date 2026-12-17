# htc-fleetd

The web service for a fleet of hosts. Owners sign in to authorize their
machines. Staff choose which signed release each machine runs and set the
values that the release leaves open.

The service cannot sign a release or change one. Each host checks the
signatures itself.

## Try it

```
htc-fleetd demo
```

This runs the service on <http://localhost:8380> with an identity provider that
asks for no password, and a sample repository signed with a key made on the
spot. Sign in as `olive` (may add machines), `stan` (staff), `otto` (in no
group) or `ida` (may add machines, with her groups only in the ID token). It
prints the settings that a test host needs: the service URL, the public key
file, and what the host's settings must allow. Everything is kept in
`./fleetd-demo`; `htc-fleetd demo -h` lists the options.

The demo starts with 5 pretend machines, of which 3 send audit trails and logs.
`-machines 2000` makes more, and `-machines 0` none. It also has a list of
known machines, and `known-machines.csv` in its directory to upload.

A host on another machine needs an address that it can reach:

```
htc-fleetd demo -listen 0.0.0.0:8380 -idp-listen 0.0.0.0:8381 -public-url http://192.0.2.1:8380
```

The identity provider is always at `localhost`, so sign in from a browser on
the machine that runs the demo. Do not put the demo on an untrusted network.

## Set it up

The packages install the program, a systemd unit and the sample
[`/etc/htc-fleetd/htc-fleetd.json`](../packaging/htc-fleetd.json). It runs as
the user `htc-fleetd`.

1. Register a client with your identity provider. Its redirect address is
   `https://YOUR-SERVICE/login/callback`.
2. Make a git repository of releases and profiles, described below.
3. Fill in the configuration file. Files with secrets belong to `root`, with
   group `htc-fleetd` and mode `0640`.
4. Check it: `sudo -u htc-fleetd htc-fleetd check`
5. Start it: `systemctl enable --now htc-fleetd`

### In a container

The image runs `htc-fleetd serve` as uid 10001. Mount the configuration at
`/etc/htc-fleetd` and a volume at `/var/lib/htc-fleetd`, both accessible to that
uid. Mount keys from a secret, not from that volume: Kubernetes makes its files
writable by the pod's group, and htc-fleetd refuses a key that others may
change. To be reached from outside the container, set

```json
"listen": ":8080",
"behind_tls_proxy": true,
"trusted_proxies": ["10.0.0.0/8"]
```

with the addresses of your proxy. `htc-fleetd healthcheck` reads the
configuration to find the service, and exits 0 if it is well.

### TLS and proxies

Browsers and hosts must use https. Either name a certificate with
`tls_cert_file` and `tls_key_file`, which are read again when they change, or
put a proxy in front. The proxy must

- pass the `Host` header and set `X-Forwarded-For`
- allow a request to last 90 seconds: hosts wait up to a minute for a change.

`trusted_proxies` lists the proxies whose `X-Forwarded-For` is believed. With a
wrong list, all hosts share one rate limit, or a client can choose its address.

### Run one copy

The state is an SQLite database, `fleet.db`, in `data_dir`. Run one copy of the
service, on a local file system. To back it up while it runs:

```
sqlite3 /var/lib/htc-fleetd/fleet.db ".backup fleet-backup.db"
```

The sessions in a backup open only with one of the keys in [`database`](#database).

Hosts go on with what they have while the service is away.

## Configuration file

JSON. Unknown members are errors; a member named `//` is a comment. File names
may be relative to the configuration file. Durations are written like `90s`,
`8h` or `14d`.

| Setting | Default | |
|---|---|---|
| `public_url` | required | Scheme and host that browsers and hosts use |
| `listen` | `127.0.0.1:8080` | Address to serve on |
| `tls_cert_file`, `tls_key_file` | | Certificate, for serving https |
| `behind_tls_proxy` | `false` | Allow plain http on an address other than loopback |
| `trusted_proxies` | loopback | Addresses or prefixes of proxies |
| `data_dir` | required | Where the database is |
| `release_keys` | required | Public keys that may sign: file names, or the keys themselves |
| `zygote_dir` | see [Installing htc-zygote](#installing-htc-zygote) | Builds of `htc-zygote` to offer |

### Removed settings

These are no longer read. A file that has them is accepted, with a warning,
until the next release:

- `git.poll_interval`, `enrollment.code_lifetime`, `enrollment.per_minute`,
  `enrollment.max_per_source`, `enrollment.max_total`,
  `audit.journal_file_mb`, `audit.journal_files`: fixed at the values above.
- `default_profile`: now in [`fleet.json`](#fleetjson). While `fleet.json` has
  none, the configuration file's is used.

### `oidc`

| Setting | Default | |
|---|---|---|
| `issuer`, `client_id` | required | The identity provider |
| `client_secret_file` | | |
| `scopes` | `openid profile email` | |
| `identity_claim` | `sub` | What identifies a person. `email` is refused |
| `groups_claim` | `groups` | Claim with the list of groups |
| `staff_groups` | required | May do everything |
| `enroll_groups` | none | May add machines without approval |
| `session_idle` | `2d` | A session ends this long after its last use |
| `session_lifetime` | `30d` | and at the latest this long after the sign-in; at most `30d` |

Each use of a session moves its end. Its cookie ends with it, so a session
outlasts a browser restart.

A person's groups, and so staff rights, are re-read only when they sign in
again. Somebody who leaves a group keeps its rights until the session ends, for
at most `session_lifetime`.

Anybody whom the identity provider lets sign in may ask to add a machine. If
they are in neither kind of group, the machine waits for staff. It is connected
then, and says so, but gets nothing until staff approve it on the Approvals
page. If they turn it down, or do not decide within `approval_lifetime`, the
service forgets the machine; its owner can ask again with
`sudo htc-zygote enroll`. Meanwhile its owner can withdraw it on its page.

Staff can also let one person add machines without approval on the Grants
page, for good or until a time, and withdraw it there. A grant names the person
by principal, so they must have signed in once. It takes effect at their next
request, without a new sign-in, and never makes anybody staff. Their machines
that already wait for staff go on waiting. The audit log records each grant (`fleet.grant.created`), each new end of one with the end
before (`fleet.grant.changed`, `Previous`), each withdrawal
(`fleet.grant.withdrawn`), and each machine that joined because of one
(`fleet.machine.authorized`, with `Basis` `grant`).

The page `/info`, linked from the signed-in person's name, shows them their
principal, whether they are staff or may add machines and which configured groups
decided it, every group the identity provider sent at sign-in, and the names (not
the values) of the claims in the userinfo response and in the ID token, and which
of the two the groups came from. Only that person sees their groups. Only staff
see the names of the configured groups; others see which of their own groups
counted. The log
records the number of groups, where they came from and the claim names at each
sign-in.

Only the principal identifies a person. Pages show people by name with the
`email` and `eppn` claims of their last sign-in, which can repeat or pass to
somebody else, and the end of the principal, such as `id 12345`; it shows the
whole principal on hover and copies it on a click. People other than staff see
only the names of others.

### `git`

| Setting | Default | |
|---|---|---|
| `repository` | required | An absolute path, or an https or ssh address |
| `branch` | `main` | |
| `token_file`, `token_user` | , `x-access-token` | For a private https repository |
| `ssh_key_file`, `ssh_known_hosts_file` | | Both are required for ssh |
| `webhook_secret_file` | off | Accept webhooks of GitHub or GitLab at `/webhook/git` |

The repository is checked every minute, and at once on a webhook.

### `pool_tokens`

Off by default. The service can give each machine an HTCondor IDTOKEN with
which to join a pool.

| Setting | Default | |
|---|---|---|
| `enabled` | `false` | |
| `signing_key_file` | required | The file's name is the key's id. `POOL` is refused |
| `trust_domain` | required | The pool's `TRUST_DOMAIN` |
| `identity` | `{host}@TRUST_DOMAIN` | `{host}` is the machine's identifier here |
| `scopes` | `["ADVERTISE_STARTD"]` | |
| `lifetime` | `24h` | |

Make a key with `htc-fleetd keygen FILE`, and copy it under the same name to
`SEC_PASSWORD_DIRECTORY` on the central manager. Allow the identities there:

```
ALLOW_ADVERTISE_STARTD = $(ALLOW_ADVERTISE_STARTD), *@pool.example.org
```

A suspended machine goes on getting tokens, because it needs them to finish its
work. Revoking a machine ends that.

A token stays valid until it expires, also after its machine is revoked. The
machine's page lists the identifiers of its tokens, for use in
`SEC_TOKEN_REVOCATION_EXPR`.

### `database`

Sessions and sign-ins in flight are kept in the database encrypted: who the
person is, their groups, what the identity provider sent, the CSRF token, and
the PKCE verifier and return address of a sign-in. So is the key with which
codes and access tokens for machines are made, which earlier versions kept in
`oauth.key` in `data_dir`; that file is taken in at the first start with a
key, and removed. A file of all zeros, a link, or one that others may read is
refused. Cookies and the `state` of a sign-in are stored only as
hashes. What is deleted from the database is overwritten.

Each row has its own key, which is encrypted under the database's key with
AES-256-GCM. The database's key is made when the service first starts with a
signing key, and is kept in the database encrypted under each available
signing key: `pool_tokens.signing_key_file` if it is set, and those in
`signing_key_files`. Any one of them opens it. A signing key that has no copy
yet gets one at the next start.

| Setting | Default | |
|---|---|---|
| `kek_file` | none | A key that you make, from which the database's key is derived instead. It is never created |
| `signing_key_files` | none | Other signing keys, such as the previous pool key. They sign nothing |

Make a `kek_file` with `openssl rand -hex 32 > FILE`. Like a signing key, it
must belong to the service's user or to `root`, and only a file of `root`'s
may also be readable by the service's group. With signing keys as well, the
database's key is also kept under them, so that the file can later be removed. A database whose key was made
under the signing keys cannot be given a `kek_file` later.

To change the pool key, list the old one in `signing_key_files`, start the
service once, and then remove it.

Both settings are optional. A file named in either that cannot be read keeps
the service from starting, and the error names it; so does
`pool_tokens.signing_key_file`, unless pool tokens are off and the file does
not exist.

Without a signing key or a `kek_file`, sessions are stored unencrypted, the
OAuth key stays in `oauth.key`, and the log says so. They are encrypted when a
key is first available. After that, a session or sign-in that is not
encrypted is deleted when the service starts, and not used.

The service does not start if the database's key is kept only under keys that
are not available, was derived from a `kek_file` that is no longer set, or is
not the key the database was encrypted with (a check kept in the database
tells), rather than make or use a key under which nothing stored could be
read. A database whose key has no such check, made before this version was
released, is refused too. If those keys are lost, stop the service and forget the sessions, the sign-ins in flight,
the OAuth key and the database's key:

```
sqlite3 /var/lib/htc-fleetd/fleet.db 'DELETE FROM sessions; DELETE FROM logins; DELETE FROM secrets; DELETE FROM db_kek_wraps; DELETE FROM kek_metadata; DELETE FROM kek_check'
```

Everybody then signs in again. Machines' codes and access tokens stop working:
machines that are enrolling start again, and machines that have joined get a
new token with their own key at their next request. An upgrade from a version that kept sessions
unencrypted removes them, also from the file and its WAL (at the next start,
if one is cut short), and everybody signs in again. An older version cannot make sessions in a database that this
version has used, so nobody can sign in to it.

### `enrollment`

| Setting | Default | |
|---|---|---|
| `approval_lifetime` | `336h` | How long a machine waits for staff |

A code that a machine shows is good for 15 minutes. One network may make 20
new requests a minute and have 50 open; all together may have 2000 open.

### `audit`

| Setting | Default | |
|---|---|---|
| `keep_routine` | `90d` | Sign-ins, refusals, tokens and offers. Entries about changes are kept for good |
| `keep_people` | `400d` | Name, `email` and `eppn` of a person who has not signed in since, unless they own a machine or have or gave a grant. The audit log keeps the principal |
| `keep_machines` | `400d` | Machines' audit trails |
| `per_machine_mb` | `20` | Trail of one machine |
| `machines_mb` | `10000` | Trails of all machines |
| `read_address` | off | Address on which HTCondor's audit collector may read the journal |
| `condor_config` | `/etc/condor/condor_config` | For `read_address` |

### `logs`

| Setting | Default | |
|---|---|---|
| `keep` | `14d` | |
| `per_machine_mb` | `50` | |
| `total_mb` | `20000` | Logs of all machines |

Beyond a limit the oldest is removed: of the machine that is over its own, and of
the machine that has the most when all together are over theirs.

## Lists of known machines

Staff can let machines join without a person beside each, if they know the
machines' keys from elsewhere, such as the inventory of a device management
service. On the Machine lists page, upload a CSV file whose first line names
the columns:

| Column | Also called | |
|---|---|---|
| `thumbprint` | `fingerprint` | Required. What `htc-zygote key` prints as `Thumbprint` |
| `serial` | `serial number` | The machine's serial number, if known |
| `hostname` | `host name` | Its host name, if known; case does not matter |
| `label` | | Its name in the service; the host name if empty |

Case, spaces, hyphens and underscores in these names do not matter. Commas,
semicolons or tabs separate the columns. Other columns are ignored, except
that a list is refused if the name of one contains `thumb`, `finger`,
`serial`, `host` or `label`, such as `Serial No.`. A list has at most 1000
machines and is good for at most 90 days.

Before approving, the page shows for each machine what the list would do:

- **Joins now**: it is waiting for an answer, and agrees with the list.
- **Joins at its next request**: it asked before, and agrees.
- **Joins when it asks**: it has not asked.
- **Look at it**: it is not approved with the list, because it gives another
  serial number or host name than the list; a person turned it down; it is on
  another open list; a person who may not add machines claimed it; or another
  machine, waiting or in the fleet, gives its serial number or host name.
  Staff may approve such a machine on its own row. One taken from another list
  moves to this one.

The page also shows what each machine said and when its key first asked.

A machine on an approved list joins as soon as it asks, if its serial number
and host name are those of the list. It gets the list's profile and belongs to
the person who approved the list. Each entry admits one machine, once. A
machine that gives another serial number or host name waits for a person, and
so does any machine after the list expired or was withdrawn, or after a person
turned it down. The list's page shows which entries were used, by which
machine, and can take one entry or all that are left off the list.

The audit log records who approved a list and its keys
(`fleet.approval.created`), who withdrew it or took a key off it
(`fleet.approval.withdrawn`, `fleet.approval.key_withdrawn`), and each machine
that joined from one (`fleet.machine.authorized`, with `Basis` `list`).

## Audit log

The Audit log page shows what the service recorded and what machines say about
themselves, and can download either as JSON lines. A machine's owner sees what
is about that machine.

The service records every change and who made it, and sign-ins, refusals, steps
of enrollment, tokens, updates and commits. An entry is written in the same
database transaction as its change. Events have names such as
`fleet.machine.authorized`, which do not change. When refusals are many, some are
only counted, in `fleet.audit.omitted`.

### The journal

The same entries go to `audit/` in `data_dir` as an HTCondor audit journal, whose
records are numbered and each hold the hash of the one before. There the names
start with `app.`, as in `app.fleet.machine.authorized`.

The database comes first. If the service stops before an entry is in the journal,
it adds the entry when it starts again, once. If the journal cannot be written,
the service goes on, the Audit log page says how many entries the journal lacks,
and they are added when it can be written again. A journal file holds up to
10 MB, and 20 full ones are kept. A journal that was replaced or
cut short is reported as `fleet.audit.journal_cut`.

With `read_address`, `condor_auditd` can collect the journal over the network with
the command `AUDIT_READ`. The security settings are those of `condor_config`,
read at the start, with the subsystem name `FLEETD`:

```
ALLOW_READ = auditd@pool.example.org
ALLOW_AUDIT_FLEETD = auditd@pool.example.org
```

A reader needs both. Without `ALLOW_AUDIT_FLEETD` and `ALLOW_AUDIT`, the level
`DAEMON` decides instead of them.

### What machines send

A machine sends the journal that it keeps itself. The service stores the records
byte for byte, checks their numbers and hashes, and shows where records are
missing or were changed. This does not show what somebody who controls the
machine left out or made up; the pages mark these entries as the machine's.

## Logs

Machines send the logs of `htc-zygote` and of the components they run, but not the
output of jobs. The machine's owner can turn that off on the machine. Staff and
the owner can read, search, follow and download them on the machine's page.

They are kept as files in `logs/` in `data_dir`. Lines are cut at 8 KiB, and
control characters are removed. Where a machine dropped lines, the log says how
many. A machine that sends too much is told to wait.

## The repository

```
releases/sample-1.0.json     from: htc-release sign -key KEYFILE DIR
profiles/default.json        a profile named "default"
profiles/canary.json
fleet.json                   optional
```

A profile:

```json
{
  "description": "Machines in the library",
  "release": "sample/1.0",
  "values": {"workers": "2"},
  "owner_may_set": ["workers", "accept_work"]
}
```

All values are strings. A machine's value comes from the machine itself if it
has one, then from its profile, then from the release. Staff may set any
variable of a machine; its owner only those in `owner_may_set`.

A commit is used only if everything in it is valid: each release is signed by
one of `release_keys`, and each profile names a release here and gives it
values it accepts. Otherwise the last good commit stays in force, and the
Configuration page says what is wrong. Links, submodules and files over 4 MiB
are refused.

Check a commit before it is merged:

```
htc-fleetd check-repo -key release.pub /path/to/repository
```

Staff can also have the Configuration page report what a branch would change.
A machine whose own values do not fit a new commit keeps its previous
configuration until somebody changes them.

### `fleet.json`

Settings for the whole fleet. `default_profile` is the profile of a new
machine; it must be a profile of the same commit. Without it, a new machine
has no profile until staff choose one.

The rest is how machines get newer builds of `htc-zygote`. These are the
defaults, except `only_profiles`, which is for every machine if left out:

```json
{
  "default_profile": "default",
  "updates": {
    "offer": true,
    "only_profiles": ["canary"],
    "spread": "24h",
    "stop_after": 3
  }
}
```

Machines are offered an update in turn over the time `spread`, between an hour
and 30 days. After `stop_after` machines could not install it, it is offered to
nobody until staff resume it on the Configuration page.

## Installing htc-zygote

With builds of `htc-zygote`, the service offers them at `/download/` and an
installer at `/install.sh`, both without a sign-in. The builds are, in order of
preference:

1. the files in `zygote_dir`
2. in packages and the container, the files in `/usr/share/htc-fleet/zygote`
3. the files inside the program, in the single-file build.

The files are `htc-zygote-linux-amd64`, `htc-zygote-linux-arm64` and
`update.json`, the signed statement from `htc-release sign-update` that lets
hosts update themselves. If `update.json` is missing or is not for these
builds, no update is offered; `htc-fleetd check` and the Configuration page
say why.

## Development

The web interface is in `web/`, a static export of a Next.js application, and is
part of the program with the build tag `embed_frontend`. Without the tag, the
service has no pages but serves hosts.

```
cd web && npm ci && npm run lint && npm run typecheck && npm test && npm run build && cd ..
rm -rf internal/fleetd/webui/dist && cp -R web/out internal/fleetd/webui/dist
go run -tags embed_frontend ./cmd/htc-fleetd demo
```

For pages that reload as you edit them, run these and open
<http://localhost:3000>:

```
go run ./cmd/htc-fleetd demo -public-url http://localhost:3000
cd web && npm run dev
```

The browser tests start demos of their own:

```
cd e2e/fleetd && npm ci && npx playwright install chromium && npm test
```

`E2E_FLEETD` names a program to test instead of building one, `E2E_BROWSERS` the
browsers (`chromium`, `webkit`, `firefox`), and `E2E_SCREENSHOTS` a directory for
pictures of every page.

`go run ./e2e/fleetd/testhost -url http://localhost:8380` plays a machine that
runs nothing. With `-feed DIR` it also sends an audit trail and logs.
