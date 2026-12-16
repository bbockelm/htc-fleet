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
spot. Sign in as `olive` (may add machines), `stan` (staff) or `otto` (in no
group). It prints the settings that a test host needs: the service URL, the
public key file, and what the host's settings must allow. Everything is kept in `./fleetd-demo`; `htc-fleetd demo -h` lists the
options.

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
uid. To be reached from outside the container, set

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

Hosts go on with what they have while the service is away.

## Configuration file

JSON. Unknown members are errors; a member named `//` is a comment. File names
may be relative to the configuration file. Durations are written like `90s` or
`8h`.

| Setting | Default | |
|---|---|---|
| `public_url` | required | Scheme and host that browsers and hosts use |
| `listen` | `127.0.0.1:8080` | Address to serve on |
| `tls_cert_file`, `tls_key_file` | | Certificate, for serving https |
| `behind_tls_proxy` | `false` | Allow plain http on an address other than loopback |
| `trusted_proxies` | loopback | Addresses or prefixes of proxies |
| `data_dir` | required | Where the database is |
| `release_keys` | required | Public keys that may sign: file names, or the keys themselves |
| `default_profile` | none | Profile of a new machine |
| `zygote_dir` | see [Installing htc-zygote](#installing-htc-zygote) | Builds of `htc-zygote` to offer |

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
| `session_idle` | `1h` | A session ends this long after its last use |
| `session_lifetime` | `8h` | and at the latest this long after the sign-in; at most `24h` |

Groups are read when a person signs in. Somebody who leaves a group keeps its
rights until the session ends, for at most `session_lifetime`.

Anybody whom the identity provider lets sign in may ask to add a machine. If
they are in neither kind of group, the machine waits for staff.

### `git`

| Setting | Default | |
|---|---|---|
| `repository` | required | An absolute path, or an https or ssh address |
| `branch` | `main` | |
| `token_file`, `token_user` | , `x-access-token` | For a private https repository |
| `ssh_key_file`, `ssh_known_hosts_file` | | Both are required for ssh |
| `poll_interval` | `1m` | |
| `webhook_secret_file` | off | Accept webhooks of GitHub or GitLab at `/webhook/git` |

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

A token stays valid until it expires, also after its machine is revoked. The
machine's page lists the identifiers of its tokens, for use in
`SEC_TOKEN_REVOCATION_EXPR`.

### `enrollment`

| Setting | Default | |
|---|---|---|
| `code_lifetime` | `15m` | How long a code that a machine shows is good |
| `approval_lifetime` | `336h` | How long a machine waits for staff |
| `per_minute` | `20` | New requests from one network |
| `max_per_source` | `50` | Open requests from one network |
| `max_total` | `2000` | Open requests in all |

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

How machines get newer builds of `htc-zygote`. These are the defaults, except
`only_profiles`, which is for every machine if left out:

```json
{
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
runs nothing.
