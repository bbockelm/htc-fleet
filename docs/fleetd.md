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

A host requires https: `-tls-cert` and `-tls-key` name the service's
certificate and key, and the host's `AUTH_SSL_CLIENT_CAFILE` names the
authority that signed the certificate, if the host does not trust it already.

The identity provider is always at `localhost`, so sign in from a browser on
the machine that runs the demo. Do not put the demo on an untrusted network.

## Set it up

The packages install the program, a systemd unit and the sample
[`/etc/htc-fleetd/htc-fleetd.conf`](../packaging/htc-fleetd.conf). It runs as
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
uid. The volume also keeps the [repository](#the-repository) of every
version of `htc-zygote` that the service has offered. Mount keys from a
secret, not from that volume: Kubernetes makes its files
writable by the pod's group, and htc-fleetd refuses a key that others may
change. To be reached from outside the container, set

```
FLEETD_LISTEN_ADDR = :8080
FLEETD_BEHIND_TLS_PROXY = True
FLEETD_TRUSTED_PROXIES = 10.0.0.0/8
```

with the addresses of your proxy. `htc-fleetd healthcheck` reads the
configuration to find the service, and exits 0 if it is well.

### TLS and proxies

Browsers and hosts must use https. Either name a certificate with
`AUTH_SSL_SERVER_CERTFILE` and `AUTH_SSL_SERVER_KEYFILE`, which are read again when they change, or
put a proxy in front. The proxy must

- pass the `Host` header and set `X-Forwarded-For`
- allow a request to last 90 seconds: hosts wait up to a minute for a change.

`FLEETD_TRUSTED_PROXIES` lists the proxies whose `X-Forwarded-For` is believed. With a
wrong list, all hosts share one rate limit, or a client can choose its address.

### Run one copy

The state is an SQLite database, `fleet.db`, in `FLEETD_DATA_DIR`. Run one copy of the
service, on a local file system. To back it up while it runs:

```
sqlite3 /var/lib/htc-fleetd/fleet.db ".backup fleet-backup.db"
```

The sessions in a backup open only with one of the keys in [the database settings](#the-database).

Hosts go on with what they have while the service is away.

## Configuration file

HTCondor configuration, read with the subsystem name `FLEETD`:
`include`, `$(NAME)`, `FLEETD.NAME`, `LOCAL_CONFIG_DIR` and `_CONDOR_NAME` in
the environment work as in HTCondor. `-config` names the file. Without it, the
file is `/etc/htc-fleetd/htc-fleetd.conf`, or `/etc/htc-fleetd/htc-fleetd.json`
while that exists and is not the sample that a package installed, unchanged.
A file whose name ends in `.json`, or that starts with `{`, is [the JSON
form](#the-json-form).

File names are used as written, as in HTCondor: a relative one is taken from
the directory that htc-fleetd runs in. Times of settings that start with
`FLEETD_` are Go durations with a unit, such as `90s`, `15m`, `8h` or `1h30m`.
A time in seconds, such as `172800` or `48 * $(HOUR)`, as earlier releases
wrote, is read with a warning that gives the duration. Times of HTCondor's own settings are seconds, and may be written like
`8 * $(HOUR)`. Lists are separated by commas or spaces; lists of groups by
commas only. A list may also be a JSON array. A name that starts with `FLEETD_`
or `FLEET_` and is not a setting is a warning, but for HTCondor's settings of
every daemon, such as `FLEETD_LOG` and `FLEETD_ARGS`.

On a central manager, `-config /etc/condor/condor_config` reads the pool's own
configuration. Then set `FLEETD_DATA_DIR`, and set `FLEETD.NAME`, not `NAME`, for any other
setting that the pool has. htc-fleetd reads its signing key's name only from
`FLEETD.SEC_TOKEN_ISSUER_KEY`: `SEC_TOKEN_ISSUER_KEY` alone is the pool's.

| Setting | Default | |
|---|---|---|
| `FLEETD_URL` | required | Scheme and host that browsers and hosts use |
| `FLEETD_LISTEN_ADDR` | `127.0.0.1:8080` | Address to serve on |
| `AUTH_SSL_SERVER_CERTFILE`, `AUTH_SSL_SERVER_KEYFILE` | none | Certificate and key, one file each. Setting them turns on https for the web listener; the audit reader uses them too. HTCondor's default is not used |
| `FLEETD_BEHIND_TLS_PROXY` | `False` | Allow plain http on an address other than loopback |
| `FLEETD_TRUSTED_PROXIES` | `127.0.0.1, ::1` | Addresses or prefixes of proxies |
| `FLEETD_DATA_DIR` | required | Where the database is |
| `SPOOL` | none | Where the database is if `FLEETD_DATA_DIR` is not set. HTCondor's default is not used |
| `FLEET_RELEASE_KEYS` | required | Public keys that may sign releases, updates and endorsements: file names, or the keys themselves |
| `FLEETD_ZYGOTE_DIR` | see [Installing htc-zygote](#installing-htc-zygote) | Builds and packages of `htc-zygote` to offer |

### The JSON form

Earlier releases read JSON, and this release still does, with a warning. The
next one will not. To convert a file:

```
htc-fleetd convert-config /etc/htc-fleetd/htc-fleetd.json > htc-fleetd.conf
```

It prints the same configuration, with absolute file names. With the audit
reader on, `audit.condor_config` comes first: copied in, or included if it
reads other files. Where it is copied, a setting that it already gives is not
written again. Where it is included, each of HTCondor's settings that
htc-fleetd reads is written as `FLEETD.NAME`, with its default if the JSON
file has none. The files that it reads after the converted file, such as those
in its `LOCAL_CONFIG_DIR`, change these only by setting `FLEETD.NAME`; they
can change any setting named `FLEETD_`.
A conversion that would change a setting of the audit reader, or one of
htc-fleetd's, is an error, and so is a signing key in a directory with other
files of htc-fleetd's. Each of `database.signing_key_files` must be in the
directory of `pool_tokens.signing_key_file`, which becomes
`SEC_PASSWORD_DIRECTORY`; other files there are named in a warning, since they
keep the database's key as well.
`default_profile` is left out: set `FLEET_DEFAULT_PROFILE` in
[`fleet.conf`](#fleetconf). Check the
result with `htc-fleetd check -config htc-fleetd.conf`, put it in place, and
remove the `.json`.

These JSON settings are no longer read. A file that has them is accepted, with
a warning:

- `git.poll_interval`, `enrollment.code_lifetime`, `enrollment.per_minute`,
  `enrollment.max_per_source`, `enrollment.max_total`,
  `audit.journal_file_mb`, `audit.journal_files`: now fixed.
- `default_profile`: now `FLEET_DEFAULT_PROFILE` in [`fleet.conf`](#fleetconf).
  While the repository sets none, the JSON file's is used.

### Sign-in

| Setting | Default | |
|---|---|---|
| `FLEETD_OAUTH2_ISSUER`, `FLEETD_OAUTH2_CLIENT_ID` | required | The identity provider |
| `FLEETD_OAUTH2_CLIENT_SECRET_FILE` | none | |
| `FLEETD_OAUTH2_SCOPES` | `openid, profile, email` | |
| `FLEETD_OAUTH2_IDENTITY_CLAIM` | `sub` | What identifies a person. `email` is refused |
| `FLEETD_OAUTH2_GROUPS_CLAIM` | `groups` | Claim with the list of groups |
| `FLEETD_STAFF_GROUPS` | required | May do everything |
| `FLEETD_ENROLL_GROUPS` | none | May add machines without approval |
| `FLEETD_SESSION_IDLE` | `48h` | A session ends this long after its last use |
| `FLEETD_SESSION_LIFETIME` | `720h` | and at the latest this long after the sign-in; at most 30 days |

Each use of a session moves its end. Its cookie ends with it, so a session
outlasts a browser restart.

A person's groups, and so staff rights, are re-read only when they sign in
again. Somebody who leaves a group keeps its rights until the session ends, for
at most `FLEETD_SESSION_LIFETIME`.

Anybody whom the identity provider lets sign in may ask to add a machine. If
they are in neither kind of group, the machine waits for approval: by staff,
or by a team or institution they choose (see
[Approvers](#approvers-of-teams-and-institutions)). It is connected then, and
says so, but gets nothing until it is approved on the Approvals page. If they turn it down, or do not decide within `FLEETD_APPROVAL_LIFETIME`, the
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

### The repository

| Setting | Default | |
|---|---|---|
| `FLEETD_REPOSITORY` | required | An absolute path, or an https or ssh address |
| `FLEETD_REPOSITORY_BRANCH` | `main` | |
| `FLEETD_REPOSITORY_TOKEN_FILE` | none | For a private https repository |
| `FLEETD_REPOSITORY_TOKEN_USER` | `x-access-token` | The user name sent with the token |
| `FLEETD_REPOSITORY_SSH_KEY_FILE`, `FLEETD_REPOSITORY_SSH_KNOWN_HOSTS_FILE` | none | Both are required for ssh |
| `FLEETD_WEBHOOK_SECRET_FILE` | off | Accept webhooks of GitHub or GitLab at `/webhook/git` |

The repository is checked every minute, and at once on a webhook.

### Pool tokens

Off by default. The service can give each machine an HTCondor IDTOKEN with
which to join a pool.

| Setting | Default | |
|---|---|---|
| `FLEETD_POOL_TOKENS` | `False` | |
| `SEC_PASSWORD_DIRECTORY` | HTCondor's | Where the signing key is |
| `FLEETD.SEC_TOKEN_ISSUER_KEY` | none | The name of the signing key's file, which is also the key's id. Required for pool tokens. `POOL` is refused |
| `TRUST_DOMAIN` | HTCondor's, `$(UID_DOMAIN)` | The pool's `TRUST_DOMAIN` |
| `FLEETD_POOL_TOKEN_IDENTITY` | `{host}@$(TRUST_DOMAIN)` | `{host}` is the machine's identifier here |
| `FLEETD_POOL_TOKEN_AUTHZ` | `ADVERTISE_STARTD` | Authorization levels of a token. `DAEMON`, `ADMINISTRATOR`, `CONFIG` and `NEGOTIATOR` are refused |
| `SEC_ISSUED_TOKEN_EXPIRATION` | `4 * $(HOUR)` | How long each token is good for. In HTCondor it is the most that a daemon grants, and unset by default |

Make a key with `htc-fleetd keygen FILE`, and copy it under the same name to
`SEC_PASSWORD_DIRECTORY` on the central manager. With pool tokens off, a key
that `FLEETD.SEC_TOKEN_ISSUER_KEY` names is still one of [the database's](#the-database).
Keep `SEC_PASSWORD_DIRECTORY` for signing keys only. Allow the identities there:

```
ALLOW_ADVERTISE_STARTD = $(ALLOW_ADVERTISE_STARTD), *@pool.example.org
```

A suspended machine goes on getting tokens, because it needs them to finish its
work. Revoking a machine ends that.

A token stays valid until it expires, also after its machine is revoked. The
machine's page lists the identifiers of its tokens, for use in
`SEC_TOKEN_REVOCATION_EXPR`.

### Advertising machines

Off by default. htc-fleetd can send an ad for each machine to the collectors of
`COLLECTOR_HOST`, so that `condor_status` shows them. It needs
`FLEETD_ADVERTISE_HOSTS` as well, because a central manager's own configuration
sets `COLLECTOR_HOST`.

| Setting | Default | |
|---|---|---|
| `FLEETD_ADVERTISE_HOSTS` | `False` | |
| `COLLECTOR_HOST` | none | The collectors, as in HTCondor. HTCondor's default is not used |
| `UPDATE_INTERVAL` | `5 * $(MINUTE)` | How often every ad is sent. A machine's ad is also sent about a minute at most after it changes |
| `FLEETD.SEC_TOKEN_DIRECTORY` | none | The directory of htc-fleetd's token for the collectors. `SEC_TOKEN_DIRECTORY` alone is not used |

A machine is advertised while it is enrolled, to each collector that the
`pool` of the configuration it runs lists, or to all of them if it has no
`pool`. Until htc-fleetd knows what a machine runs, after its first report
since htc-fleetd started, it is not advertised. `COLLECTOR_HOST` and `pool`
are lists of `host`, `host:port`, `host:port?sock=name` or `<host:port?...>`;
host names are compared without case, the port is 9618 unless given, and
collectors behind one port with different `sock` names are different. When a
machine is revoked or stops matching, its ad is removed there. When
htc-fleetd stops, the ads stay until they expire, after three times
`UPDATE_INTERVAL`. The ads have no `MyAddress`. A collector that cannot be
reached is tried again after 30 seconds, then after twice as long each time,
up to `UPDATE_INTERVAL`, and is sent every ad once it answers. A collector that
is slow to answer holds up no other.

htc-fleetd connects with HTCondor's `SEC_CLIENT_*` settings and offers only the
token in `FLEETD.SEC_TOKEN_DIRECTORY`, which must be apart from
`SEC_PASSWORD_DIRECTORY`, `FLEETD_DATA_DIR` and `FLEETD_ZYGOTE_DIR`. Issue the token on
the central manager, for an identity outside the machines' trust domain, and
allow it only `DAEMON` at the collector:

```
condor_token_create -key POOL -identity fleetd@fleet-collector.example.org > token
COLLECTOR.ALLOW_DAEMON = $(ALLOW_DAEMON), fleetd@fleet-collector.example.org
```

The machines' tokens never have `DAEMON`.

The machines' ads have `MyType` `"HTCFleetHost"` and the machine's identifier
for `Name`; htc-fleetd's own has `MyType` `"HTCFleetd"` and the host of
`FLEETD_URL`. Every user of the pool can read them, so they leave out the
owner, label and address, and no text that a machine sends goes in unless it
has one of a few known forms. They have no `Machine`, nor the machine's host
name, product, GPU or operating system. To list them:

```
condor_status -any -constraint 'MyType == "HTCFleetHost"' -af Name FleetState FleetProfile FleetPool
```

| Attribute | Type | From | |
|---|---|---|---|
| `FleetState`, `FleetStateText` | string | htc-fleetd | As on the machine's page, such as `running` or `offline`, but the text never quotes the machine |
| `FleetProfile`, `FleetPool` | string | htc-fleetd | |
| `FleetSuspended` | boolean | htc-fleetd | |
| `FleetReleaseDigest`, `FleetGeneration` | string | htc-fleetd | What it runs |
| `FleetLastHeardFrom` | integer | htc-fleetd | Seconds since 1970 |
| `FleetZygoteVersion` | string | the machine | Only a release's form, such as `v1.2.3` or `v1.2.3-rc.4` |
| `FleetArch` | string | the machine | Only `amd64` or `arm64` |
| `FleetSelfUpdate` | string | the machine | Only `on`, `off` or `package` |
| `FleetOwnerPaused`, `FleetRolledBack`, `FleetSendsLogs` | boolean | the machine | |
| `FleetRefused`, `FleetUpdateFailing` | boolean | the machine | It refused its configuration; an update of htc-zygote failed. Its message is left out |
| `FleetDockerFailing`, `FleetSendFailing`, `FleetIsolationFailing` | boolean | the machine | It cannot use Docker; it cannot send its audit trail or logs; the isolation of its release's networks is not in place. Its message is left out |
| `FleetFailedComponents` | string | the machine | Only names of the release's components, separated by commas |
| `FleetAuditWaiting`, `FleetLogsWaiting` | integer | the machine | Audit records and log lines not yet sent; never below 0 |

An empty string is left out. htc-fleetd's ad has `FleetURL`, `FleetVersion`,
`FleetCommit`, `FleetCommitTime`, `FleetHostsAdvertised` and a count of
machines for each state, such as `FleetHostsRunning` and `FleetHostsRolledBack`.

### Checking machines in their pools

On by default. htc-fleetd asks the collector of each machine's pool for the
machines' ads, and a machine that should be in its pool and is not has the
state "Not in pool" on its page and in the lists, for its owner and staff.

| Setting | Default | |
|---|---|---|
| `FLEETD_POOL_CHECK` | `True` | |
| `FLEETD_POOL_CHECK_INTERVAL` | `5m` | How often each collector is asked. At least a minute |

A machine's pool is the `pool` of the configuration it runs, or failing that
the release's setting of the central manager, such as `CONDOR_HOST`. Each
interval, htc-fleetd sends each collector that should have machines' ads one
query for slot ads, but for dynamic slots, with only `AuthenticatedIdentity`,
`Name`, `Machine` and `LastHeardFrom`, and at most 16 ads for each machine and
64 more. A collector that no machine should be in is not asked. The query
needs `READ` at the collector. htc-fleetd connects with HTCondor's
`SEC_CLIENT_*` settings and offers only the token in
`FLEETD.SEC_TOKEN_DIRECTORY`, if that is set; `SEC_TOKEN_DIRECTORY` alone is
not used.

A machine should be in its pool while it is enrolled and connected, runs its
latest configuration without a problem, is not paused or suspended, says that
jobs may start or run, and its components started 15 minutes ago or more. A
machine with a pool token from htc-fleetd that is still valid is known by the
identity of its token, `FLEETD_POOL_TOKEN_IDENTITY`, which the collector
records as `AuthenticatedIdentity`. Such a machine is looked for only at a
collector that has sent an ad with the identity of one of htc-fleetd's tokens
since htc-fleetd started. Another machine is known by its host name: an ad
whose `Machine`, or host in `Name`, begins with the first part of the
machine's host name, whole or followed by `-`.

A machine that the collector lacks in two rounds in a row has a problem, such
as "cm.example.org has no ad from this machine." If the machine's HTCondor
log (`condor` on a Mac, `ep` on Linux and WSL) has a line from the last 30
minutes that an update did not reach a collector, the notice to staff and
htc-fleetd's log add it, with the collector's address and port alone; the
state does not. The problem ends at the first round that
finds the machine, or in which it should not be in its pool. A collector that
cannot be asked gives no machine a problem, and ends those of its machines;
htc-fleetd logs a warning at most every 10 minutes while that lasts. The ad of
a machine with the problem has `FleetState` `"not-in-pool"`, and a text that
does not quote the machine.

### The database

Sessions and sign-ins in flight are kept in the database encrypted: who the
person is, their groups, what the identity provider sent, the CSRF token, and
the PKCE verifier and return address of a sign-in. So is the key with which
codes and access tokens for machines are made, which earlier versions kept in
`oauth.key` in `FLEETD_DATA_DIR`; that file is taken in at the first start with a
key, and removed. A file of all zeros, a link, or one that others may read is
refused. Cookies and the `state` of a sign-in are stored only as
hashes. What is deleted from the database is overwritten.

Each row has its own key, which is encrypted under the database's key with
AES-256-GCM. The database's key is made when the service first starts with a
signing key, and is kept in the database encrypted under each available
signing key: every file in `SEC_PASSWORD_DIRECTORY` but directories and names
that start with `.`, as HTCondor reads it. HTCondor's own `POOL` key is one of
them when it is there and the service can read it. The directory is used if the
configuration sets it, or if `FLEETD.SEC_TOKEN_ISSUER_KEY` names a key in it.
Any one of the keys opens the database's key. A signing key that has no copy
yet gets one at the next start.

| Setting | Default | |
|---|---|---|
| `FLEETD_DATABASE_KEK_FILE` | none | A key that you make, from which the database's key is derived instead. It is never created |

Make a `FLEETD_DATABASE_KEK_FILE` with `openssl rand -hex 32 > FILE`. Like a signing key, it
must belong to the service's user or to `root`, and only a file of `root`'s
may also be readable by the service's group. With signing keys as well, the
database's key is also kept under them, so that the file can later be removed. A database whose key was made
under the signing keys cannot be given a `FLEETD_DATABASE_KEK_FILE` later.

To change the pool key, add the new key to `SEC_PASSWORD_DIRECTORY`, start the
service once, and then remove the old one.

Both are optional. A file in `SEC_PASSWORD_DIRECTORY` that cannot be read or
is not a usable key, such as one shorter than 32 bytes, is passed over with a
warning that names it; the service does not start if no usable key remains.
With pool tokens on, the key of `FLEETD.SEC_TOKEN_ISSUER_KEY` must be usable.
With pool tokens off, a `SEC_PASSWORD_DIRECTORY` or a key of
`FLEETD.SEC_TOKEN_ISSUER_KEY` that does not exist is not used, and one that
cannot be used is passed over with a warning. `FLEETD_DATABASE_SIGNING_KEYS`, of an earlier release,
is ignored with a warning.

Without a signing key or a `FLEETD_DATABASE_KEK_FILE`, sessions are stored unencrypted, the
OAuth key stays in `oauth.key`, and the log says so. They are encrypted when a
key is first available. After that, a session or sign-in that is not
encrypted is deleted when the service starts, and not used.

The service does not start if the database's key is kept only under keys that
are not available, was derived from a `FLEETD_DATABASE_KEK_FILE` that is no longer set, or is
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

### Enrollment, the audit log and logs

| Setting | Default | |
|---|---|---|
| `FLEETD_APPROVAL_LIFETIME` | `336h` | How long a machine waits for approval |
| `FLEETD_MAX_APPOINTMENT` | `8760h` | The longest that an institution's admin, or an approver of a team or institution, is appointed for at once |
| `FLEETD_AUDIT_KEEP_ROUTINE` | `2160h` | Sign-ins, refusals, tokens and offers. Entries about changes are kept for good |
| `FLEETD_AUDIT_KEEP_PEOPLE` | `9600h` | Name, `email` and `eppn` of a person who has not signed in since, unless they own a machine or have or gave a grant. The audit log keeps the principal |
| `FLEETD_AUDIT_KEEP_MACHINES` | `9600h` | Machines' audit trails |
| `FLEETD_AUDIT_MACHINE_MB` | `20` | Trail of one machine |
| `FLEETD_AUDIT_TOTAL_MB` | `10000` | Trails of all machines |
| `FLEETD_COMMAND_LISTEN_ADDR` | off | Address on which HTCondor's audit collector may read the journal |
| `FLEETD_MACHINE_LOGS_KEEP` | `336h` | Machines' logs |
| `FLEETD_MACHINE_LOGS_MACHINE_MB` | `50` | Logs of one machine |
| `FLEETD_MACHINE_LOGS_TOTAL_MB` | `20000` | Logs of all machines |
| `FLEETD_ACTIVITY_KEEP` | `2160h` | What machines did, by the minute and by the hour, and the jobs that ran. Totals by the day are kept for good |
| `FLEETD_ACTIVITY_MACHINE_MB` | `10` | What one machine did by the minute |

A code that a machine shows is good for 15 minutes. One network may make 20
new requests a minute and have 50 open; all together may have 2000 open.

Beyond a limit the oldest is removed: of the machine that is over its own, and of
the machine that has the most when all together are over theirs.

## Teams and institutions

A team is a group of people whose machines count together on the leaderboard.
Anybody signed in can create one and becomes its lead. A new team is seen only
by its members and staff until staff make it visible; a person may have at
most 5 teams of their own that are not visible yet. Staff may make a team
visible as they create it. Anybody signed in sees a visible team: its name, its
institution, how many machines count toward it, and their totals. Who is in a team only its members and staff see.

A name has 1 to 80 characters, at least one a letter or a digit, and no
control characters or characters that show as blank. Names that look alike
are the same name: case, runs of spaces, kinds of dash, full-width forms, and
Cyrillic and Greek letters that look like Latin ones do not tell them apart.
Two visible teams cannot have the same name, nor two teams of one person that
are not visible yet; staff cannot make a team visible while a visible team has
its name. Staff rename and delete teams and institutions.

Others ask to join a team; a lead or staff lets them in or turns them down.
A person may ask 20 times a day, to join teams and for teams to join
institutions together; asking again with the same note is not another ask. A
request that nobody decides lapses after 90 days. Who asked may withdraw the
request even after staff hide the team. Leads also remove members and make
other members leads. A member may leave. A team that others are in always has
a lead: its only lead must make someone else a lead before leaving or
stepping down. A team that is not visible yet and that nobody is in any longer
is deleted.

Each machine counts toward at most one team, chosen on its page by its owner
among the teams they are in, or by staff, among the same teams. The owner may
change it once every 7 days; staff at any time. When the owner leaves a team,
or is removed, or the team is deleted, or the machine is revoked, it stops
counting toward the team. Hours stay with the team that a machine counted
toward at the time. Only visible teams count on the leaderboard, for teams and
for institutions; a team that staff hide again takes its hours off the board.

Staff create institutions and name their admins: people, who must have signed
in once, and groups. Admin groups must be groups that CILogon's COmanage
manages, so that nobody can add themselves to one. A group's name has at most
196 bytes, and matches only a group of exactly that name. A member of an
admin group counts from a sign-in with that group. A team's lead asks for the
team to join an institution, and may withdraw the request; one of its admins
or staff decides. Admins see which team asks, and not who in it asked. A team
is in at most one institution, and counts toward it while it is in it. Admins
and staff remove a team; a lead takes it out. Staff put any team into an
institution at once, when they create it or later. A team in another
institution moves to it; a request of the team's to join one ends.

The audit log records each change: `fleet.team.created`, `fleet.team.shown`,
`fleet.team.hidden`, `fleet.team.asked`, `fleet.team.withdrawn`,
`fleet.team.joined`, `fleet.team.declined`, `fleet.team.left`,
`fleet.team.removed`, `fleet.team.lead`, `fleet.team.renamed`,
`fleet.team.deleted`, `fleet.machine.team` (with `Previous`, on the machine),
`fleet.institution.created`, `fleet.institution.admins`,
`fleet.institution.asked`, `fleet.institution.withdrawn`,
`fleet.institution.joined` (with `Previous` when staff move a team),
`fleet.institution.declined`, `fleet.institution.left`,
`fleet.institution.renamed` and `fleet.institution.deleted`.

### Approvers of teams and institutions

A team or institution can approve the machines of its people. Staff appoint
the admins of an institution; staff and an institution's admins appoint its
approvers and those of its teams; only staff appoint approvers of a team in no
institution. Leads are not approvers. An appointment names a person, who must
have signed in once, or a group, and ends at a time no more than
`FLEETD_MAX_APPOINTMENT` away; it can be extended, or ended at once, on the
Approvers page. Admins named before appointments
had ends get one `FLEETD_MAX_APPOINTMENT` after the service first starts with
this knob.

Someone who may not add machines themselves chooses, when accepting a machine,
whether staff or one of their teams, or a team's institution, approves it. The
owner can change the choice on the machine's page while it waits. Approvers of
the team or institution asked, and staff, approve or turn it down on the
Approvals page; an owner who approves for what they ask has the machine join
at once. Staff are notified only of machines that ask staff.

An approved machine is held by the team or institution that approved it, and
by the team's institution. It counts toward that team, or a team of that
institution, and only staff move it out. Its owner, staff, and approvers of a
team or institution that holds it can unenroll it: it stops and waits for
approval again, with its key. A machine stays held by the teams and
institutions that it was in while held, so each of them can unenroll it.

When a team leaves its institution, its machines stay with the team, and the
institution still holds them. Approvers that the institution's admins
appointed for the team end; those that staff appointed stay. When the owner
leaves the machine's team, the machine leaves the team and stays approved. A
deleted team or institution no longer holds machines; they stay approved.

The audit log records each appointment and each new end (`fleet.appointment.made`),
each end (`fleet.appointment.ended`), each ask (`fleet.machine.sponsor`), and
each unenrollment (`fleet.machine.unenrolled`). An approval by an approver is
`fleet.machine.authorized` with `Basis` `team` or `institution` and the
`Sponsor`.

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

The same entries go to `audit/` in `FLEETD_DATA_DIR` as an HTCondor audit journal, whose
records are numbered and each hold the hash of the one before. There the names
start with `app.`, as in `app.fleet.machine.authorized`.

The database comes first. If the service stops before an entry is in the journal,
it adds the entry when it starts again, once. If the journal cannot be written,
the service goes on, the Audit log page says how many entries the journal lacks,
and they are added when it can be written again. A journal file holds up to
10 MB, and 20 full ones are kept. A journal that was replaced or
cut short is reported as `fleet.audit.journal_cut`.

With `FLEETD_COMMAND_LISTEN_ADDR`, `condor_auditd` can collect the journal over the network with
the command `AUDIT_READ`. The security settings (`SEC_*`, `ALLOW_*`) are those
of the same configuration, read at the start; in the JSON form, those of
`audit.condor_config` (default `/etc/condor/condor_config`):

```
ALLOW_READ = auditd@pool.example.org
ALLOW_AUDIT_FLEETD = auditd@pool.example.org
```

A reader needs both. Without `ALLOW_AUDIT_FLEETD` and `ALLOW_AUDIT`, the level
`DAEMON` decides instead of them.

The reader takes every file in `SEC_PASSWORD_DIRECTORY` for a signing key, and
machines' pool tokens authenticate to it, so `FLEETD_POOL_TOKEN_AUTHZ` should
not include `READ` when `ALLOW_READ` or `ALLOW_AUDIT` could match a machine's
identity.

### What machines send

A machine sends the journal that it keeps itself. The service stores the records
byte for byte, checks their numbers and hashes, and shows where records are
missing or were changed. This does not show what somebody who controls the
machine left out or made up; the pages mark these entries as the machine's.

## Logs

Machines send the logs of `htc-zygote` and of the components they run, but not the
output of jobs. The machine's owner can turn that off on the machine. Staff can
read, search, follow and download every log on the machine's page, as sent. The
owner and approvers can read those of `htc-zygote` (`agent`), `guard`, `watch` and
`windows`. The logs of HTCondor (`condor` on a Mac, `ep` on Linux and WSL), of the
Pelican cache (`cache`) and of any other component are for staff only: they are not
listed for others, and the page, downloads, the API and MCP refuse them.

They are kept as files in `logs/` in `FLEETD_DATA_DIR`. Lines are cut at 8 KiB, and
control characters are removed. Where a machine dropped lines, the log says how
many. A machine that sends too much is told to wait.

htc-fleetd's own log has a line for each change in a machine's reports that
its page lists, with the machine's identifier, name and host name: a warning
when it refused its configuration, rolled back, could not update htc-zygote,
or a component failed. Past 20 lines at once, a machine gets 6 a minute; the
next line says how many were left out.

## Activity

Machines send what they did: when they were in which state; by the hour the
processor core-hours and GPU-hours of jobs, how many jobs finished or had to
stop, and the data that jobs moved; and the jobs that ended, each with its
access point, job ID and project, when it started and ended, and whether it
finished or had to stop. The states are `working` (jobs run),
`paused` (by the owner or by staff, or outside the machine's lending hours), `problem`, `updating`, `owner` (jobs are
kept off for the owner) and `ready`. A time that no machine's record covers is
`off`.

A batch holds at most 2000 records, and an interval is at most a day long.
A batch that is much work is taken in part, and the machine sends the rest
again; each record counts against the machine's share as 256 bytes. Time that
the service already has, from before the machine joined, or more than 5
minutes after the service's clock is not taken. Intervals of one state that
meet become one; a time shorter than 10 seconds that meets none of its state
is left out. A machine counts an hour by source, such as one run of its
sampler, and sends each source's totals for the hour so far; the service keeps
the largest of each, so a record sent twice counts once. Hours of days that
ended more than five days ago are not taken. An hour adds up to no more than
the machine says it can do: an hour of states, 3600 core-seconds for each
processor core it reports (at most 512, or 8 if it reports none), 3600
GPU-seconds for each GPU (at most 64), 100,000 jobs and 100 Gbit/s each way.
Jobs come with an hour's record, at most 100 in one, and are taken when the
hour is; each run of a job is kept once. A job without an ID of the form
`cluster.proc`, that ended before the machine joined or in the future, is
left out.

The service keeps the states and the hours for `FLEETD_ACTIVITY_KEEP`, and
totals by the day for good, also once a machine is removed. A day's totals
name the machine's owner until the service forgets the person. The intervals
of a machine past `FLEETD_ACTIVITY_MACHINE_MB` are removed oldest first; its
hours stay. Records from before `FLEETD_ACTIVITY_KEEP` are dropped. Of a
machine's jobs, the last 1000 are kept, for `FLEETD_ACTIVITY_KEEP`.

A machine's owner and staff read its activity for the last 24 hours or 7 days,
with the updates, rollbacks, drains and pauses from its audit trail, the jobs
that ended, and
compared with the 24 hours or 7 days before when the machine reported in
the first day of those. Owners see the data that jobs
moved only by whole days (UTC) that are over: the totals say which days they
count. Staff see it by the hour, today's too.
Staff read the hours of any set of machines, summed. Owners read those of
their own machines, summed, with the updates, rollbacks and drains among them.

## Leaderboard

The leaderboard ranks people, teams and institutions by the GPU-hours or the
processor core-hours that jobs used on their machines, over the last 7 days or
all time. The other of the two breaks ties; equal totals share a rank. Offered
hours, in which a machine was ready for jobs with or without one running, and
the jobs that finished, not counting those that were stopped, are shown and
not ranked. Jobs that a machine's owner sends to it count. Hours
stay with the owner, the team and the institution of their time. The hour in
which a machine changed teams is divided between them by time.

Anybody signed in reads it. A person is "A contributor" to others until they
choose a name to show, of at most 40 characters, on the Leaderboard page.
Others see how many machines a person has and their products, and neither the
machines' names nor the person's identifier. Staff see who each person is.

The leaderboard's chart shows the last 7 days, hour by hour, in GPU-hours or
processor core-hours, by team or by institution: the 5 visible teams, or the
5 institutions with a visible team, that gave the most, then all else as
Other. Machines count toward the team of their time, as on the leaderboard of
teams, and toward its institution then if the team is visible. Other is what
machines gave in all other teams, in teams that are not visible or are gone,
toward no institution, and in no team. The chart names no team that is not
visible, and nobody. It is the same for everybody, and kept for a minute.

The audit log records `fleet.leaderboard.named`.

### Public leaderboard

| Setting | Default | |
|---|---|---|
| `FLEETD_PUBLIC_LEADERBOARD` | `False` | Serve the leaderboard to anybody, without signing in, at `/public/leaderboard` |

The public leaderboard ranks teams and institutions, with the same rankings
and periods, and has the fleet's totals for the period and the leaderboard's
chart, by team or by institution. It shows no person. It names every visible
team, and every institution with a visible team. All else is one entry
without a rank, Other teams or Other institutions: what machines did in teams
that are not visible or are gone, toward no institution, and in no team. It
has the number of its machines, and not their products. The totals are the
sum of the entries. It never shows who a person is, their machines'
names, or a team's members. The landing page shows it too. An answer is kept
for a minute. Off, its page and its API answer 404.

`GET /web/v1/public/leaderboard?unit=teams|institutions&period=&by=` and
`GET /web/v1/public/leaderboard/hours?unit=teams|institutions&by=` are its
API; `GET /web/v1/leaderboard/hours` takes `unit` too.

## Slack notifications

| Setting | Default | |
|---|---|---|
| `FLEETD_SLACK_WEBHOOK_FILE` | off | File with the https address of a Slack incoming webhook |

htc-fleetd posts to the webhook when a machine waits for staff approval, an
update of htc-zygote stops, a commit of the repository is refused, a Windows
PC reports a problem after reporting none, a person who is not staff creates
a team, the audit journal is found cut short or replaced, a machine's
audit trail is found broken, and a machine is found missing from its pool,
the last two at most once a day for each machine. Each message says what happened and links to the page where
staff act; nothing can be done from Slack. Notices of one kind within 30
seconds are one message, which lists 10 and counts the rest, and messages of
one kind are at least 5 minutes apart. A post that fails is tried again for
15 minutes. What was pending when htc-fleetd starts is not posted. The
Configuration page shows whether notifications are on and the last delivery.
There, staff can send a test message, which is posted at once and tried only once, at most one every 10 seconds; the audit log records it as `fleet.notifications.tested` or `fleet.notifications.test_failed`.

To make the webhook, create a Slack app at <https://api.slack.com/apps>, turn
on Incoming Webhooks, add a webhook to the channel, and copy its address into
a file that only htc-fleetd can read:

```
FLEETD_SLACK_WEBHOOK_FILE = /etc/htc-fleetd/slack-webhook
```

The file is read for each message, so a new address takes effect without a
restart.

## Reading from the command line

A person can read what they see on the pages from a command line, with
`htc-fleetd`:

```
htc-fleetd login https://fleet.example.org
htc-fleetd machines
htc-fleetd status MACHINE
htc-fleetd logs -tail 200 MACHINE COMPONENT
```

`login` prints a link and a code. The person opens the link in a browser where
they are signed in, checks the code and allows the tool. The tool then has an
access token that reads as that person: their own machines, or every machine
for staff, as the pages decide at each request. It cannot change anything. The
token lasts an hour, and ends sooner when the person signs out of the browser
session that allowed it. It is kept in `htc-fleet/logins.json` in the person's
configuration directory, readable only by them. `-json` prints what the API
returns. `status` shows a release that the machine's allow settings hold back,
and where each of its settings comes from, but not its allow policy.

The service URL is `https`; `http` only to the same machine. The tool prints
the control characters in what a machine sends as escapes such as `\x1b`.
`logs -raw` prints log lines as sent, and only to a file or a pipe.

The API is under `/api/v1/machines`, with scope `person`; see `api/person.go`.
A host's token does not work there, nor a person's in the host API. The audit
log records each tool that a person allows (`fleet.tool.approved`) or refuses
(`fleet.tool.refused`), and each token it gets (`fleet.tool.token`).

## Reading with Claude

Apps such as Claude read the same over MCP, at `/mcp`. In Claude Code:

```
claude mcp add --transport http fleet https://fleet.example.org/mcp
```

In claude.ai, add a custom connector with the URL
`https://fleet.example.org/mcp`.

The app opens a page of the service. The person signs in, sees the app's name,
the host its description is on and the host the browser returns to, and allows
it or not. The app then reads as that person, as the command-line tool does:
their own machines, or every machine for staff. Its tools only read: machines,
one machine in detail, a machine's logs and audit log, and, for staff, the
machines waiting for approval, the update of htc-zygote, the fleet's activity
and the state of the repository. Staff tools link to the pages where staff act.

An app is named by the URL of its description, a Client ID Metadata Document,
which the service fetches over https from a public address. A token works at
`/mcp` only. Access tokens last an hour. The app's access ends
`FLEETD_MCP_APP_IDLE` after its last use, `FLEETD_MCP_APP_LIFETIME` after the
person allowed it, when the person removes it on the Connected apps page
(staff see and remove everyone's there), or when a refresh token or code of it
is used a second time. Signing out of the browser does not end
it. The app reads as staff only while the person's last sign-in, at the
approval or since, said so and is no older than `FLEETD_SESSION_LIFETIME`.

The audit log records each app that a person allows (`fleet.app.approved`),
refuses (`fleet.app.refused`) or removes (`fleet.app.revoked`), each app's
access that ends on its own, with why (`fleet.app.revoked`), and each access
token it gets with a code (`fleet.app.token`).

| Setting | Default | |
|---|---|---|
| `FLEETD_MCP` | `True` | Serve `/mcp` |
| `FLEETD_MCP_CLIENT_DOMAINS` | any | Domains whose apps may connect, and their subdomains; `.example.org` for the subdomains only |
| `FLEETD_MCP_APP_IDLE` | `336h` | A connected app's access ends this long after its last use |
| `FLEETD_MCP_APP_LIFETIME` | `2160h` | A connected app's access ends at the latest this long after the person allowed it |

## The repository

```
releases/sample-1.0.json     from: htc-release sign -key KEYFILE DIR
endorsements/example.json    optional; from: htc-release endorse
profiles/default.conf        a profile named "default"
profiles/canary.conf
fleet.conf                   optional
```

Profiles and `fleet.conf` are HTCondor configuration, in a narrow part of the
language: comments, blank lines and `NAME = value`, one to a line. Names are
not case-sensitive, and each is set once. A value may use `$(MINUTE)` and
`$(HOUR)`; nothing else with `$`. `include`, `if`, `use`, a line continued
with `\` and `SUBSYS.NAME` are refused.

A profile:

```
FLEET_DESCRIPTION = Machines in the library
FLEET_RELEASE = sample/1.0
workers = 2
SETTABLE_ATTRS_OWNER = workers, accept_work
```

The other names are the release's variables. An `int` may be an expression,
such as `2 * 4`; it is sent as its value. A `bool` is `true` or `false` in any
case. In a release of format 2 the variables are HTCondor configuration names,
such as `START`, and an `expr` is sent as written; it may refer to itself, as in
`START = $(START) && (TARGET.WantDemo =?= true)`. Such a reference stands
apart: it is not in a string or quoted name and touches no name, number, quote
or other macro. An `expr` may not hold a comment. A layer writes it as `($(START))`, and the value that HTCondor
reads from the layers must be an expression of at most 64 KiB. A value that
staff or an owner type on a machine's page is read the same way. `SETTABLE_ATTRS_OWNER` lists the variables that a machine's owner may
set, separated by commas or spaces; `*` matches any part of a name, and each
entry must match a variable of the release.

A machine's value comes from the machine itself if it has one, then from its
profile, then from the release. Staff may set any variable of a machine; its
owner only those in `SETTABLE_ATTRS_OWNER`.

In a release of format 2, the profile's value of some knobs (or the release's
default, if the profile sets none) is a limit: an owner may only choose a value
that gives the fleet the same or less. Staff may choose any value.

| Knob | An owner may choose |
|---|---|
| `StartIdleTime`, `RESERVED_MEMORY`, `RESERVED_DISK`, `StartFreeMemory`, `EvictFreeMemory`, `HurryFreeMemory`, `KillFreeMemory` | the limit or higher |
| `DrainRetirement`, `HTC_EP_PELICAN_CACHE_SIZE` | the limit or lower |
| `HTC_EP_JOB_NETWORK` | the limit or before it in `none`, `vpn`, `nat` |
| `HTC_EP_ALLOWED_NETWORKS` | networks within the limit's |
| `HTC_EP_LENDING_HOURS` | hours within the limit's |
| `HTC_EP_BLOCKED_NETWORKS` | the limit's networks, and any others |
| `START` | `$(START) && (conditions)`: the limit with more conditions |

A knob in the table that the release declares with another type may only
have the limit's value. One with no value from the profile or the release
only staff may set. Other variables in `SETTABLE_ATTRS_OWNER`, such as
`CONDOR_HOST`, `CCB_OUTBOUND_NEXT_HOP` and `HTC_EP_DEFAULT_IMAGE`, have no
limit. A value beyond the limit is not saved. When a new profile or commit makes an
owner's saved value give more than the limit, the owner's value is kept but the
limit's is in effect; for `HTC_EP_ALLOWED_NETWORKS` the machine gets the
networks that both allow, for `HTC_EP_BLOCKED_NETWORKS` those that either
blocks, and for `HTC_EP_LENDING_HOURS` the hours of both, unless the release refuses that value; then the limit's is in effect. htc-fleetd logs each such value, and the machine's page shows both.

A machine's page shows each variable under Settings, with its value and where
it comes from. In a release of format 2 some knobs have fields of their own:
`StartIdleTime` and `DrainRetirement` take durations such as `90s`, `15m` or
`2h30m` and are stored as seconds; `RESERVED_MEMORY`, `RESERVED_DISK`,
`StartFreeMemory`, `EvictFreeMemory`, `HurryFreeMemory`, `KillFreeMemory` and
`HTC_EP_PELICAN_CACHE_SIZE` take MB or GB, where 1 GB is 1024 MB; `HTC_EP_ALLOWED_NETWORKS` and
`HTC_EP_BLOCKED_NETWORKS` take one network at a time; `HTC_EP_LENDING_HOURS`
shows what its value means, such as "Weekdays 6 pm to 8 am; all weekend", or
what is wrong with it, as it is typed.

`HTC_EP_LENDING_HOURS` is when the machine is lent, in its own time zone:
entries separated by commas, each days and maybe a time range.

```
HTC_EP_LENDING_HOURS = Mon-Fri 18:00-08:00, Sat-Sun
```

Days are `Mon`, `Tue`, `Wed`, `Thu`, `Fri`, `Sat` and `Sun`, in any case, one
or a range such as `Mon-Fri` or `Fri-Mon`. A day without a time range is the
whole day. A time range is `HH:MM-HH:MM`, from `00:00` to `23:59`; one that
ends at or before it starts ends the next day, so `Fri 18:00-08:00` lasts
until Saturday 08:00. An empty value is every hour, and `never` is none.
htc-fleetd refuses a value that it cannot read, from staff, an owner or a
profile, and says what is wrong. Outside the hours no job starts, and a
running job leaves as it does when the owner comes back. Inside them the
other rules apply.

`CONDOR_HOST` and `CCB_OUTBOUND_NEXT_HOP` have a Test button for whoever may
set them on the machine. htc-fleetd, not the machine, resolves the name and
connects, only to the port of the setting's default (the profile's value, or
else the release's): for a central manager the default's port or 9618; for a
broker the default's port or 443, with TLS and a WebSocket request to the
default's path, or `/ccb/tunnel`. A value with another port is not tested. A
broker passes if it accepts the WebSocket or refuses it as golang-ccb does
without a token. Only public addresses are tested: not private, shared,
loopback, link-local or htc-fleetd's own, and of IPv6 only `2000::/3`. Each
person may test 6 times a minute, and each test is in the audit log as
`fleet.machine.tested`.

Profiles and fleet settings in JSON, `profiles/NAME.json` and `fleet.json`, are
read as well; see [Profiles in JSON](#profiles-in-json). A profile in both
forms, or both `fleet.conf` and `fleet.json`, refuses the commit.

A commit is used only if everything in it is valid: each release is signed by
one of `FLEET_RELEASE_KEYS` or by a key that an endorsement here endorses for
its name, each endorsement is signed by one of `FLEET_RELEASE_KEYS`, and each
profile names a release here and gives it values it accepts. Otherwise the
last good commit stays in force, and the Configuration page says what is
wrong. Links, submodules and files over 4 MiB are refused.

An endorsement in `endorsements/` lets a key of the fleet's own sign releases
of the names it gives; see [Releasing](releasing.md#a-fleets-own-key).
Every machine is sent the endorsements in effect, one for each key: the one
issued last, unless it has expired. Revocations are always sent, also to a
machine that keeps its previous configuration. A machine takes those signed by
a key it trusts. A release signed by an endorsed key goes only to machines
whose `htc-zygote` reports that it reads endorsements; the others keep what
they run, and their page says that their `htc-zygote` is too old for it.

A release whose key's endorsement has expired, was revoked, or is for other
services does not refuse the commit: it is sent to no machine, and the
Configuration page and `htc-fleetd check` say so. A machine whose profile names
it keeps its previous configuration if that is still trusted. A machine that
last ran a release that is no longer trusted is told to run nothing, and its
page says why. The Configuration page and `htc-fleetd check` also warn 30
days before an endorsement that a release uses expires. To revoke a key, add its revocation beside the endorsement, and
point the profiles that name its releases to other releases in the same
commit. An endorsement or revocation of one of `FLEET_RELEASE_KEYS` has no
effect, and the Configuration page and `htc-fleetd check` say so.

Check a commit before it is merged:

```
htc-fleetd check-repo -key release.pub /path/to/repository
```

Staff can also have the Configuration page report what a branch would change.
A machine whose own values do not fit a new commit keeps its previous
configuration until somebody changes them. So does a machine whose allow policy
(its `ZYGOTE_ALLOW` settings), as it last reported it, refuses the release of its new configuration, from a
commit or from a change of its profile: the Configuration page, the preview
of a branch and the machine's page say what it refuses, and the log has a
warning for each such machine when a commit is accepted. It gets the release
once it reports a policy that takes it. A machine that has not reported its
policy is not held. A release of format 2 is held in the same way from a
machine that has not reported that it reads format 2, and a release with a
`report` command, or a component with `dns`, from one whose htc-zygote does
not report that feature among the release features it knows. Versions up to
v0.1.0-rc.13 report none. Such a machine is
offered its update of htc-zygote first, and gets the release once the new
htc-zygote has reported.

A machine's page shows, under Local configuration, where each of htc-zygote's
own settings comes from, as a file and line, and what its policy lets a release
do, as the machine reported them. Versions of
htc-zygote before this one do not report them. A policy with more than 128
entries in a list, or entries that are too long, is not kept, and a machine
leaves out a policy that would make its report too large; the page says so.

The Configuration page lists the machines whose last report refused their
configuration or rolled it back, each with the commit that was in force when
the machine was first told that release with those values, or "unknown" if it
was told before this version. In htc-fleetd's log, the line about the refusal
names that commit too.

### `fleet.conf`

Settings for the whole fleet:

| Setting | Default | |
|---|---|---|
| `FLEET_DEFAULT_PROFILE` | none | The profile of a new machine; a profile of the same commit. Without it, a new machine has no profile until staff choose one |
| `FLEET_DEFAULT_PROFILE_WSL` | `FLEET_DEFAULT_PROFILE` | The profile of a new Windows PC |
| `FLEET_DEFAULT_PROFILE_MAC` | `FLEET_DEFAULT_PROFILE` | The profile of a new Mac |
| `FLEET_UPDATE_OFFER` | `true` | Offer machines newer builds of `htc-zygote` |
| `FLEET_UPDATE_PROFILES` | every profile | Offer them only to machines with these profiles. An empty value is refused |
| `FLEET_UPDATE_SPREAD` | `24h` | Offer an update to machines in turn over this time, between `1h` and `720h` |
| `FLEET_UPDATE_STOP_AFTER` | `3` | After this many machines could not install an update, offer it to nobody until staff resume it on the Configuration page. A machine that runs the update and reports a problem with its installation does not count |

`FLEET_UPDATE_SPREAD` is a duration such as `90m` or `24h`, with the units `h`,
`m`, `s`, `ms`, `us` and `ns`.

The page of a machine that waits for its turn has an Update now button for
its owner and staff. It offers the machine the update at once and leaves the
turns of the others as they were; each is in the audit log as
`fleet.machine.update_now`.

### Profiles in JSON

A profile in JSON:

```json
{
  "description": "Machines in the library",
  "release": "sample/1.0",
  "values": {"workers": "2"},
  "owner_may_set": ["workers", "accept_work"]
}
```

All values are strings, as the release takes them. `fleet.json`, with the
defaults but for `only_profiles`:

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

## Installing htc-zygote

With builds of `htc-zygote`, the service offers them at `/download/`, an
installer at `/install.sh`, and [packages](#packages-of-htc-zygote) at
`/download/packages/`, all without a sign-in. The builds are, in order of
preference:

1. the files in `FLEETD_ZYGOTE_DIR`
2. in packages and the container, the files in `/usr/share/htc-fleet/zygote`
3. the files inside the program, in the single-file build.

The files are `htc-zygote-linux-amd64`, `htc-zygote-linux-arm64` and
`update.json`, the signed statement from `htc-release sign-update` that lets
hosts update themselves. If `update.json` is missing or is not for these
builds, no update is offered; `htc-fleetd check` and the Configuration page
say why.

A download under `/download/` has two minutes after each write, and at most
two minutes plus the time its size takes at 64 KiB/s in all.

### Packages of htc-zygote

The `packages` directory beside the builds on disk holds RPM and deb packages
of `htc-zygote`. The service offers them at `/download/packages/`, without a
sign-in, under the names that `make rpm deb` gives them:

| | x86_64 | ARM |
|---|---|---|
| deb | `htc-zygote_VERSION-RELEASE_amd64.deb` | `htc-zygote_VERSION-RELEASE_arm64.deb` |
| RPM | `htc-zygote-VERSION-RELEASE.x86_64.rpm` | `htc-zygote-VERSION-RELEASE.aarch64.rpm` |

Only packages of the version that `update.json` names are offered, and only
while `update.json` is signed by a trusted key and names the builds; `v1.2.3`
is `1.2.3-1`, and `v1.2.3-rc1` is `1.2.3-0.rc1`, as `packaging/version.sh`
has it. Symbolic links and other files in the directory are not served. The
service logs a package that it does not offer, and `htc-fleetd check` lists it.

If `update.json` lists the packages, as a release's does, only those it lists
with the same SHA-256 are offered. The list is signed by the same key as the
update.

`/download/packages/SHA256SUMS` lists their SHA-256 sums, which the service
computes when it starts and again when a file changes.
`/release-keys` lists the release keys of `FLEET_RELEASE_KEYS`, one per line.
Endorsed keys are not among them: machines get the endorsements with what
they are told to run, and check them against these keys.

The container holds the packages of its release in
`/usr/share/htc-fleet/zygote/packages`, with the release's Mac package, MSI
and setup program for Windows. The `htc-fleetd` packages hold those three
there, and the single-file build holds them inside; neither holds packages of
`htc-zygote`.
To offer those, put them in `FLEETD_ZYGOTE_DIR/packages`.

The service serves the Mac package, the MSI and the setup program that it
was built with at `/download/packages/NAME`, from beside the builds it offers, if they have the
SHA-256 that it was built with. With builds in `FLEETD_ZYGOTE_DIR`, they must
be in `FLEETD_ZYGOTE_DIR/packages`. `htc-fleetd check` lists them.

A release's RPMs are signed with the newest of the keys in
`keys/htc-fleet-packages*.asc`, which the service carries; its debs are not.

### The repository

At start, the service copies the packages that it offers into `repo/packages`
in `SPOOL`, and writes the indexes of all the packages there: on a volume that
is kept, the repository holds every version that the service has offered. A
package already there is never replaced. One of the same name with other
contents is refused, and logged; the repository's index for that format then
does not hold this version, and the Add a machine page offers the download of
it instead. The indexes hold no version newer than the one that the service
offers, so after a rollback apt and dnf do not upgrade machines past it; the
newer packages stay in `repo/packages`. A package of an earlier version that
cannot be read or indexed is left out of the index, and logged.

| Path | |
|---|---|
| `/repo/htc-fleet.repo` | The dnf repository file, for `/etc/yum.repos.d` |
| `/repo/htc-fleet.sources` | The apt repository file, for `/etc/apt/sources.list.d`, with the repository key in `Signed-By` |
| `/repo/htc-fleet-repository.asc` | The repository key |
| `/repo/htc-fleet-packages.asc` | Every key that signs the RPMs, one after the other, while the RPMs are signed with one of them |
| `/repo/rpm/` | The dnf repository: the RPMs, and `repodata/` from `createrepo_c` with `repomd.xml.asc` |
| `/repo/deb/` | A flat apt repository: the debs, and `Packages`, `Release`, `Release.gpg` and `InRelease` from `apt-ftparchive` |

The repository key is an RSA 4096 OpenPGP key that the service makes at its
first start, named `htc-fleet repository (HOST)`. It is kept like the key of
OAuth codes: in the database, encrypted, or without a database key in
`repository.key` in `SPOOL`. It signs `repomd.xml` and `Release`. The dnf
repository file has `repo_gpgcheck=1`; it has `gpgcheck=1` and both files of keys if
every RPM of the version that the service offers carries a valid signature of
one of the release keys, and `gpgcheck=0` otherwise. If the stored key is
lost, the service makes a new one and logs a warning; machines that use the
repository must add it again.

`Release` has no `Valid-Until`, so apt takes an old copy of it as current. If
the service's clock is ahead of a machine's, apt on that machine refuses
`InRelease` as not valid yet.

The indexes are written in a new directory, `repo/index-*`, and
`repo/current` names the one in use. While the service runs it holds a lock
on `repo/.lock`. A second service on the same data directory offers the
downloads, and no repository, until the first exits; it tries the lock every
30 seconds. The container has `createrepo_c` and
`apt-ftparchive`. Without either, the log says so once and there is no
repository of that format; the page offers the downloads.

The Add a machine page shows the commands that add the repository, install the
version that the service has, and connect the machine; without a repository,
the commands that download a package, check it against its sum, and install
it. For Macs it links to the Mac package that the service serves: the one
that the update lists, or else the one that the service was built with; an
unsigned one only staff see. See [macOS](zygote.md#macos).

The page of a machine that runs an older htc-zygote from a package shows the
commands that upgrade it to the version that the service has: for a Mac, those
that download and install the package; for Linux, those of apt and of dnf for
its processor, as the Add a machine page has them without the connecting
steps. Without a package of that version for the machine, it says so.

The page of a Mac, and of a Linux machine whose htc-zygote of this version
or later is a deb or RPM, has a switch, off by default, that has the machine
install the package of each update itself. The owner and staff change it;
each change is in the audit log as `fleet.machine.auto_update_on` or
`fleet.machine.auto_update_off`. The service then sends the machine the
signed list of the update's packages with the update, and serves the Mac
package at `/download/packages/htc-mac-VERSION.pkg` if it is beside the
builds with the SHA-256 that the list gives; a Linux machine installs from the
repository. The page shows the last update that the machine installed itself,
and says when the machine's own settings forbid it. A machine that installs
updates itself counts in the rollout as one that updates itself. Once the
switch is turned on, a machine that had been offered the update, and did not
install it itself, waits for its turn in the rollout.

A machine is offered only profiles whose release runs on its platform; a
release without `platform` runs on Linux. A new Mac gets
`FLEET_DEFAULT_PROFILE_MAC`, and no profile if that release is not for Macs.

### Windows PCs

With a Windows package, the Add a machine page offers the setup program for
download, with the service's address to paste into its first page. The setup
program is the same file for every fleet. The page also shows the command
line that installs it silently, for IT's tools, and the one for the MSI
alone.

The service serves `/install.ps1` without a sign-in too, and the page shows
the line that runs it, `irm https://fleet.example.org/install.ps1 | iex`. The
script holds the service's address, its release keys, and the address and
SHA-256 of the MSI that the service serves.

The page shows an unsigned package to staff alone. It offers the setup
program only when the MSI is offered too. See [Windows PCs](windows.md).

A Windows PC is offered only profiles whose release is for Windows PCs
(`host` `wsl`), and other machines only the others. A new PC gets
`FLEET_DEFAULT_PROFILE_WSL`, and no profile if that release is not for Windows
PCs.

When the distribution on a PC has not run for 15 minutes, the PC's Windows
service posts a report to `/api/v1/distress`, signed with the key that the
machine gave when it enrolled; that key is good for nothing else. The service
takes at most one an hour from a machine, keeps the last 10, and refuses one
whose time is no later than the last one's, more than an hour ahead, or
more than a day behind. Until the machine
itself reports again, its state is "Windows problem". The machine's page
shows the reports, with the end of the Windows service's log.

## Development

The web interface is in `web/`, a static export of a Next.js application, and is
part of the program with the build tag `embed_frontend`. Without the tag, the
service has no pages but serves hosts.

```
cd web && npm ci && npm run lint && npm run typecheck && npm test && npm run build && cd ..
rm -rf internal/fleetd/webui/dist && cp -R web/out internal/fleetd/webui/dist
go run -tags embed_frontend ./cmd/htc-fleetd demo
```

The machine page's test renders what the service answers for a Linux machine,
a Mac and a Windows PC, from `web/src/testdata/machines`. A change to what the
service sends makes `go test ./internal/fleetd/server` fail until
`go test ./internal/fleetd/server -run TestMachinePages -args -update` rewrites
those files.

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
