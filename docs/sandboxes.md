# Sandboxes

A sandbox is one virtual machine with its own disk, network and lifecycle:

- a **Linux microVM** booted from any `linux/arm64` OCI image, or
- a **macOS VM** cloned from a sealed macOS image.

Both run under Apple's Virtualization.framework, one `tupac-vmm` process per VM, and are driven
by the TUPAC guest agent over vsock. You use them through the same commands and API.

This page uses the CLI. Every command has an API equivalent (see [api.md](api.md)), and
`--json` prints machine-readable output.

## Create

```sh
tupac sandbox create --image ubuntu:24.04 --name dev
tupac sandbox create --image python:3.12 --cpu 2 --memory 2GiB --disk 20GiB
tupac sandbox create --image macos-15-tupac --name mac1 --memory 4GiB
```

`create` admits the sandbox, clones its disk and boots it. It returns when the guest agent
answers, so the next `exec` works right away. Useful flags:

| Flag | Meaning |
|---|---|
| `--name` | a unique, human-friendly name; any command accepts the name or the `sbx-…` ID |
| `--cpu`, `--memory`, `--disk` | resources (defaults: `[compute.linux]` / `[compute.macos]` in the [config](configuration.md)) |
| `-e KEY=VALUE` | environment variable for every exec |
| `-l KEY=VALUE` | label; filter with `tupac sandbox ls -l KEY=VALUE` |
| `--network`, `--allow`, `--deny` | network profile and egress rules (see [networking.md](networking.md)) |
| `--preview PORT[:access]` | HTTPS preview URL for a guest port |
| `--ttl 2h` | destroy automatically after this long |
| `--auto-sleep 30m` | sleep after this much inactivity (no exec, files, preview or port-forward traffic) |
| `--restart on-failure` | restart automatically when the VM fails (`always`: also when the guest shuts down); see [Restart policy](#restart-policy) |
| `--queue` | wait for capacity instead of failing (see [Capacity](#capacity-and-queueing)) |
| `--no-wait` | return once the sandbox is admitted, without waiting for the boot |
| `--timeout 5m` | how long `create` waits for the boot |
| `--from-snapshot snp-…` | start from a snapshot's disks instead of an image |
| `--volume NAME:/target`, `--volume /host/path:/target` | share a directory into the guest; append `:ro` for read-only (see [Volumes](#volumes-and-host-directories)) |
| `--rosetta` | Linux: run x86_64 binaries with Rosetta (see [Rosetta](#rosetta-for-linux)) |
| `--toolchain NAME` | macOS: attach a toolchain disk (see [images.md](images.md#toolchain-disks)) |

Resource minimums are 128 MiB of memory for Linux and 2 GiB for macOS.

## Run commands

```sh
tupac sandbox exec dev -- uname -a                       # streams stdout/stderr, exits with the command's code
tupac sandbox exec dev --shell -- 'apt-get update && apt-get install -y git'
tupac sandbox exec dev -u nobody -w /tmp -e DEBUG=1 -- env
echo hello | tupac sandbox exec dev -i -- cat            # forward stdin
tupac sandbox exec dev -t -- top                         # with a terminal
tupac sandbox exec dev --timeout 30s -- ./slow-test.sh   # killed after 30 s
tupac sandbox ssh dev                                    # interactive shell
tupac sandbox ssh mac1 -u admin                          # as a guest account
```

`ssh` does not use SSH. It is an interactive terminal over the same vsock channel as `exec`,
so the guest needs no `sshd` and no network.

Long-running work goes in a **background process**. It survives the CLI, API clients and
daemon restarts:

```sh
tupac process start dev -- python3 -m http.server 8000
tupac process ls dev
tupac process logs dev prc-… -f
tupac process kill dev prc-…                   # SIGTERM to the process group; -s 9 for SIGKILL
```

## Files

```sh
tupac sandbox cp ./main.py dev:/work/main.py     # file
tupac sandbox cp ./project dev:/work/project     # directory (sent as a tar stream)
tupac sandbox cp dev:/work/out ./out             # and back
```

The API also lists directories, creates directories and moves files (`/files`, `/files/mkdir`,
`/files/move`).

## Observe

```sh
tupac status                    # host capacity, macOS slots, every sandbox
tupac sandbox ls                # -a includes destroyed ones, --state running, -l KEY=VALUE
tupac sandbox get dev           # full JSON, including stateReason after a failure
tupac sandbox stats dev         # guest load, memory and disk usage
tupac sandbox logs dev -f       # guest serial console
tupac sandbox logs dev --vmm    # the tupac-vmm process log (boot problems)
tupac events --type sandbox.    # live state changes
```

## Lifecycle

```
            create                       sleep
 queued ─► provisioning ─► starting ─► running ─────► sleeping
                              ▲          │ stop          │ start / wake
                              │          ▼               │
                              └──────── stopped ◄────────┘
                                 start
     any state ── rm ──► destroying ─► destroyed        failures ─► error ── start ──► starting
```

| Command | Effect | Keeps |
|---|---|---|
| `tupac sandbox stop dev` | clean guest shutdown (`-f` powers off at once) | disk |
| `tupac sandbox start dev` | boots a stopped sandbox, wakes a sleeping one | |
| `tupac sandbox sleep dev` | saves the VM's memory to disk and ends the VM | disk + memory |
| `tupac sandbox wake dev` | restores the memory: processes continue where they were | |
| `tupac sandbox rm dev` | destroys the VM and moves its files to the trash | nothing |

Stopped and sleeping sandboxes use no CPU or memory, and a sleeping or stopped macOS sandbox
gives up its macOS slot. Sleeping is how you keep many macOS environments around and run any
two of them.

A saved memory state can only be restored into the same virtual machine. Each sandbox keeps its
platform identity (`machine-id.bin` in its directory) for its whole life, so this always holds.
In the rare case a state cannot be restored (for example after a macOS host update),
`start`/`wake` boots the sandbox from its disk instead and logs a warning. The processes that
were running are gone, the files are not.

Destroyed sandboxes stay in the trash for `storage.trash_grace` (24 h) and are then deleted;
their records are listed with `ls -a` for 7 days.

### When a sandbox fails

A sandbox in `error` shows why in `stateReason` (`tupac sandbox get dev`):

| Reason | Meaning | What to do |
|---|---|---|
| `vmm_lost` | the VM process vanished without an exit record: host reboot, crash or `kill -9` | `tupac sandbox start dev` boots it again from its disk |
| `vmm_exited: …` | the VM process exited with an error, quoted after the colon | read it, plus `tupac sandbox logs dev --vmm` |
| `interrupted` | provisioning did not finish (the daemon died mid-way) | `rm` and create again |
| boot errors | the guest did not answer within the boot timeout; macOS first-boot failures include what the guest's own logs say | see [operations.md](operations.md#troubleshooting) |

A guest that shuts itself down (`poweroff` or `shutdown` inside it, or the Mac shutting down)
leaves its sandbox `stopped`, with `stateReason` `vmm_exited: guest-stopped`. TUPAC notices
a VM that ended within about 5 seconds.

### Restart policy

`--restart` (API: `lifecycle.restartPolicy`) restarts a sandbox automatically when its VM
ends without TUPAC being asked:

| Policy | Restarts after a failure (`error`) | Restarts after a guest shutdown |
|---|---|---|
| `never` (default) | no | no |
| `on-failure` | yes | no |
| `always` | yes | yes |

```sh
tupac sandbox create --image ubuntu:24.04 --name api --restart always
```

- The first restart is immediate. If the sandbox fails again within 10 minutes of a restart,
  the next one waits 10 seconds, then 20, 40 and so on, up to 5 minutes.
- A restart that cannot start (no capacity, a boot error) is tried again after the same
  backoff. `tupac sandbox get` shows `restarts.count`, `restarts.nextAt` and
  `restarts.lastError`; `tupac sandbox ls` shows `(restarting)` while one is pending.
- After the Mac reboots, tupacd restarts these sandboxes as soon as it starts.
- `tupac sandbox stop`, `sleep` and `rm` never trigger a restart, and `stop` cancels a pending
  one. While the [kill switch](networking.md#kill-switch) is engaged nothing restarts.
- Each automatic restart emits a `sandbox.restart` event.

## Snapshots and forks

A snapshot is an instant copy-on-write clone of the sandbox's disks. With `--memory` it also
saves the running memory.

```sh
tupac snapshot create dev --name before-upgrade            # disks only; a running VM pauses for a moment
tupac snapshot create dev --name warm --memory             # disks + memory
tupac snapshot ls dev
tupac snapshot restore dev snp-… --start                   # roll back in place (stops the sandbox first)
tupac sandbox create --from-snapshot snp-… --name dev2     # fork: a new sandbox from the snapshot's disks
tupac snapshot rm snp-…
```

- **Restoring in place** a snapshot that has memory resumes exactly where the snapshot was
  taken.
- **Forks** boot fresh from the copied disks. A fork is a different machine, so it cannot use
  the memory state.
- Snapshots survive the sandbox: you can fork from the snapshot of a destroyed sandbox.

## Capacity and queueing

TUPAC admits a sandbox only if the Mac can actually run it:

- **Memory.** Guests share the host's RAM minus a reserve of max(`resources.memory_reserve`,
  20 % of RAM): 12.5 GiB on a 16 GB Mac, 25.6 GiB on 32 GB. Stopped and sleeping sandboxes do
  not count. Memory is not overcommitted by default (`resources.overcommit_memory = 1.0`).
- **CPU.** A sandbox gets at most as many vCPUs as the host has cores. In total, vCPUs may be
  overcommitted 2× (`resources.overcommit_cpu`).
- **macOS slots.** At most two macOS VMs run at a time on a Mac. This is Apple's license and
  Virtualization.framework limit. macOS VMs started by other apps (Tart, UTM, Parallels) take
  slots too.
- **Memory pressure.** No new sandbox starts while macOS reports critical memory pressure.
- **Disk.** The storage volume must keep `storage.min_free` (25 GiB) free after the new disk.

When something does not fit, `create` fails at once with an HTTP problem:

| Problem | Status | Meaning |
|---|---|---|
| `capacity/memory-exhausted` | 429 | not enough unreserved memory |
| `capacity/cpu-exhausted` | 429 | vCPU budget used up |
| `capacity/macos-slots-exhausted` | 429 | two macOS VMs already running |
| `capacity/foreign-macos-vm` | 429 | another app's macOS VMs hold the slots |
| `storage/insufficient-space` | 507 | not enough free disk |
| `capacity/admissions-frozen` | 503 | the kill switch is engaged |

With `--queue` (API: `"scheduling":{"onCapacity":"queue"}`) the sandbox waits in `queued`
instead, and starts as soon as capacity frees up:

- Higher `scheduling.priority` goes first; otherwise first come, first served.
- `scheduling.queueTimeout` bounds the wait; a sandbox still queued then is dropped, with
  `scheduling/queue-timeout` as its `stateReason`.

```sh
tupac sandbox create --image macos-15-tupac --memory 4GiB --name mac3 --queue
tupac sandbox sleep mac1          # frees a slot: mac3 starts
```

### Warm pools

For Linux sandboxes that must be ready at once, a [warm pool](configuration.md#warm-pools)
keeps a few booted ahead of time and asleep. A create with the pool's image and resources
wakes one instead of booting: it runs in about the time of a wake, with the request's name,
labels, environment and network policy. Volumes and Rosetta need devices that a saved VM
does not have, so such creates boot as usual. `tupac status` shows how many members are
ready.

## Volumes and host directories

`--volume` shares a directory into the guest with virtio-fs:

- `--volume cache:/cache`: a named volume, kept in `<storage>/tupac/volumes/cache` and
  independent of any sandbox.
- `--volume /Users/me/src:/src`: a host directory. Allowed only under
  `storage.allowed_mount_roots` in the configuration (none by default).
- `--volume /Users/me/datasets:/data:ro`: read-only. The guest cannot change the files.

The guest agent mounts every share at its target on each boot and wake, creating the
directory if needed. Tags are numbered in order (the first share is `tupac0`, the second
`tupac1`), as `mount` inside the guest shows.

```sh
tupac sandbox create --image ubuntu:24.04 --name dev --volume cache:/cache
tupac sandbox exec dev -- df -h /cache
```

Where a share can go:

- Linux: any absolute path except `/` and the guest's `/proc`, `/sys`, `/dev` and `/.tupac`.
- macOS: inside `/Users`, `/Volumes`, `/Applications`, `/Library`, `/opt`, `/usr/local`,
  `/private`, `/tmp` or `/var`. The rest of the disk is the read-only system volume.

A guest agent older than the host does not mount shares (the daemon log says so): run
`tupac guest install` again for Linux, or seal the macOS image again. See
[Upgrading](operations.md#upgrading).

## Rosetta for Linux

`--rosetta` lets a Linux sandbox run x86_64 Linux binaries through Apple's Rosetta. Rosetta must
be installed on the Mac (`softwareupdate --install-rosetta`). On each boot, the guest agent
mounts it at `/run/rosetta` and registers it with `binfmt_misc` as the handler for x86_64
executables, so they just run:

```sh
tupac sandbox create --image ubuntu:24.04 --name x86 --rosetta
tupac sandbox exec x86 -- cat /proc/sys/fs/binfmt_misc/rosetta
```

x86_64 programs also need x86_64 libraries in the image (for example from Debian/Ubuntu
multiarch packages), as on any Linux system.

## Automatic cleanup

- `--ttl` destroys a sandbox when the time is up, whatever it is doing.
- `--auto-sleep` sleeps a running sandbox after that long without activity. Activity is exec,
  file transfers, preview requests and port-forward connections.
- With `wakeOnRequest` (the default), a sleeping sandbox with a preview wakes on the first
  request. Use `--no-wake` to turn that off.

TUPAC checks TTLs and idle sandboxes every 30 seconds.
