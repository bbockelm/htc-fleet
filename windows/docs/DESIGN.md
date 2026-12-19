# Lending Windows PCs to HTCondor

A Windows PC that nobody is using runs HTCondor jobs in a Linux virtual machine of WSL 2. When somebody comes back, the jobs leave. This is the Linux execution point of the Spark release, inside a WSL distribution of its own, with a small Windows service beside it. GPUs are not lent.

Status: design. Nothing here has run on Windows. [Facts and guesses](#facts-and-guesses) says which statements about Windows and WSL come from Microsoft's documentation and which are still guesses.

## What a Windows PC runs

| Process | Account | Started by | Does |
|---|---|---|---|
| `htc-wsl service` | LocalSystem | the Windows service `htc-wsl` | watches the sessions, the input, the power and the routes; runs the link; holds off sleep |
| `htc-wsl session` | the signed-in user | `htc-wsl service`, in each session | reports the session's last input |
| `wsl.exe -d htc-fleet -u root --exec /usr/lib/htc-wsl/link` | `htc-fleet` | `htc-wsl service` | carries reports into the distribution and keeps it running |
| `link` | root in the distribution | `wsl.exe` | writes the reports to `/run/htc-wsl`, runs `htc-zygote pause` and `resume` |
| systemd, Docker, `htc-zygote` | root in the distribution | systemd | as on Linux |
| `guard`, `watch`, `vpn`, `ep` | containers | `htc-zygote` | the Spark release, built for WSL |
| the job | a container | `ep` | as on Linux |

`htc-fleet` is a local account without a password that anybody knows. It belongs to no group but `Users`, may not log on locally or over Remote Desktop, and owns the distribution. Its distributions run in a WSL virtual machine of their own, apart from those of the people who use the PC (to verify, see [Not yet known](#not-yet-known)).

`htc-wsl.exe` is one Go program, built with `GOOS=windows`. `link` is a Go program in the distribution.

## Settings

HTCondor configuration, as htc-zygote's: `C:\ProgramData\htc-fleet\htc-fleet.conf`, then `C:\ProgramData\htc-fleet\config.d\*.conf` in name order. `htc-wsl` refuses to start, and the PC takes no jobs, if any of these files or directories can be changed by anybody but SYSTEM and Administrators.

| Setting | Default | |
|---|---|---|
| `FLEETD_URL` | none | The service. Written by the installer. |
| `ZYGOTE_WSL_WHILE_LOGGED_IN` | `True` | `True`: jobs also run while somebody is signed in and has not used the PC for `StartIdleTime`. `False`: only while nobody is signed in. |
| `ZYGOTE_WSL_ON_BATTERY` | `False` | Jobs on battery power |
| `ZYGOTE_WSL_KEEP_AWAKE` | `True` | Hold off sleep while a job runs |
| `ZYGOTE_WSL_MEMORY_MB` | half the PC's memory | The virtual machine's memory |
| `ZYGOTE_WSL_PROCESSORS` | all | The virtual machine's processors |
| `ZYGOTE_WSL_DISK_GB` | `64` | The largest the distribution's disk may grow |
| `ZYGOTE_WSL_HYPERV_FIREWALL` | `False` | Also keep the Windows networks from every WSL machine on this PC, through Hyper-V firewall rules |
| `ZYGOTE_WSL_USERS_MAY_PAUSE` | `True` | Signed-in users who are not administrators may pause |

Every other `ZYGOTE_`, `FLEET_` and `FLEETD_` line of these files is written into the distribution as `/etc/htc-zygote/config.d/20-windows.conf` whenever `htc-wsl` starts or the files change. The release's settings (`StartIdleTime`, `HTC_EP_JOB_NETWORK` and the others of `spark/release/variables.info`) are set in the machine's profile in fleetd, as on Linux.

## The distribution

`htc-fleet` is imported from a root file system that the installer carries: Debian with systemd, Docker Engine, nftables, htc-zygote and `link`. It is stored in `C:\ProgramData\htc-fleet\wsl`, which only SYSTEM, Administrators and `htc-fleet` can read.

`/etc/wsl.conf`:

```
[boot]
systemd = true
[automount]
enabled = false
mountFsTab = false
[interop]
enabled = false
appendWindowsPath = false
[gpu]
enabled = false
[user]
default = root
```

`htc-wsl` writes `.wslconfig` in `htc-fleet`'s profile before each start of the distribution:

```
[wsl2]
memory = <ZYGOTE_WSL_MEMORY_MB>MB
processors = <ZYGOTE_WSL_PROCESSORS>
swap = 0
networkingMode = nat
localhostForwarding = false
guiApplications = false
nestedVirtualization = false
gpuSupport = false
defaultVhdSize = <ZYGOTE_WSL_DISK_GB>GB
[general]
instanceIdleTimeout = -1
[experimental]
autoMemoryReclaim = dropCache
```

A changed `.wslconfig` takes effect when `htc-wsl` next starts the virtual machine: after the running job has left, it stops the distribution with `wsl --terminate htc-fleet`, and starts it again.

### Running while nobody is signed in

`htc-wsl` is an automatic service. At boot it starts `wsl.exe` as `htc-fleet`, with `LogonUser` and `CreateProcessAsUser`, and keeps it running: when it exits, it starts it again after 5 seconds, then 10, up to 5 minutes. The running `wsl.exe` and `instanceIdleTimeout = -1` keep the distribution up.

`htc-fleet`'s password is random, made by the installer, and kept by the service as an LSA secret that only SYSTEM can read. It is never shown.

## The owner

"Owner" is whoever uses the PC, at its screen or over Remote Desktop.

`htc-wsl session` runs in every session with a user, the console's and each Remote Desktop session. Every second it reads `GetLastInputInfo` and tells the service over the named pipe `\\.\pipe\htc-wsl`, at once when input follows 60 seconds without. The service takes from each pipe client only the report for the client's own session.

The service follows sessions through `SERVICE_CONTROL_SESSIONCHANGE` (logon, logoff, lock, unlock, connect, disconnect) and lists them with `WTSEnumerateSessions` every 5 seconds. From all sessions it works out:

| | Counts as |
|---|---|
| Input in any session | its age is the owner's idle time |
| A session with a user and no report for 10 seconds | the owner is here |
| A logon, an unlock, a Remote Desktop connection | the owner is here |
| A locked or disconnected session | signed in, not using the PC |
| Signed in, with `ZYGOTE_WSL_WHILE_LOGGED_IN = False` | the owner is here |
| An OpenSSH session of a user | signed in (how to see one: to design) |
| Running on battery, with `ZYGOTE_WSL_ON_BATTERY = False` | jobs must leave |

It also measures the processor time that Windows spends outside the virtual machine, as `OwnerLoad`.

Every 5 seconds, and at once on a change, the service sends a report to `link`, which writes `/run/htc-wsl/owner`:

```
OwnerIdleSeconds = 1234
OwnerLoad = 0.4
OwnerOnBattery = False
Sessions = 1
Time = 81234.56
```

`Time` is the distribution's uptime when `link` wrote the file. `link` deletes the file when its standard input closes. In the WSL release, `watch` reads this file instead of the desktop, the terminals and the GPU, and reports `OwnerPaused` from htc-zygote and `HostMemAvailableMb` from the virtual machine as on Linux. A missing file, or one 15 seconds old, counts as the owner being here. `owner-probe` then decides as on Linux: a minute to leave when the owner returns, a new job after `StartIdleTime`.

## Sleep and power

- While a job runs, and `ZYGOTE_WSL_KEEP_AWAKE` is `True`, the service holds a `PowerRequestSystemRequired` power request. At no other time.
- Sleep that a person asks for, such as closing the lid, stops the virtual machine with Windows. A job may lose its access point meanwhile.
- `SERVICE_CONTROL_PRESHUTDOWN` sends a report that the owner is here, and the service waits up to 30 seconds for the job to leave.
- A PC that sleeps takes no jobs. Its power plan must keep it awake during the hours it is lent.

## The network

WSL runs in NAT mode. The distribution's only route leads to the Windows host, which sends its packets on through its own routes, to the LAN, to a VPN of the owner's or to the internet.

The Spark `guard` does in the distribution what it does on Linux: jobs and `ep` leave only through a gateway, never to the virtual machine's own networks, the gateway itself, private ranges or port 25, and never over IPv6. In WSL the only gateway is the Windows host, and everything else passes these rules to Windows. The WSL release adds the Windows side:

1. The service reads Windows' IPv4 routes and addresses (`GetIpForwardTable2`, `GetUnicastIpAddressTable`), and follows their changes (`NotifyRouteChange2`, `NotifyUnicastIpAddressChange`).
2. It sends `link` what it found, at once on a change and every 5 seconds. `link` writes `/run/htc-wsl/host`:

   ```
   HostAddresses = 128.104.10.5, 172.28.0.1
   HostNets = 128.104.10.0/24, 10.0.0.0/8, 172.28.0.0/20
   DefaultRouteOK = True
   NetworkingMode = nat
   Time = 81234.56
   ```

   `HostNets` holds the destination of every route that is not a default route: the networks Windows is directly on, and those that a VPN adds. `DefaultRouteOK` is `True` when Windows' best default route leaves through a hardware interface (`MIB_IF_ROW2` flag `HardwareInterface`), and `False` for a VPN that takes all traffic, or when it cannot tell.
3. `guard` adds `HostAddresses` and `HostNets` to the blocked networks. It counts the virtual machine's gateway as a gateway only while the file is less than 15 seconds old, `DefaultRouteOK` is `True` and `NetworkingMode` is `nat`. Otherwise nothing leaves but the exceptions below, and `guard` reports that the rules are not in place, so no job runs.

The exceptions, on Linux and here: the pool's port 9618 from `ep`, the name servers on port 53, and `HTC_EP_ALLOWED_NETWORKS`. The broker of `HTC_EP_JOB_NETWORK = vpn` joins them, on its own port.

A network that Windows joins is reachable from the distribution until the service hears of the change and `guard` loads new rules. On Linux there is no such moment.

With `HTC_EP_JOB_NETWORK = vpn`, jobs reach only the broker, through `ep`, as on Linux; their traffic never meets Windows' routes. `nat` and `none` are as on Linux.

### Hyper-V firewall

With `ZYGOTE_WSL_HYPERV_FIREWALL = True`, on Windows 11 22H2 or later, the service also keeps outbound Hyper-V firewall rules for WSL that block the private ranges, `HostNets` and `HostAddresses`, and allow the pool and the broker. Hyper-V firewall rules apply to every WSL virtual machine on the PC, the owners' own included, and cannot be set for one virtual machine. They stay in place when the distribution or `htc-wsl` stops; uninstalling deletes them.

## What a job that breaks out can reach

| Layer | Broken by | Then reachable |
|---|---|---|
| The job's container | a flaw in the WSL kernel or Docker | root in the distribution: htc-zygote's key, the pool token, the network without `guard` |
| `wsl.conf` | root in the distribution, after the distribution restarts | Windows programs started as `htc-fleet` (interop), and Windows drives mounted as `htc-fleet` (DrvFs) |
| `htc-fleet`'s rights | a flaw in Windows | the PC |
| The virtual machine | a flaw in Hyper-V | the PC |

Root in the distribution can mount a Windows drive by hand even with `automount` off. What `htc-fleet` can read on Windows, as a member of `Users`, is what such a job can read. With `ZYGOTE_WSL_HYPERV_FIREWALL` off, root in the distribution also reaches the LAN and the host through Windows' NAT.

## Trust between the two sides

- The Windows service trusts the distribution for nothing but whether a job runs, which only decides whether the PC stays awake, and for the enrollment code and address, which it shows only if the address starts with `FLEETD_URL`.
- What comes from the distribution is read as `NAME = value` lines of known names, at most 64 KB a report. Nothing in it is run.
- The distribution trusts the Windows service for the owner, the routes and pausing.

## Enrolling

htc-zygote in the distribution enrolls as on Linux, with the device flow. `htc-wsl enroll`, run as an administrator, or the Start menu entry "Add this PC to the pool", shows the address and the code. For machines that IT installs, `htc-wsl key` prints the thumbprint for fleetd's [lists of known machines](../../docs/fleetd.md#lists-of-known-machines); an Intune remediation script can collect it. The service passes Windows' serial number, model and host name to the distribution in `/run/htc-wsl/machine`, and htc-zygote reports them.

## Installing

### Requirements

- Windows 11, version 22H2 or later, x64
- WSL 2.0.9 or later, installed from the Store or its MSI, not the inbox WSL
- Virtualization on in the firmware, and the Virtual Machine Platform feature
- The Intune or group policy "Allow the Windows Subsystem For Linux" not disabled

The installer refuses a PC that lacks any of them, and says which. It does not install WSL. A default networking mode set by policy to something other than NAT, with custom networking configuration not allowed, makes `guard` refuse jobs, through `NetworkingMode`.

### The package

`htc-fleet-wsl-VERSION-x64.msi`, built with WiX on a Windows runner, holds `htc-wsl.exe` and the distribution's root file system. The MSI and `htc-wsl.exe` are signed with Authenticode. A silent installation:

```
msiexec /i htc-fleet-wsl-1.2.3-x64.msi /qn FLEETD_URL=https://fleet.example.org
```

It writes `htc-fleet.conf`, creates `htc-fleet`, imports the distribution as `htc-fleet` with `wsl --import`, fetches the release keys from `FLEETD_URL/release-keys` and runs `htc-zygote install` in the distribution, and starts the service. Intune deploys it as a line-of-business app; Configuration Manager as an application with this command line.

A newer MSI replaces `htc-wsl.exe` and keeps the distribution, its enrollment and its state. htc-zygote in the distribution updates itself as on Linux. Debian's security updates come through `unattended-upgrades` in the distribution. `htc-wsl.exe` does not update itself.

### Removing

Uninstalling runs `htc-zygote remove` in the distribution, unregisters it with `wsl --unregister htc-fleet`, deletes the Hyper-V firewall rules, `htc-fleet` and its profile, and `C:\ProgramData\htc-fleet`. Settings in `config.d` from IT are deleted with it.

## Owner controls

| `htc-wsl ...` | |
|---|---|
| `status` | What the PC is doing, and why, from both sides |
| `pause`, `resume` | As `htc-zygote pause` and `resume` |
| `logs [-f] [COMPONENT]` | `htc-wsl`'s log, or htc-zygote's |
| `enroll`, `key` | As htc-zygote's |

Administrators may run all of them. Other signed-in users may run `status`, and `pause` and `resume` while `ZYGOTE_WSL_USERS_MAY_PAUSE` is `True`. There is no tray icon. Profiles and their settings are chosen in fleetd.

## Logs

`htc-wsl` logs to the Windows event log and to `C:\ProgramData\htc-fleet\log`, kept up to 16 MB. Through `link`, its lines also reach htc-zygote, which sends them to fleetd as the log of `windows`. Lines written while the distribution could not start are sent once it runs again.

## What the other parts need

**htc-zygote:** report `Host = wsl`, and the serial number, model and host name of `/run/htc-wsl/machine`; send `/run/htc-wsl/log` as the log of `windows`; allow the binds `/run/htc-wsl` by default.

**The release:** `tools/release --wsl` makes `chtc-wsl` and `chtc-wsl-vpn` from the same image. `watch` reads `/run/htc-wsl/owner` in place of the desktop; `guard` reads `/run/htc-wsl/host`; `owner-probe` makes jobs leave on `OwnerOnBattery`; `guard` allows the broker as it allows the pool; no component asks for GPUs; `RESERVED_MEMORY` and the `*FreeMemory` settings are scaled to the virtual machine.

**fleetd:** the Windows package on "Add a machine"; show `Host = wsl`; offer only `chtc-wsl` releases to such a machine.

## Facts and guesses

From Microsoft's documentation:

- `.wslconfig` is read from `%UserProfile%` of the user who runs WSL. `memory`, `processors`, `swap`, `localhostForwarding`, `guiApplications`, `defaultVhdSize`, `gpuSupport` are `[wsl2]` settings; `instanceIdleTimeout` is a `[general]` setting whose value `-1` disables shutdown when idle (default 15000 ms); `vmIdleTimeout` (default 60000 ms), `networkingMode`, `firewall` and `nestedVirtualization` are Windows 11 only, and the networking ones need 22H2. `autoMemoryReclaim` defaults to `dropCache`. A distribution's cgroups default to v2. [Advanced settings configuration in WSL](https://learn.microsoft.com/en-us/windows/wsl/wsl-config)
- `wsl.conf` has `[boot] systemd`, `[automount] enabled` (drives can still be mounted by hand or through `fstab` when it is `false`), `[interop] enabled` and `appendWindowsPath`, `[user] default`, `[gpu] enabled`. `[boot]` is documented for Windows 11 and Server 2022 only. (same page)
- systemd services do not keep a WSL instance alive. [systemd](https://learn.microsoft.com/en-us/windows/wsl/systemd)
- In NAT mode the Windows host is the distribution's default gateway. Mirrored mode needs Windows 11 22H2. [Networking](https://learn.microsoft.com/en-us/windows/wsl/networking)
- Hyper-V firewall is in Windows 11 22H2 and later, on by default with WSL 2.0.9 and later. Rules and settings apply per VM creator; WSL's is `{40E0AC32-46A5-438A-A0B2-2B479E8F2E90}`. `New-NetFirewallHyperVRule` selects by creator, protocol, addresses and ports only. It cannot be configured through group policy, only PowerShell or the Firewall CSP. [Hyper-V firewall](https://learn.microsoft.com/en-us/windows/security/operating-system-security/network-security/windows-firewall/hyper-v-firewall), [New-NetFirewallHyperVRule](https://learn.microsoft.com/en-us/powershell/module/netsecurity/new-netfirewallhypervrule)
- Intune and group policy can disable WSL, the inbox WSL, custom networking configuration, `kernelCommandLine` and firewall configuration in `.wslconfig`, and set the default networking mode. [Intune settings](https://learn.microsoft.com/en-us/windows/wsl/intune)
- `GetLastInputInfo` reports only the session that calls it. [GetLastInputInfo](https://learn.microsoft.com/en-us/windows/win32/api/winuser/nf-winuser-getlastinputinfo)
- A service learns of a logon only if it was running before the logon attempt. Session and power events reach it as `SERVICE_CONTROL_SESSIONCHANGE` and `SERVICE_CONTROL_POWEREVENT`. [HandlerEx](https://learn.microsoft.com/en-us/windows/win32/api/winsvc/nc-winsvc-lphandler_function_ex)
- `WTSINFOEX_LEVEL1` gives a session's lock state, reversed on Windows 7. [WTSINFOEX_LEVEL1_W](https://learn.microsoft.com/en-us/windows/win32/api/wtsapi32/ns-wtsapi32-wtsinfoex_level1_w)

From the WSL kernel's configuration, [`config-wsl`](https://github.com/microsoft/WSL2-Linux-Kernel/blob/linux-msft-wsl-6.6.y/arch/x86/configs/config-wsl) in 6.6 and 6.18: nftables with the `inet` family, conntrack, `fib` and `ct` expressions (modules), bridges, `veth`, TUN, FUSE and overlayfs are there. `CONFIG_LSM` lists SELinux before AppArmor, so AppArmor is most likely not the active major LSM (guess); htc-zygote then starts the components without their AppArmor profiles.

## Not yet known

To find out first, on a Windows 11 PC, in this order:

1. Whether `wsl.exe` works for an account that is not signed in, started from a LocalSystem service with `LogonUser`; and whether a virtual service account (`NT SERVICE\htc-wsl`) works instead, without a password.
2. Whether each Windows account gets a virtual machine of its own, so that `htc-fleet`'s `.wslconfig` and kernel are not shared with the owner's distributions.
3. Whether an attached `wsl.exe` keeps the distribution up with `instanceIdleTimeout = -1` for days.
4. Whether Docker's bridges, nftables rules and the VPN's TUN interfaces work in the WSL kernel as on Linux; `spark/tests/firewall.sh` and `tests/e2e.sh` in the distribution answer this.
5. Whether Hyper-V firewall rules filter WSL traffic in NAT mode.
6. Whether `defaultVhdSize` applies to `wsl --import`.
7. How long a new VPN's routes are reachable before `guard` blocks them.
8. Whether `GetLastInputInfo` in a locked session sees input at the lock screen.
9. The name of the process whose processor time is the virtual machine's (`vmmemWSL` is a guess).
10. A hostile job, as `macmini/probe`, that tries interop, DrvFs, the LAN and the host from root in the distribution.

## Open questions for Brian

1. **Signed in but idle.** Should jobs run while somebody is signed in and idle, or only while nobody is signed in? Suggested: idle is enough (`ZYGOTE_WSL_WHILE_LOGGED_IN = True`) for office PCs; labs set `False`, as on the Mac.
2. **Default job network.** Suggested: `vpn` for Windows releases, so that jobs never meet the owner's routes; `nat` only where a fleet has no broker.
3. **Root in the distribution reaches Windows as `htc-fleet`.** Accept that, with `htc-fleet` in `Users` only, or spend time on running `wsl.exe` with a restricted or low-integrity token? Suggested: accept for now, and test with the hostile job.
4. **Hyper-V firewall.** It also binds the owner's own WSL. Suggested: off by default, on for lab PCs where nobody uses WSL.
5. **Windows 10.** Suggested: not supported; Windows 10's support has ended, and `[boot]` and the networking settings are documented for Windows 11 only.
6. **Signing.** CHTC's or UW's own code-signing certificate, or Azure Trusted Signing? Suggested: Trusted Signing, from the release workflow with a person's approval, as for releases.
7. **Updates of the Windows side.** IT's tools only, as on the Mac, or should fleetd serve signed MSIs that `htc-wsl` installs itself? Suggested: IT's tools only at first.
8. **Pausing without administrator rights.** Suggested: allowed (`ZYGOTE_WSL_USERS_MAY_PAUSE = True`); jobs leave when anybody comes back anyway.
9. **Installing WSL.** Should the MSI install WSL when it is missing? Suggested: no; IT runs `wsl --install --no-distribution` first, which may need a restart.
10. **Windows failures before the distribution runs.** They reach fleetd only once the distribution runs again. Should `htc-wsl` get a credential of its own to report to fleetd? Suggested: not yet.
11. **The `ZYGOTE_WSL_` prefix** for settings that only `htc-wsl` reads. Suggested: yes; `htc-wsl` leaves them out of what it writes into the distribution.
