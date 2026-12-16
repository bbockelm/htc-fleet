# Changes to `release` and `api` for Macs

`contract.patch` has the code and its tests. It applies with `git apply macmini/docs/contract.patch` to the packages as they are on `main` at e8b6d40. This page says what the code cannot.

## Component kind `process`

A process component runs a program that is already installed. A release never brings a program, so everything that runs on a lab Mac came from Jamf. The release brings the configuration and says which programs run.

| Field | For a process |
|---|---|
| `program` | Absolute path. New field, refused for containers. |
| `command` | Arguments of the program |
| `user` | Account of the host; root if empty |
| `after`, `env`, `files`, `token_file`, `drain_limit_seconds`, `stop_timeout_seconds` | As for a container |
| `config_dir` | The directory on the host itself. The host owns all of it and removes what is not in the release. |
| `reload`, `drain`, `idle` | Run on the host as root. The first word is an absolute path. |
| Everything else | Refused by `Validate`, also fields that are added later |

What the host does:

- It writes a launchd job for each process component, named `edu.wisc.chtc.htc-fleet.COMPONENT`, into a directory of its own and not into `/Library/LaunchDaemons`. Jobs started this way go on when htc-zygote restarts, and do not start by themselves after a reboot.
- `KeepAlive` is true, `ExitTimeOut` is `stop_timeout_seconds`, and the environment is `env` and nothing else.
- It starts components in the order of `after`, as it does containers. "Running" means that launchd reports a process.
- To stop a component it uses `launchctl bootout`.
- It neither needs nor looks for Docker on a Mac.
- Output goes to the log that a container's output goes to.

The host's policy file gets two lists. Both are empty by default, so no existing host accepts a process:

```
"programs":    ["/opt/htc-mac/bin/htc-mac", "/opt/htc-mac/libexec/start-condor", "/opt/htc-mac/libexec/reload-condor"],
"config_dirs": ["/private/var/htc-mac/pool.d", "/private/var/htc-mac/tokens.d"]
```

- `programs` must hold `program` and the first word of `reload`, `drain` and `idle`, spelled exactly.
- `config_dirs` must hold `config_dir` and the directory of `token_file`.
- Every path must belong to root, with no directory above it that another account can write to. The check that `bind` sources get applies.

On a Mac, the package's two LaunchDaemons for the guard and HTCondor then give way to one for htc-zygote, and the release `mac()` in the patch's test starts the two. `self_update` is always `package`.

## Release platform

- Empty means Linux on any architecture. The bytes and digests of existing releases stay the same.
- A release with a process must name its platform, and one for `darwin` can hold only processes and no networks.
- A host calls `RunsOn(runtime.GOOS, runtime.GOARCH)` after verifying the signature. If it is false, the host keeps what it runs and reports `refused`.
- The service does not offer a host a release that does not run on its `Machine.Platform`, and refuses to assign a profile with such a release.
- A host with an older htc-zygote refuses a release that has any of the new fields, because it refuses unknown fields.

## Machine

- `platform` is `runtime.GOOS + "/" + runtime.GOARCH`. From an older host it is empty, and the service reads that as Linux.
- `serial` is sent by Macs only: `IOPlatformSerialNumber` of `IOPlatformExpertDevice`.
- Both are the host's own word. `platform` only chooses what is offered. `serial` is shown to people and compared with an approved key's.
- `ComponentStatus` gets `program`, and `image` becomes optional.
- The service cleans the three new strings as it does the others before it shows them.

## Approved keys

`ApprovedKeys` is what staff hand to the service: by naming a Jamf group that the service then reads, or by uploading the file. Only signed-in staff can send it. It becomes rows of a new table:

```
CREATE TABLE IF NOT EXISTS approved_keys (
	thumbprint    TEXT PRIMARY KEY,
	serial        TEXT NOT NULL DEFAULT '',
	label         TEXT NOT NULL DEFAULT '',
	host_group    TEXT NOT NULL,
	profile       TEXT NOT NULL,
	approved_by   TEXT NOT NULL,
	approved_name TEXT NOT NULL,
	created_at    INTEGER NOT NULL,
	expires_at    INTEGER NOT NULL,
	used_at       INTEGER NOT NULL DEFAULT 0
);
```

A host registers and asks `device_authorization_endpoint` as always. If its key is in the table, unused and not expired, and `Admits` is true, the service does the following in the transaction that records the request:

1. It adds the host in state `active`, with the approval's profile and label, and the approving person as owner.
2. It sets `used_at`.
3. It writes `MachineAuthorized` to the audit trail, with the group and the person.

It answers as usual, and the host's first poll of `token_endpoint` succeeds. The host signs both requests with its key, so a copied thumbprint is worth nothing.

In all other cases the enrollment goes on as now, and waits for a person:

- If only the serial number differs, the page for that person says so.
- If a request with the key was already waiting when its approval arrives, the approval authorizes it at once.
- A revoked key stays revoked; approving it again is an error. The Mac needs a new key.
- Removing an approval that was used does not revoke the host.
- The limit on open requests for one network does not count requests that are authorized at once. A lab of 30 Macs shares one address.

The host needs two things that htc-zygote does not have yet:

- **Unattended enrollment:** a setting with which htc-zygote asks by itself at the first start, and asks again when a request expires, at growing intervals up to an hour.
- **A command that prints the thumbprint** of the host's key, and makes the key if there is none. It is the Jamf extension attribute:

```
#!/bin/sh
echo "<result>$(/usr/local/bin/htc-zygote thumbprint)</result>"
```

The Jamf client needs the privileges to read computers and computer groups and no others. An administrator of one lab Mac can report a thumbprint of their choice for that Mac, and so enroll one other machine in its place. Jamf's record of the Mac shows the change.
