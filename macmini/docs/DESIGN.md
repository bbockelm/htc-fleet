# Lending lab Macs to HTCondor

An idle Apple-silicon Mac in a computer lab runs one HTCondor job at a time. The job is a macOS program with the Mac's GPU, in a sandbox, under an account of its own. When somebody sits down, the job is gone within seconds.

Only programs built for macOS on arm64 can run. Linux, Apptainer and CUDA jobs cannot. No change to HTCondor is needed.

## What a lab Mac runs

| Process | Account | Started by | Does |
|---|---|---|---|
| `htc-zygote` | root | LaunchDaemon | enrolls the Mac with the fleet service, and runs its release |
| `htc-mac guard` | root | htc-zygote, as a launchd job | watches the owner and the job, kills, cleans up between jobs |
| `condor_master`, `condor_startd` | root and `_htcondor` | htc-zygote, as a launchd job | one static slot, reached through CCB |
| the job | `_htcjob1` | `condor_starter` | runs in the sandbox |

`_htcondor` and `_htcjob1` are hidden accounts without a password or a shell. Each has a group of its own and is not in `staff`, whose members can read parts of each other's home directories.

"Owner" below means whoever uses the Mac in person or over the network.

`htc-mac` is one Go program. Under other names it is also HTCondor's job wrapper (`job-wrapper`) and its `PREPARE_JOB` hook (`prepare-job`). With other arguments it is the startd cron job that reports the owner (`owner`), the command from which HTCondor reads the settings (`settings`), the report that says what the Mac does (`report`), the copier of HTCondor's logs (`follow-logs`), and what starts the startd once the Mac is registered with the pool's CCB (`await-ccb`). `htc-mac-gpu`, a second program, describes the GPU and reports its use.

## What a lab decides

Three settings. A new installation runs no jobs until somebody is on the list.

| Setting | Default | Meaning |
|---|---|---|
| `HTC_MAC_ALLOWED_USERS` | none | Whose jobs may run, as `name@domain`, separated by commas or spaces. `*` alone is everybody. |
| `HTC_MAC_WHILE_LOGGED_IN` | `False` | With `False`, jobs run only while nobody is logged in. With `True`, they also run while somebody is logged in and has not used the Mac for 15 minutes. |
| `HTC_MAC_PROXY_PORT` | `0` | The local port of the proxy that leads to the network. With `0`, jobs have no network. |

The settings are HTCondor configuration. `htc-mac` reads `/opt/htc-mac/etc/htc-mac.conf`, which belongs to the package and describes every setting, and then each `*.conf` of `/opt/htc-mac/etc/config.d` in name order. A setting in a later file wins. The package makes `config.d/50-site.conf` if it is not there, and an upgrade does not change it.

A Jamf policy can set them in a file of its own:

```
cat > /opt/htc-mac/etc/config.d/60-users.conf <<EOF
HTC_MAC_ALLOWED_USERS = alice@example.edu, bob@example.edu
EOF
launchctl kickstart -k system/edu.wisc.chtc.htc-fleet.guard
/opt/htc-mac/libexec/reload-condor
```

Restarting the guard ends a running job, and htc-zygote reports it as an exit of the guard.

With any of these the guard does not start, and HTCondor takes no jobs. The message names the file, and the line and setting if there is one:

- a wrong value, or a name that is not a setting and that no value refers to
- `include`, `$ENV()`, `LOCAL_CONFIG_DIR` and `LOCAL_CONFIG_FILE`
- a file in `config.d` whose name does not end in `.conf`, such as `50-site.conf.bak`, unless HTCondor skips the name too, as it does `50-site.conf~`
- a file or directory of settings that users other than root can change, or that is a symbolic link

Settings in the environment are not read.

## How a job is isolated

`USER_JOB_WRAPPER` runs as `_htcjob1`, puts the sandbox around itself and then becomes the job. Every child inherits the sandbox. If any step fails, the job does not start.

The profile, `sandbox/job.sb`, denies everything it does not name:

- **Files:** the job's directory is writable. System libraries and tools are readable. Home directories, other volumes, `/tmp`, the keychain files and HTCondor's own files are not.
- **Processes:** the job sees and signals only its own. It cannot register anything with launchd.
- **Services:** no Mach service can be reached except the Metal compiler. The camera, microphone, screen, clipboard, keychain and Apple events all sit behind such services.
- **Devices:** two IOKit clients, both for the GPU.
- **Network:** none unless `HTC_MAC_PROXY_PORT` is set, not even to the Mac itself. Unix sockets work inside the job's directory. One local port can be opened for the job's own server.

The wrapper is signed with the hardened runtime, so a job's `DYLD_` variables have no effect on it. The guard checks this when it starts and before each job, by running the wrapper with `DYLD_` variables. Where they reach it, as when System Integrity Protection is off, the guard does not start or refuses the job, and the Mac takes no jobs.

Three things HTCondor offers to jobs run outside the wrapper, and are off: user-supplied transfer plugins, pre and post commands, and `condor_ssh_to_job`. Chirp is off too. HTCondor itself transfers files by URL, outside the sandbox, as `_htcjob1`.

A job that breaks out of the sandbox is still `_htcjob1`, an account that owns nothing and has no administrator rights. A hole in the macOS kernel or the GPU driver defeats both layers. A virtual machine would add a third.

### The sandbox interface

Apple marks `sandbox-exec` as deprecated and does not document the profile language. `htc-mac` does not use `sandbox-exec`; it calls `sandbox_init_with_parameters` in libSystem, as Chromium does. Apple supports neither as an interface for others.

If Apple removes the function or changes what a rule means, the wrapper must fail closed. The function's absence stops `htc-mac` from starting, and then the Mac takes no jobs. A change in meaning is found only by running the hostile job (`probe/`), which belongs in the release test for each macOS version.

The supported alternatives are these:

- **App Sandbox:** an entitlement on a signed helper. Children inherit it. Its container directory and its fixed list of exceptions do not fit a scratch directory that changes with each job.
- **Endpoint Security:** a signed system extension that approves file and process events. It needs an entitlement from Apple and an MDM profile. It does not cover Mach services or the GPU.
- **A macOS virtual machine:** see below.

## The GPU

Metal works from inside the sandbox at native speed. `condor_gpu_discovery` finds no Apple GPU, so `MACHINE_RESOURCE_INVENTORY_GPUs` runs `htc-mac-gpu` instead. It takes `condor_gpu_discovery`'s options and prints the same form, from Metal and the IORegistry. With `HTC_MAC_GPU = False` the slot has no GPU.

The slot advertises one GPU, `GPU-apple0`, with these properties:

| Property | Value |
|---|---|
| `GPUs_DeviceName` | Metal's name for it, such as `"Apple M2 Pro"` |
| `GPUs_GlobalMemoryMb` | what Metal recommends one process uses, at most the slot's `Memory` |
| `GPUs_UnifiedMemory`, `GPUs_Integrated` | `true` |
| `GPUs_MetalFamily` | N of the highest `MTLGPUFamilyAppleN`, such as 8 for an M2 |
| `GPUs_MetalVersion` | N of the highest `MTLGPUFamilyMetalN`, 3 or 4 |
| `GPUs_ComputeUnits` | the GPU's cores |
| `GPUs_AppleDriverVersion` | the version of the GPU's kernel driver, such as `"363.5.5"` |

The GPU has no memory of its own. `GPUs_GlobalMemoryMb` is the memory lent to the job, and it is the same memory as the slot's `Memory`.

`htc-mac-gpu -monitor` is the startd cron job `GPUs_MONITOR`, in the form of `condor_gpu_utilization`. Each second it reads `Device Utilization %` and `In use system memory` from the GPU's `PerformanceStatistics` in the IORegistry, which every user may read, and every ten seconds it reports the busy seconds and the peak memory. From these the startd computes `DeviceGPUsAverageUsage` and `DeviceGPUsMemoryPeakUsage` for the slot, and `GPUsUsage` and `GPUsMemoryUsage` for the job. Both numbers cover the whole Mac, not only the job.

## Limits

macOS has no cgroups.

- **Memory:** the installer lends five eighths of the Mac's memory: 10 GB of 16, 20 GB of 32. `taskpolicy -m` makes the kernel kill the first process at the limit, not counting mapped files. The guard adds up all the job's processes every half second, mapped model weights included, and kills the job when it is over the limit or the system reports critical memory pressure. A job can overshoot for up to half a second.
- **Disk:** `EXECUTE` is a directory on the APFS volume `HTCJobs`, mounted `nosuid,nodev` and left out of Time Machine. Its quota is `HTC_MAC_JOBS_DISK_MB`, or a third of the free disk when the volume is made. The volume shares the free space of the Mac's disk and holds none back. `statfs` on it reports what is free under the quota, and that is the startd's `Disk`. A new `HTC_MAC_JOBS_DISK_MB` makes the volume anew when HTCondor starts and nothing has the volume open.
- **GPU:** one static slot, so one job.
- **Processes:** `RLIMIT_NPROC` on the account.
- **CPU:** none. The job runs only while nobody uses the Mac.

## Between two jobs

The `PREPARE_JOB` hook asks the guard to clean up before each job. If that fails, the job goes back to the queue. The guard

1. kills every process of `_htcjob1`
2. removes whatever the account has in launchd, and its System V segments
3. deletes the account's files in `/tmp`, `/var/tmp` and `/Users/Shared`
4. deletes its per-user temporary and cache directories, compiled Metal shaders included
5. deletes every job directory but the new job's.

## Giving the Mac back

The owner counts as back on any of these: a key or the mouse, input to a terminal, or a screen sharing connection. With `HTC_MAC_WHILE_LOGGED_IN` off, so does any login: on the screen, put aside by fast user switching, or over SSH with a terminal. If one cannot be read, the owner counts as back.

1. The guard notices within half a second and tells the startd through a startd cron job.
2. `PREEMPT` becomes true. The job gets `SIGTERM`, and HTCondor saves its files if it asked for `ON_EXIT_OR_EVICT`.
3. Whatever still runs after 10 seconds is killed by the guard, whatever state HTCondor is in.
4. The slot stays in HTCondor's Owner state until the owner is away again.

Jobs are never suspended, because a suspended job keeps its memory. A new job starts after 15 minutes without use.

No job starts while macOS counts the network as expensive, as over an iPhone's Personal Hotspot or a cellular modem, or as constrained by Low Data Mode. Jobs that are running finish.

### Sleep, power and restarts

The guard holds off idle sleep while a job runs and at no other time. A Mac that has fallen asleep takes no jobs, so the lab's power settings must keep it awake during the hours it is lent.

With FileVault on, nothing starts after a restart until somebody unlocks the disk. Managed updates that restart the Mac need an authenticated restart, or the Mac stays away from the pool until its next user logs in.

## Which jobs may come

A job must opt in:

```
requirements  = OpSys == "macOS" && Arch == "ARM64" && GPUs_MetalFamily >= 7
+WantMac      = true
request_gpus  = 1
+is_resumable = true

executable    = answer.sh
transfer_input_files    = llama, model.gguf, prompts.txt
transfer_output_files   = answers.jsonl
should_transfer_files   = YES
when_to_transfer_output = ON_EXIT_OR_EVICT

request_cpus   = 4
request_memory = 2500MB
request_disk   = 3GB

queue
```

`request_memory` includes the model. The job brings its own programs; llama.cpp's macOS build works as published. `getpwuid` and POSIX shared memory do not work in a job; `HOME`, `TMPDIR` and `USER` are set.

The job's user must also be in `HTC_MAC_ALLOWED_USERS`. `User` in the job is set by the access point, so the list is as strong as the access point's authentication.

An expression in `/private/var/htc-mac/pool.d/pool.conf` can narrow it further, for example to a project:

```
AllowedJobs = (TARGET.AcctGroup ?: "") == "llm-course"
```

## The network

The default is no network. With `HTC_MAC_PROXY_PORT` set, the sandbox opens that local port and nothing else. A proxy listens there, run by us under another account, and it decides which destinations are allowed. The sandbox can filter by local port but not by remote address, so the proxy is the only place for a list of destinations.

The optional virtual network takes the same shape: the proxy sends the job's connections through the tunnel. The job gets no interface and no address of its own. Programs that ignore proxy settings have no network.

Packet filter rules by account are a second layer, and also cover HTCondor's own file transfers for the job. Apple does not support third-party use of the packet filter.

## Installing with Jamf

`make mac-pkg HTCONDOR=DIR` (through `package/build`) makes one package: `htc-mac`, HTCondor, `htc-ccb`, htc-zygote and its LaunchDaemon, the HTC Fleet menu bar app, and scripts that create the accounts, the volume and the configuration. It contains no secret. The package must be signed and notarized; `package/make-pkg` does both when it is given the identities and the notarytool key. `package/background.mobileconfig` keeps users from switching the daemons off. `package/remove` takes everything away again, and Jamf can run it as a policy. After an install the HTC Fleet app opens for the user at the screen; on a Mac that is connected, or whose fleet a file in `/etc/htc-zygote/config.d` names, it opens in the menu bar alone, and an install with the `installer` command opens it only to restart a copy that ran before.

The guard and HTCondor are the two process components of `chtc-mac`, the release for `darwin/arm64` that `spark/tools/release --mac` writes:

```
{"name": "guard", "kind": "process", "program": "/opt/htc-mac/bin/htc-mac", "command": ["guard"]},
{"name": "condor", "kind": "process", "program": "/opt/htc-mac/libexec/start-condor", "after": ["guard"],
 "config_dir": "/private/var/htc-mac/pool.d",
 "files": [{"path": "pool.conf", "template": "COLLECTOR_HOST = {{CONDOR_HOST}}\nAllowedJobs = {{AllowedJobs}}\nUSE_OUTBOUND_CCB = {{USE_OUTBOUND_CCB}}\nCCB_OUTBOUND_NEXT_HOP = {{CCB_OUTBOUND_NEXT_HOP}}\n", "reload": true}],
 "token_file": "/private/var/htc-mac/tokens.d/pool",
 "reload": ["/opt/htc-mac/libexec/reload-condor"],
 "report": ["/opt/htc-mac/bin/htc-mac", "report"]}
```

`htc-mac report` tells htc-zygote what the Mac does, as `ep report` does on Linux: `CpusBusy` and `GpusBusy` of a running job, and `JobsBlockedBy` and `JobsReason` when no job may start. The categories are `fault` (HTCondor's own reason that it cannot use the Mac, HTCondor not started or not answering, the pool's collector not taking the Mac's ads, or wrong settings), `unseen` (the guard's report is missing or older than 10 seconds), `owner` (somebody uses the Mac or is logged in, or it has not been unused for `HTC_MAC_IDLE_SECONDS`), `metered` (the network is metered), `disk` (less than `HTC_MAC_FREE_DISK_MB` free) and `starting`. It asks the startd with HTCondor's `condor_status -direct`, within 12 seconds.

The pool knows the Mac as its host name, or its local host name if it has no host name, up to the first dot and with `-scavenge` after it, as it knows a Linux execution point. `UID_DOMAIN` and `FILESYSTEM_DOMAIN` are HTCondor's defaults, that name. `PRIVATE_NETWORK_NAME` is the boot's session UUID, so that HTCondor's tools reach the startd directly. `htc-mac settings` prints all three.

`start-condor` gives the jobs' volume to the user and group of `CONDOR_IDS`, mode 755, and stops with a line that says what it found if the volume then belongs to anybody else or has another mode. An upgrade does not change the volume's owner.

`start-condor` starts `htc-mac follow-logs` beside `condor_master`, as its child. It copies `MasterLog`, `StartLog`, `CcbLog` and the starters' logs to its output, which is the `condor` component's log that htc-zygote sends to the fleet service. Each line starts with the name of its file. At the start it copies the last 50 lines of `MasterLog` and the last 20 of `StartLog` and `CcbLog`, and then each new line, through HTCondor's rotations. It copies at most 2 KiB of a line and 8 KiB a second, and says how many lines it left out. It reads the logs as the user that owns their directory, and ends when `condor_master` does. The fleet service shows the starters' lines only to staff, and the startd's to the Mac's owner without users, addresses and job IDs; see [docs/fleetd.md](../../docs/fleetd.md#logs).

The package's `postinstall` allows exactly these programs and directories, and the settings `COLLECTOR_HOST`, `USE_OUTBOUND_CCB`, `CCB_OUTBOUND_NEXT_HOP` and `AllowedJobs`, which must be one expression, in `pool.conf`, in `/etc/htc-zygote/config.d/10-mac.conf`. `check-pool` takes `USE_OUTBOUND_CCB` only as `true` or `false`, in any case, and `CCB_OUTBOUND_NEXT_HOP` only empty or as `wss://` and then letters, digits and `. _ : / -`. `docs/zygote.md` describes how htc-zygote runs them.

The release's settings, from the profile or the machine:

| Setting | Default | |
|---|---|---|
| `CONDOR_HOST` | `cm.chtc.wisc.edu` | The pool's central manager, `COLLECTOR_HOST` in `pool.conf` |
| `AllowedJobs` | `True` | Which jobs may run, of those whose users the Mac allows |
| `USE_OUTBOUND_CCB` | `false` | `true`: HTCondor's connections, to the pool and to access points, go through a tunnel to `CCB_OUTBOUND_NEXT_HOP` |
| `CCB_OUTBOUND_NEXT_HOP` | empty | The broker at the other end of the tunnel, such as `wss://htc-fleet-ccb.chtcdev.chtc.io/ccb/tunnel` |

A change of any of them reloads HTCondor.

With `USE_OUTBOUND_CCB = true`, `85-outbound.conf` adds `htc-ccb`, from the golang-ccb release that `spark/ccb.env` names, to `DAEMON_LIST` as `CCB`, as the execution point of `chtc-spark-vpn` does. `condor_master` runs it as `_htcondor` (`CCB_USERID`), behind the shared port as `ccb`. It holds a WebSocket to `CCB_OUTBOUND_NEXT_HOP`, and HTCondor's daemons make their connections through it (`OUTBOUND_CCB_ADDRESS = <127.0.0.1:$(SHARED_PORT_PORT)?sock=ccb>`). The Mac stays registered with the pool's CCB, `CCB_ADDRESS = $(COLLECTOR_HOST)`, through the tunnel. Files that jobs name by URL are fetched directly. `htc-ccb` shows the pool's token to the broker at the other end: `ccb-token`, which `start-condor` and `reload-condor` run, copies `tokens.d/pool` to `ccb-tokens.d/pool`, owned by `_htcondor` with mode 600 in a directory of root's with mode 750, and removes `ccb-tokens.d` when `USE_OUTBOUND_CCB` is not `true`. Without `USE_OUTBOUND_CCB`, `htc-ccb` does not run and HTCondor's configuration is as before.

With `USE_OUTBOUND_CCB`, `condor_master` starts without the startd: `85-outbound.conf` has `DAEMON_LIST = MASTER, CCB $(HTC_MAC_READY_DAEMONS)` and includes `run/ready.conf` if it is there. `start-condor` removes the shared port's address file, `lock/shared_port_ad`, writes `ready.conf` with no daemons, and starts `htc-mac await-ccb` beside `condor_master`, as its child. It says that it waits for the pool's CCB, naming `CCB_OUTBOUND_NEXT_HOP`, and says it again every 5 minutes. When the shared port's log says that it registered with the CCB, `await-ccb` sends `condor_master` SIGHUP, at which the shared port writes its address again; the shared port also writes it every 5 minutes. Once that address names the CCB, `await-ccb` writes `HTC_MAC_READY_DAEMONS = , STARTD` to `ready.conf`, sends `condor_master` SIGHUP, and ends; the startd starts with an address through the pool's CCB. `await-ccb` also ends when `condor_master` does. The shared port's first registration comes before `htc-ccb` runs and fails after 20 seconds; the second, 10 seconds later, succeeds, and the startd starts about 30 seconds after `condor_master`. `await-ccb` reads the address file and the log as root, and only files that are not links and have one name. When a reload turns `USE_OUTBOUND_CCB` on, `reload-condor` writes `ready.conf` with the startd if there is none, and the startd keeps running. Without `USE_OUTBOUND_CCB`, `start-condor` removes `ready.conf` and starts no `await-ccb`.

With `HTC_MAC_COLLECTOR_RELAY = True`, the default, the master and the startd send their ads to `htc-collector-relay` (`cmd/htc-collector-relay`, in `libexec`), which `90-collector-relay.conf` adds to `DAEMON_LIST` as `COLLECTOR_RELAY`, before the startd. `condor_master` runs it as `_htcondor`, behind the shared port as `collector_relay`; `MASTER.COLLECTOR_HOST` and `STARTD.COLLECTOR_HOST` name it, and tools and the relay keep `COLLECTOR_HOST` from `pool.conf`. It takes `UPDATE_MASTER_AD`, `UPDATE_STARTD_AD`, `UPDATE_STARTD_AD_WITH_ACK`, `INVALIDATE_MASTER_ADS` and `INVALIDATE_STARTD_ADS` from this Mac's own daemons, authenticated with FS and encrypted, and sends each at once to every collector in `COLLECTOR_HOST`, with a startd's private ad beside its public one, over an encrypted connection with the pool's token, and with `USE_OUTBOUND_CCB` through `htc-ccb`. It keeps the latest ads of each daemon and sends them again when a collector that failed takes ads again, trying after 5 seconds and then up to every 2 minutes. An acknowledged update that fails is not tried again. Told to stop, by SIGTERM, SIGQUIT or `condor_off`, it takes commands for 2 more seconds and tries once, within 5 seconds, what waits. It starts a new security session with each collector every 20 minutes. It writes `spool/collector_relay.json` (`HTC_EP_COLLECTOR_RELAY_STATE_FILE`) at each change and every minute: for each collector and for master and startd ads, the last success, the last error and the failures since. `htc-mac report` says `fault` when that file is missing or 3 minutes old, when a collector has not taken the ads for 2 minutes, or when the master or the startd has sent none for 20 minutes. `collector-relay`, which `start-condor` and `reload-condor` run, writes `run/collector.conf` with `HTC_MAC_POOL_COLLECTOR`, the value of `COLLECTOR_HOST`, which the startd's `CCB_ADDRESS` names, and copies `tokens.d/pool` to `relay-tokens.d/pool` as `ccb-token` copies it; without `HTC_MAC_COLLECTOR_RELAY`, or without the pool's token, it removes both and the daemons advertise to the collector themselves. A reconfiguration that changes the collectors or the brokers takes effect without a restart; what waits for a collector that is no longer named is dropped.

Updates are new versions of the package. Jamf, or a person, installs them; or, once the Mac's owner turns on automatic updates on its page in the fleet service, htc-zygote installs the signed package of each update itself. `ZYGOTE_SELF_UPDATE` in `/etc/htc-zygote/config.d` decides instead of the page when it is `False` (never) or `True` (always); `Auto`, the default, leaves it to the page. See [docs/zygote.md](../../docs/zygote.md#updates-of-htc-zygote).

The package's `postinstall` ends a running HTCondor with `restart-condor`, and launchd then runs the new `start-condor`. `restart-condor` runs `condor_off -master -drain`: the startd drains, which evicts a running job at once and shows in `condor_status` as `Drained`, and exits, and then `condor_master` exits. Without a startd, `condor_master` exits at once. A `condor_master` that does not take the drain gets SIGTERM, and one that still runs two minutes later SIGQUIT; `postinstall` waits that long at most. `60-accounts.conf` lets root, by FS alone, send HTCondor's administrative commands.

### Enrolling a lab

1. After installation each Mac makes its own ML-DSA-87 key. The private key never leaves the Mac.
2. A Jamf extension attribute reports the key's thumbprint, the `Thumbprint:` line of `htc-zygote key`, to Jamf with the inventory.
3. A member of staff signs in to the fleet service and names the Jamf group "Lab 120". The service reads the group's thumbprints through the Jamf API, with an OAuth client that can only read computers.
4. Each Mac starts the usual device flow. The service approves a request whose key is on the list and leaves all others waiting for a person. To get a token, the Mac must sign with that key.

A stranger who has the package has a key that is not in Jamf, and waits. Without access to the Jamf API, staff upload the group's inventory export instead.

[CONTRACT.md](CONTRACT.md) has what the fleet service and htc-zygote still lack for this.

## Measurements

MacBook Pro, M2 Pro, 32 GB, macOS 27.2.1. Qwen2.5-1.5B-Instruct Q4_K_M (1.04 GiB), llama.cpp b13378, 512 tokens of prompt and 64 or 128 written. Other work kept the machine busy throughout, so speeds are comparable only between rows with the same load.

| Measured | Load | Result |
|---|---|---|
| macOS GPU, no sandbox, median of 3 runs | 60 to 150 | reads 1424 tokens/s, writes 71 |
| macOS GPU, the job's sandbox, median of 3 runs, alternating with the row above | 60 to 150 | reads 1468 tokens/s, writes 76 |
| macOS GPU, no sandbox | 25 to 60 | reads 1469 tokens/s, writes 113 |
| macOS CPU, 4 threads | 25 to 60 | reads 242 tokens/s, writes 81 |
| Linux virtual machine, CPU, 4 threads | 25 to 60 | reads 153 to 180 tokens/s, writes 58 to 69 |
| Owner back until the last process of the job is gone, three runs | 40 to 190 | 1.1, 2.2 and 2.8 s |
| Owner back until the job is in the queue again, three runs | 40 to 190 | 1.8, 2.4 and 3.0 s |
| GPU memory in use on the whole Mac before, during and after the job, median of three runs | 40 to 190 | 1608, 2991 and 1331 MB |
| Mach services that the hostile job tried and reached | | 2736 and 0 |

The sandbox made no difference that could be told from noise.

## The alternatives

- **Linux in a virtual machine:** runs existing arm64 Linux containers on the CPU. The virtual GPU (Venus) did not start with Fedora's own Mesa; it needs a patched one. Red Hat reports up to 75 to 80% of native speed with it. x86-64 programs need emulation, and CUDA jobs do not run.
- **macOS in a virtual machine:** the strongest isolation that has Metal. Cua measured llama.cpp at 4 to 9% of native speed in an unmodified guest.
- **Linux jobs with a model service on the Mac:** runs jobs that only call a model over HTTP. The trusted service reads model files that the jobs bring, and all jobs share it. It needs both the virtual machine and everything in this design that gives the Mac back.

## Not yet run

The prototype ran without administrator rights: one account, a personal pool, a simulated owner and simulated logins. htc-zygote's tests run the guard and HTCondor as process components against a simulated launchd: start order, crashes, rollback, drain and replace, reloads, removal and the policy's refusals. They run `launchctl` against the real launchd in the user's own domain, and lint each plist that htc-zygote writes with `plutil`. The package is built unsigned.

The workflow `HTCondor for macOS` installs the package on a CI runner, enrolls it with a test htc-fleetd and assigns it chtc-mac (`e2e/mac`). GitHub's runners have System Integrity Protection off. The workflow builds htc-mac there with the tag `htc_mac_ci_sip_off`, with which the guard runs anyway, so the test requires every component running, HTCondor's daemons up and the startd taking the jobs' directory, as on a Mac with System Integrity Protection on. Without the tag and with System Integrity Protection off, the test requires the guard's refusal, reported to the service. A release refuses an htc-mac built with the tag.

These have not run: the package's scripts, htc-zygote in the system domain as root, a component under another account, the two accounts, cleaning up as root, Metal with nobody logged in, sleep, FileVault, packet filter rules, the proxy, MLX, signing and notarizing, and enrollment.

`demo/run` repeats the demonstration. `go test ./macmini/...` runs the hostile job.
