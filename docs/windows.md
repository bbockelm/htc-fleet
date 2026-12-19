# Windows PCs

A Windows PC lends itself to HTCondor while nobody uses it. Jobs run in a WSL 2
distribution of its own, `htc-fleet`, and leave when somebody comes back.

## Install

This needs Windows 11, version 22H2 or later, x64, with virtualization on in
the firmware. In PowerShell, run as administrator:

```
irm https://fleet.example.org/install.ps1 | iex
```

The service's Add a machine page shows the line with its own address. The
script installs WSL if it is missing; if Windows must restart, it asks, and
goes on by itself at the next sign-in. It then installs the package, waits
for the distribution, and shows an address and a code: open the address on any
device, sign in, and check that the code and the PC are yours. Run the same
line again to upgrade.

Everything runs under one local account, `htc-fleet`, which cannot sign in.

## When the PC is lent

Jobs start once nobody has used the PC for the profile's `StartIdleTime`, 15
minutes unless the service sets otherwise, and leave when somebody does. These
settings change that:

| Setting | Default | |
|---|---|---|
| `ZYGOTE_WSL_WHILE_LOGGED_IN` | `True` | `False`: lend the PC only while nobody is signed in |
| `ZYGOTE_WSL_ON_BATTERY` | `False` | Lend the PC on battery power |
| `ZYGOTE_WSL_KEEP_AWAKE` | `True` | Keep the PC awake while a job runs |
| `ZYGOTE_WSL_MEMORY_MB` | half the PC's memory | Memory for jobs |
| `ZYGOTE_WSL_PROCESSORS` | all | Processors for jobs |

A PC that sleeps takes no jobs; its power plan sets when it sleeps.

Settings are lines `NAME = value` in a file in `C:\ProgramData\htc-fleet\config.d`,
such as `50-site.conf`, which only administrators may change. The rest are in
[the design](../windows/docs/DESIGN.md#settings).

## Commands

In a terminal:

| `htc-wsl ...` | |
|---|---|
| `status` | What the PC is doing, and its settings |
| `pause` | Jobs leave, and no more start until you resume |
| `resume` | Lend the PC again |
| `logs` | The end of the log |
| `enroll` | Connect the PC, if the installer did not |

Anybody signed in may run `status`, `pause` and `resume`, unless an
administrator sets `ZYGOTE_WSL_USERS_MAY_PAUSE = False`; then only
administrators may pause and resume. Administrators may run all of them.

## Uninstall

Remove "HTC Fleet" in Settings, Apps, Installed apps, or run `msiexec /x` with
the package. This removes the distribution, the `htc-fleet` account and
`C:\ProgramData\htc-fleet`. If something cannot be removed, the uninstall
still ends, and `C:\ProgramData\htc-fleet\log\remove.log` and an error from
`htc-wsl` in the Application event log say what stays.

## For IT

The package installs silently:

```
msiexec /i htc-fleet-wsl-1.2.3-x64-unsigned.msi /qn FLEETD_URL=https://fleet.example.org FLEET_RELEASE_KEYS=ml-dsa-87:...
```

`htc-wsl key` prints the PC's key for the service's
[lists of known machines](fleetd.md#lists-of-known-machines). Settings files
in `config.d` can come from Intune or Configuration Manager. With
`ZYGOTE_WSL_SELF_UPDATE = False`, the default, IT's tools upgrade the package.
