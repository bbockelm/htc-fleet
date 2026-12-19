# Lending Windows PCs to HTCondor

A Windows PC that nobody is using runs HTCondor jobs in a Linux virtual machine of WSL 2. When somebody comes back, the jobs leave. This is the Linux execution point of the Spark release, inside a WSL distribution of its own, with a small Windows service beside it. GPUs are not lent.

Status: built, not yet run on Windows. [Facts and guesses](#facts-and-guesses) says which statements about Windows and WSL come from Microsoft's documentation and which are still guesses; [Tests](#tests) says what has run where.

## What a Windows PC runs

| Process | Account | Started by | Does |
|---|---|---|---|
| `htc-wsl service` | LocalSystem | the Windows service `htc-wsl` | reads the settings; watches the sessions, the input, the power and the routes; runs the link; holds off sleep |
| `htc-wsl session` | the signed-in user | `htc-wsl service`, in each session | reports the session's last input |
| `wsl.exe -d htc-fleet -u root --exec /usr/lib/htc-wsl/htc-wsl-link` | `htc-fleet` | `htc-wsl service` | carries reports into the distribution and keeps it running |
| `htc-wsl-link` | root in the distribution | `wsl.exe` | writes the reports to `/run/htc-wsl`, runs `htc-zygote pause` and `resume` |
| systemd, Docker, `htc-zygote` | root in the distribution | systemd | as on Linux |
| `guard`, `watch`, `vpn`, `ep` | containers | `htc-zygote` | the release `chtc-wsl-vpn` |
| the job | a container | `ep` | as on Linux |

`htc-wsl.exe` is one Go program for Windows. `htc-wsl-link` is a Go program for Linux, in the distribution.

## Accounts

| Account | Has |
|---|---|
| LocalSystem | the service, the settings, `htc-fleet`'s password, the reporting key |
| `htc-fleet` | the distribution's registration and its virtual machine |

`htc-fleet` is a local account made by the installer. It belongs to `Users` only, is hidden from the sign-in screen, and may not sign in locally, over Remote Desktop or over the network; it may log on as a batch job. Its password is random, made by the installer, never shown, and kept encrypted with DPAPI in a file that only SYSTEM can read. The service starts `wsl.exe` as `htc-fleet` with `LogonUser` and `CreateProcessAsUser`.

`htc-fleet` cannot read `C:\ProgramData\htc-fleet`, except the distribution's directory `wsl`. On Windows it reaches what a member of `Users` reaches.

The distribution's `wsl.conf` turns off interop and the mounting of Windows drives, and `htc-wsl` also turns them off in the distribution's registration (`WslConfigureDistribution`). Whether WSL 2 enforces the registration's flags on the Windows side is still to be found out.

## Settings

The settings are HTCondor configuration: `C:\ProgramData\htc-fleet\htc-fleet.conf`, then each file in `C:\ProgramData\htc-fleet\config.d` in name order. `include`, commands and `$ENV()` are refused. `htc-wsl` refuses to start, and the PC takes no jobs, if a file or directory of these can be changed by anybody but SYSTEM and Administrators, or if a name that starts with `ZYGOTE_WSL_` is not a setting. `htc-wsl status` lists the file and line of each setting.

| Setting | Default | |
|---|---|---|
| `FLEETD_URL` | none | The service, `https` |
| `ZYGOTE_WSL_WHILE_LOGGED_IN` | `True` | `True`: jobs also run while somebody is signed in and has not used the PC for `StartIdleTime`. `False`: only while nobody is signed in. |
| `ZYGOTE_WSL_ON_BATTERY` | `False` | Jobs on battery power |
| `ZYGOTE_WSL_KEEP_AWAKE` | `True` | Hold off sleep while a job runs |
| `ZYGOTE_WSL_USERS_MAY_PAUSE` | `True` | Anybody signed in may pause and resume |
| `ZYGOTE_WSL_SELF_UPDATE` | `False` | `True`: take signed packages of `htc-wsl` from the service. `False`: IT's tools update it. |
| `ZYGOTE_WSL_MEMORY_MB` | half the PC's memory | The virtual machine's memory |
| `ZYGOTE_WSL_PROCESSORS` | all | The virtual machine's processors |
| `ZYGOTE_WSL_SWAP_MB` | `0` | The virtual machine's swap |
| `ZYGOTE_WSL_DISK_GB` | `64` | The largest the distribution's disk may grow, from its first start |
| `ZYGOTE_WSL_MEMORY_RECLAIM` | `dropCache` | `disabled`, `gradual` or `dropCache`: how the virtual machine gives cached memory back |
| `ZYGOTE_WSL_VM_IDLE_TIMEOUT` | `60000` | Milliseconds that the virtual machine runs without a distribution |
| `ZYGOTE_WSL_INSTANCE_IDLE_TIMEOUT` | `-1` | Milliseconds that the distribution runs without a WSL command; `-1` is forever |

An empty value is the default. Every other `ZYGOTE_`, `FLEET_` and `FLEETD_` setting of these files is written into the distribution as `/etc/htc-zygote/config.d/20-windows.conf` when `htc-wsl` starts and when the files change, and htc-zygote reads it as on Linux. The release's settings (`StartIdleTime`, `HTC_EP_JOB_NETWORK` and the others of `spark/release/variables.info`) are set in the machine's profile in fleetd.

The installer writes `config.d\00-install.conf`:

```
# Written by the installer. Files after this one win over it.
FLEETD_URL = https://fleet.example.org
```

The MSI property `FLEETD_URL` is the only one; IT's other settings are files in `config.d`, such as `50-site.conf`, which Intune or Configuration Manager can place.

### What htc-wsl writes

`htc-wsl` writes these WSL files from the settings each time it starts the distribution. Nobody edits them; a change is lost at the next start.

`/etc/wsl.conf` in the distribution, through the link:

```
[boot]
systemd=true
[automount]
enabled=false
mountFsTab=false
[interop]
enabled=false
appendWindowsPath=false
[gpu]
enabled=false
[user]
default=root
```

`.wslconfig` in `htc-fleet`'s profile:

```
[wsl2]
memory=<ZYGOTE_WSL_MEMORY_MB>MB
processors=<ZYGOTE_WSL_PROCESSORS>
swap=<ZYGOTE_WSL_SWAP_MB>MB
defaultVhdSize=<ZYGOTE_WSL_DISK_GB>GB
vmIdleTimeout=<ZYGOTE_WSL_VM_IDLE_TIMEOUT>
networkingMode=nat
localhostForwarding=false
guiApplications=false
nestedVirtualization=false
gpuSupport=false
[general]
instanceIdleTimeout=<ZYGOTE_WSL_INSTANCE_IDLE_TIMEOUT>
[experimental]
autoMemoryReclaim=<ZYGOTE_WSL_MEMORY_RECLAIM>
```

The lines without a setting are fixed. When either file changes, `htc-wsl` stops the distribution with `wsl --terminate htc-fleet` once no job runs, and starts it again.

## The distribution

`htc-fleet` is imported from a root file system that the package carries: Debian with systemd, Docker Engine, nftables, htc-zygote and `htc-wsl-link`. It lives in `C:\ProgramData\htc-fleet\wsl`, which only SYSTEM, Administrators and `htc-fleet` can read. Its `/etc/htc-zygote/config.d/10-wsl.conf` allows the binds of `/run/htc-wsl`.

`htc-wsl` is an automatic service. At boot it starts `wsl.exe` as `htc-fleet` and keeps it running: when it exits, it starts it again after 5 seconds, then 10, up to 5 minutes. The running `wsl.exe` and `instanceIdleTimeout=-1` keep the distribution up while nobody is signed in.

## The owner

"Owner" is whoever uses the PC, at its screen or over Remote Desktop.

`htc-wsl session` runs in every session with a user. Every second it reads `GetLastInputInfo` and tells the service over the named pipe `\\.\pipe\htc-wsl`; the service takes from each client only the report for the client's own session.

The service follows sessions through `SERVICE_CONTROL_SESSIONCHANGE` and lists them with `WTSEnumerateSessions` every 5 seconds:

| | Counts as |
|---|---|
| Input in any session | its age is the owner's idle time |
| A session with a user and no report for 10 seconds | the owner is here |
| A logon, an unlock, a Remote Desktop connection | input |
| A locked or disconnected session | signed in, not using the PC |
| Signed in, with `ZYGOTE_WSL_WHILE_LOGGED_IN = False` | the owner is here |
| Battery power, with `ZYGOTE_WSL_ON_BATTERY = False` | jobs must leave |

It also measures the processor time that Windows spends outside the virtual machine, as `OwnerLoad`.

Every 5 seconds, and at once on a change, the service sends a report that `htc-wsl-link` writes to `/run/htc-wsl/owner`:

```
OwnerIdleSeconds = 1234
OwnerLoad = 0.4
OwnerOnBattery = False
Sessions = 1
Time = 81234.56
```

`Time` is the distribution's uptime when the file was written. The link deletes the file when its standard input closes. In `chtc-wsl` releases, `watch` reads this file in place of the desktop, the terminals and the GPU. A missing file, or one 15 seconds old, counts as the owner being here. `owner-probe` decides as on Linux, and makes jobs leave on `OwnerOnBattery`.

## Sleep and power

- While a job runs and `ZYGOTE_WSL_KEEP_AWAKE` is `True`, the service holds a `PowerRequestSystemRequired` power request; at no other time.
- Sleep that a person asks for stops the virtual machine with Windows.
- On `SERVICE_CONTROL_PRESHUTDOWN` the service reports the owner as here, and waits up to 30 seconds for the job to leave.
- A PC that sleeps takes no jobs. Its power plan must keep it awake during the hours it is lent.

## The network

WSL runs in NAT mode. The distribution's only route leads to the Windows host, which sends packets on through its own routes.

`guard` does in the distribution what it does on Linux: jobs and `ep` leave only through a gateway, never to the virtual machine's networks, the gateway itself, private ranges or port 25, and never over IPv6. In WSL the only gateway is the Windows host. `chtc-wsl` releases add Windows' side:

1. The service reads Windows' IPv4 routes and addresses, and follows their changes.
2. It sends them at once on a change, and every 5 seconds. The link writes `/run/htc-wsl/host`:

   ```
   HostAddresses = 128.104.10.5, 172.28.0.1
   HostNets = 128.104.10.0/24, 10.0.0.0/8, 172.28.0.0/20
   DefaultRouteOK = True
   NetworkingMode = nat
   Time = 81234.56
   ```

   `HostNets` holds the destination of every route that is not a default route: the networks Windows is directly on, and those that a VPN adds. `DefaultRouteOK` is `True` when Windows' best default route leaves through a hardware interface, and `False` for a VPN that takes all traffic, or when it cannot tell.
3. `guard` blocks `HostAddresses` and `HostNets`. It counts the gateway as a gateway only while the file is less than 15 seconds old, `DefaultRouteOK` is `True` and `NetworkingMode` is `nat`. Otherwise only the exceptions leave, and `guard` reports that its rules are not in place, so no job runs.

The exceptions: the pool's port 9618 from `ep`, the name servers on port 53, `HTC_EP_ALLOWED_NETWORKS`, and the broker's address and port.

A network that Windows joins is reachable from the distribution until the service hears of the change and `guard` loads new rules.

The default release is `chtc-wsl-vpn`, with `HTC_EP_JOB_NETWORK = vpn`: jobs reach only the broker, through `ep`. `chtc-wsl` has `nat` and `none`.

Hyper-V firewall rules apply to every WSL virtual machine on the PC, the owner's own included. `htc-wsl` does not change them.

## Reporting when the distribution fails

The service has an ML-DSA-87 key of its own, made at installation and kept where only SYSTEM can read it. Its public key reaches fleetd with the machine's status, through the link and htc-zygote. When the distribution has not started for 15 minutes, or `wsl.exe` fails five times in a row, the service signs a short report (the machine's thumbprint, what failed, the last 50 lines of its log) and posts it to fleetd. fleetd accepts such reports from that key into the machine's log and nothing else, at most one in 5 minutes.

## Enrolling

htc-zygote in the distribution enrolls as on Linux, with the device flow. `htc-wsl enroll`, or the Start menu entry "Add this PC to the pool", shows the address and the code; the service shows them only if the address starts with `FLEETD_URL`. For machines that IT installs, `htc-wsl key` prints the thumbprint for fleetd's [lists of known machines](../../docs/fleetd.md#lists-of-known-machines). The service passes Windows' serial number, model and host name to the distribution in `/run/htc-wsl/machine`, and htc-zygote reports them.

## Installing

### Requirements

- Windows 11, version 22H2 or later (build 22621), x64
- WSL 2.0.9 or later, from the Store or its MSI
- Virtualization on in the firmware
- The policy "Allow the Windows Subsystem For Linux" not disabled

A default networking mode set by policy to something other than NAT makes `guard` refuse jobs.

### The one-line installer

In an administrator's PowerShell:

```
irm https://fleet.example.org/install.ps1 | iex
```

fleetd serves `install.ps1` with its own address in it. The script takes no arguments. It

1. checks Windows' version and that it runs as an administrator;
2. installs WSL with `wsl.exe --install --no-distribution` when it is missing; if Windows must restart, it registers itself to run once after the next sign-in, asks, and restarts;
3. downloads the MSI from `https://fleet.example.org/download/`, checks it against `SHA256SUMS`, and installs it with `FLEETD_URL`;
4. runs `htc-wsl enroll`.

Running it again upgrades.

### The package

`htc-fleet-wsl-VERSION-x64.msi`, built with WiX, holds `htc-wsl.exe` and the distribution's root file system. It is not signed yet; the release workflow has one step where signing goes. Silently:

```
msiexec /i htc-fleet-wsl-1.2.3-x64.msi /qn FLEETD_URL=https://fleet.example.org
```

It writes `00-install.conf`, installs the service, and runs `htc-wsl setup`, which makes `htc-fleet`, imports the distribution, and starts the service. A newer MSI replaces `htc-wsl.exe` and keeps the distribution, its enrollment and its state. htc-zygote in the distribution updates itself as on Linux, and Debian's security updates come through `unattended-upgrades`.

### Removing

Uninstalling runs `htc-zygote remove` in the distribution, `wsl --unregister htc-fleet`, deletes `htc-fleet` and its profile, and `C:\ProgramData\htc-fleet`.

## Owner controls

| `htc-wsl ...` | |
|---|---|
| `status` | What the PC is doing, and why, from both sides, and where each setting comes from |
| `pause`, `resume` | As `htc-zygote pause` and `resume` |
| `logs [-f]` | `htc-wsl`'s log |
| `enroll`, `key` | As htc-zygote's |

Administrators may run all of them; other signed-in users `status`, and `pause` and `resume` while `ZYGOTE_WSL_USERS_MAY_PAUSE` is `True`. There is no tray icon.

## Logs

`htc-wsl` logs to `C:\ProgramData\htc-fleet\log\htc-wsl.log`, kept up to 16 MB. Through the link, its lines also reach htc-zygote, which sends them to fleetd as the log of `windows`. Lines written while the distribution could not start are sent once it runs again.

## What the other parts need

**htc-zygote:** report `Host = wsl`, and the serial number, model, host name and reporting key of `/run/htc-wsl/machine`; send `/run/htc-wsl/log` as the log of `windows`.

**The release:** `tools/release --wsl` makes `chtc-wsl` and `chtc-wsl-vpn`. No component asks for GPUs; `RESERVED_MEMORY` and the `*FreeMemory` settings are scaled to the virtual machine.

**fleetd:** serve `install.ps1` and the MSI; show `Host = wsl`; offer only `chtc-wsl` releases to such a machine; accept failure reports.

## Facts and guesses

From Microsoft's documentation:

- `.wslconfig` is read from `%UserProfile%` of the user who runs WSL. `memory`, `processors`, `swap`, `localhostForwarding`, `guiApplications`, `defaultVhdSize`, `gpuSupport` are `[wsl2]` settings; `instanceIdleTimeout` is a `[general]` setting whose value `-1` disables shutdown when idle; `vmIdleTimeout`, `networkingMode`, `firewall` and `nestedVirtualization` are Windows 11 only, the networking ones 22H2. `autoMemoryReclaim` defaults to `dropCache`. cgroups default to v2. [Advanced settings configuration in WSL](https://learn.microsoft.com/en-us/windows/wsl/wsl-config)
- With `[automount] enabled=false`, drives can still be mounted by hand or through `fstab`. `[boot]` is documented for Windows 11 and Server 2022. (same page)
- systemd services do not keep a WSL instance alive. [systemd](https://learn.microsoft.com/en-us/windows/wsl/systemd)
- In NAT mode the Windows host is the distribution's default gateway. [Networking](https://learn.microsoft.com/en-us/windows/wsl/networking)
- Hyper-V firewall rules and settings apply per VM creator, WSL's being `{40E0AC32-46A5-438A-A0B2-2B479E8F2E90}`, not per virtual machine. [Hyper-V firewall](https://learn.microsoft.com/en-us/windows/security/operating-system-security/network-security/windows-firewall/hyper-v-firewall), [New-NetFirewallHyperVRule](https://learn.microsoft.com/en-us/powershell/module/netsecurity/new-netfirewallhypervrule)
- Intune and group policy can disable WSL, custom networking configuration and `kernelCommandLine` in `.wslconfig`, and set the default networking mode. [Intune settings](https://learn.microsoft.com/en-us/windows/wsl/intune)
- `GetLastInputInfo` reports only the session that calls it. [GetLastInputInfo](https://learn.microsoft.com/en-us/windows/win32/api/winuser/nf-winuser-getlastinputinfo)
- A service learns of a logon only if it was running before it. [HandlerEx](https://learn.microsoft.com/en-us/windows/win32/api/winsvc/nc-winsvc-lphandler_function_ex)
- `WTSINFOEX_LEVEL1` gives a session's lock state. [WTSINFOEX_LEVEL1_W](https://learn.microsoft.com/en-us/windows/win32/api/wtsapi32/ns-wtsapi32-wtsinfoex_level1_w)
- `WslConfigureDistribution` sets a distribution's default user and flags. [WslConfigureDistribution](https://learn.microsoft.com/en-us/windows/win32/api/wslapi/nf-wslapi-wslconfiguredistribution)

From the WSL kernel's [`config-wsl`](https://github.com/microsoft/WSL2-Linux-Kernel/blob/linux-msft-wsl-6.6.y/arch/x86/configs/config-wsl), 6.6 and 6.18: nftables with the `inet` family, conntrack, `fib` and `ct` (modules), bridges, `veth`, TUN, FUSE and overlayfs are there. `CONFIG_LSM` lists SELinux before AppArmor, so AppArmor is most likely not active (guess); htc-zygote then starts components without their AppArmor profiles.

From GitHub's runner images: `windows-2025` (Windows Server 2025, build 26100) has WSL 2 installed (3.0.5 in image 20261213); its [build script](https://github.com/actions/runner-images/blob/main/images/windows/scripts/build/Install-WSL2.ps1) runs `wsl.exe --install --no-distribution`. Jobs there that start WSL 2 virtual machines freeze about 1% of the time ([actions/runner-images#14938](https://github.com/actions/runner-images/issues/14938)).

## Not yet known

To find out on a Windows 11 PC, in this order:

1. Whether `wsl.exe` works for an account that is not signed in, started from a LocalSystem service with `LogonUser` and `CreateProcessAsUser` (CI covers this on Windows Server).
2. Whether each Windows account gets a virtual machine of its own.
3. Whether an attached `wsl.exe` keeps the distribution up for days.
4. Whether WSL 2 honors the registration's interop and drive flags on the Windows side.
5. Whether `defaultVhdSize` applies to `wsl --import`.
6. How long a new VPN's routes are reachable before `guard` blocks them.
7. Whether `GetLastInputInfo` in a locked session sees input at the lock screen.
8. The name of the process whose processor time is the virtual machine's (`vmmemWSL` is a guess).
9. A hostile job, as `macmini/probe`, that tries interop, DrvFs, the LAN and the host from root in the distribution.

## Tests

| | Where | Covers |
|---|---|---|
| `go test ./windows/...` | any machine | settings, the files `htc-wsl` writes, the report format, the owner, Windows' routes, the link |
| `GOOS=windows go vet ./windows/...` and golangci-lint | any machine | that the Windows code builds |
| `.github/workflows/windows.yml` | `windows-2025` | the tests on Windows; the MSI; `install.ps1` with WSL already there; the service starting `wsl.exe` as `htc-fleet`; systemd and Docker in the distribution; the link's reports |

CI does not cover: installing WSL where it is missing and the restart (a hosted runner cannot restart within a job); Windows 11 itself; signed-in users, input, locking and Remote Desktop; sleep and battery; a pool and a release in the distribution; fleetd.
