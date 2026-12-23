# Windows PCs

A Windows PC lends itself to HTCondor while nobody uses it. Jobs run in a WSL 2
distribution of its own, `htc-fleet`, and leave when somebody comes back.

## Install

This needs Windows 11, version 22H2 or later, x64, with virtualization on in
the firmware ([how](https://aka.ms/enablevirtualization)).

Download the setup program, `htc-fleet-setup-VERSION-x64-unsigned.exe`, from
the fleet's Add a machine page, which shows the fleet's address too; each
release of htc-fleet has it as well. It is not signed yet, so Windows may
warn before it runs it: click More info, then Run anyway. Windows asks for an
administrator. Paste or type the fleet's address, such as
`https://fleet.example.org`, and click Install. Setup installs WSL if it is missing, or if it is
installed only for you from the Microsoft Store, and turns on Virtual Machine
Platform; if Windows must restart, setup carries on after you sign in again.
At the end, click Connect this PC: a window waits for the PC to be ready, then
opens the fleet's page in your browser. Sign in there and check that it shows
the same code as the window. To upgrade, run a newer setup program and leave
the address empty.

Or, in PowerShell, run as administrator:

```
irm https://fleet.example.org/install.ps1 | iex
```

The Add a machine page shows the line with its own address, under Use
PowerShell instead. The script does
what setup does, then shows an address and a code: open the address on any
device, sign in, and check that the code and the PC are yours. Run the same
line again to upgrade.

Everything runs under one local account, `htc-fleet`, which cannot sign in.

If the distribution does not start, the window or the script says why, prints
what to send for help, and stops. `htc-wsl status` says the same.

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

No job starts while Windows counts the network as metered: a connection set as
metered, a cellular data plan, roaming, or a data limit that is near or reached.
Jobs that are running finish.

Settings are lines `NAME = value` in a file in `C:\ProgramData\htc-fleet\config.d`,
such as `50-site.conf`, which only administrators may change. The rest are in
[the design](../windows/docs/DESIGN.md#settings).

With `HTC_EP_LENDING_HOURS` from the profile or the PC's page in the service,
jobs run only in those hours of the week, in Windows' time zone.

## Commands

In a terminal:

| `htc-wsl ...` | |
|---|---|
| `status` | What the PC is doing, and its settings |
| `pause` | Jobs leave, and no more start until you resume |
| `resume` | Lend the PC again |
| `logs` | The end of the log |
| `connect` | Wait for the PC to be ready, then connect it to the fleet |
| `enroll` | Connect the PC, if the installer did not |

Anybody signed in may run `status`, `pause` and `resume`, unless an
administrator sets `ZYGOTE_WSL_USERS_MAY_PAUSE = False`; then only
administrators may pause and resume. Administrators may run all of them.

## Uninstall

Remove "HTC Fleet" in Settings, Apps, Installed apps, or run the setup
program with `/uninstall`, or `msiexec /x` with the package if you installed
that. This removes the distribution, the `htc-fleet` account and
`C:\ProgramData\htc-fleet`. If something cannot be removed, the uninstall
still ends, and `C:\ProgramData\htc-fleet\log\remove.log` and an error from
`htc-wsl` in the Application event log say what stays.

## For IT

The setup program installs silently, and removes HTC Fleet the same way:

```
htc-fleet-setup-1.2.3-x64-unsigned.exe SERVICE=https://fleet.example.org /quiet /norestart /log setup.log
htc-fleet-setup-1.2.3-x64-unsigned.exe /uninstall /quiet
```

It exits with 3010 when Windows must restart for WSL, and carries on after
the restart, once an administrator signs in. For Intune or Configuration
Manager, the package inside it installs silently too, once WSL is there. The
Add a machine page shows both command lines, with the fleet's address and
keys, under For IT:

```
msiexec /i htc-fleet-wsl-1.2.3-x64-unsigned.msi /qn FLEETD_URL=https://fleet.example.org FLEET_RELEASE_KEYS=ml-dsa-87:...
```

`htc-wsl key` prints the PC's key for the service's
[lists of known machines](fleetd.md#lists-of-known-machines). Settings files
in `config.d` can come from Intune or Configuration Manager. With
`ZYGOTE_WSL_SELF_UPDATE = False`, the default, IT's tools upgrade the package.

A service whose certificate does not chain to an authority that Windows
trusts needs `AUTH_SSL_CLIENT_CAFILE` in a file of `config.d`: the absolute
path of a file of certificate authorities, in PEM, such as
`C:\ProgramData\htc-fleet\ca.pem`. Like the settings, only SYSTEM and the
administrators may own or change that file; otherwise `htc-wsl` refuses the
settings, and `htc-wsl logs` says why.

### WSL

`htc-fleet` needs WSL installed for every account, as WSL's MSI does
(`C:\Program Files\WSL`). WSL from the Microsoft Store is installed only for
the people who installed it, and then `htc-wsl status` says so: install the
x64 `.msi` from [WSL's releases](https://github.com/microsoft/WSL/releases),
or deploy it with your tools, and run the installer again.

If your organisation's policy turns WSL off (`AllowWSL` in
`HKLM\SOFTWARE\Policies\WSL`, from Intune or Group Policy), `htc-wsl status`
says so; HTC Fleet needs it allowed on the PC. With `AllowInboxWSL` off, WSL
must be installed for every account.

`htc-wsl status` also says when `htc-fleet` cannot read
`C:\Program Files\htc-fleet` or write in `C:\ProgramData\htc-fleet\wsl`,
when that directory has another account's files, when virtualization is off,
and when Windows Security's controlled folder access may have blocked WSL.
