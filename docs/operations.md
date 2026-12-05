# Operations

How to run TUPAC unattended, keep it healthy, upgrade it, back it up and fix it.

## Preparing the Mac

`tupac doctor` checks everything a 24/7 host needs, and `tupac doctor --fix` applies the safe
fixes after asking (`-y` to skip the questions).

| Area | Checks |
|---|---|
| Hardware | Apple Silicon, memory, running directly on hardware (not nested) |
| macOS | version, automatic updates that could restart the host |
| Virtualization | Virtualization.framework works, `tupac-vmm` is signed with its entitlement, macOS VMs of other apps |
| Storage | volume, APFS clones, free space, external disk, Spotlight and Time Machine exclusions |
| Power | `pmset`: no system or disk sleep, restart after power failure, wake on network, no Power Nap |
| Availability | FileVault (see below) |
| Service | service account, LaunchDaemon |
| Network | Tailscale, egress enforcement, preview DNS and certificates, cluster, firewall |
| Accounts | iCloud signed in on the host |
| Configuration | file, listeners, network mode |
| Guest | Linux kernel and initramfs installed |

**FileVault.** With FileVault on, a Mac that restarts after a power loss waits at the unlock
screen, and TUPAC stays down until someone unlocks it. Choose: keep FileVault for security, or
turn it off for unattended recovery. Planned restarts can skip the unlock screen once with
`sudo fdesetup authrestart`.

## Running 24/7 as a system service

The per-user setup from [getting started](getting-started.md) runs tupacd while you are logged
in. A production host runs it as a LaunchDaemon instead: it starts at boot without anyone
logged in, runs as the hidden `_tupac` service account, and restarts if it crashes.

```sh
# the latest release (from source: make build && sudo make install)
curl -fLO https://github.com/swissmarley/tupac/releases/latest/download/tupac-darwin-arm64.tar.gz
tar xzf tupac-darwin-arm64.tar.gz && (cd tupac-darwin-arm64 && sudo ./install.sh)

sudo tupac init --system --service-account --storage-root /Volumes/TupacData
sudo tupac guest install                             # from source: --kernel path/to/Image
sudo tupac service install                           # installs and starts dev.tupac.tupacd
sudo tupac key create --name me --scope admin --save # your admin key, in ~/.config/tupac/credentials
tupac status
```

- The configuration is `/Library/Application Support/TUPAC/tupac.toml`
  ([reference](configuration.md)).
- `--service-account` creates `_tupac` and gives it the storage directory.
- The daemon's socket belongs to `_tupac`, so your own `tupac` commands connect to
  `127.0.0.1:7443` with the key saved by `key create --save`.
- The log is `<storage>/tupac/logs/tupacd.log`.
- `sudo tupac service print` shows the LaunchDaemon property list; `sudo tupac service
  uninstall` removes it.

Control the service:

```sh
sudo launchctl kickstart -k system/dev.tupac.tupacd                            # restart tupacd
sudo launchctl bootout system/dev.tupac.tupacd                                 # stop it (until the next boot)
sudo launchctl bootstrap system /Library/LaunchDaemons/dev.tupac.tupacd.plist  # start it again
```

launchd keeps the service alive, so `tupac down` on a service host only restarts tupacd.

Stopping or restarting tupacd does **not** stop sandboxes: each VM runs in its own `tupac-vmm`
process, and tupacd re-adopts the running VMs when it starts again.

## Data and state

Everything lives under `<storage>/tupac`:

| Path | Contents |
|---|---|
| `state/tupac.db` | the SQLite database: sandboxes, snapshots, previews, keys, nodes, events |
| `state/pepper` | the secret that API keys are hashed with |
| `state/pki/`, `state/acme/` | the preview CA and certificates |
| `state/cluster-ca/`, `state/cluster/` | the cluster CA (controller) or this node's identity (worker) |
| `state/tsnet/` | the Tailscale device identity |
| `state/ui.key` | the key that signs dashboard sessions |
| `state/backups/` | hourly database backups |
| `logs/tupacd.log` | the daemon log |
| `images/` | images, guest kernel, toolchain disks |
| `sandboxes/<id>/` | each sandbox's disks, machine identity and saved memory |
| `snapshots/<id>/` | snapshot disks and memory |
| `volumes/<name>/` | named volumes |
| `trash/` | deleted items, kept for `storage.trash_grace` |

Runtime files (sockets, per-VM records) are in `/var/tupac/run`, or `/tmp/tupac-<uid>` per user.

## Housekeeping

tupacd does its own housekeeping:

| Every | What |
|---|---|
| 30 seconds | destroy sandboxes past their TTL, sleep idle sandboxes (`autoSleepAfter`), start queued sandboxes that now fit |
| 2 minutes | reconcile the database with the VMs that actually run (see [Recovery](#recovery)) |
| hour | empty the trash (items older than 24 h); prune destroyed-sandbox records (7 days), events (30 days) and idempotency keys (24 h); back up the database |

## Backups

Every hour tupacd writes a consistent copy of its database to
`<storage>/tupac/state/backups/tupac-YYYYMMDDHH.db`, keeping the newest 24.

To protect the host as a whole, back up `<storage>/tupac/state` (database, secrets,
certificates, identities) regularly to another disk: it is small. Sandbox disks, images and
snapshots are large and change constantly, so TUPAC excludes its directory from Time Machine.
Protect valuable sandboxes with snapshots, or copy their data out with `tupac sandbox cp`.

To restore the database from a backup:

```sh
sudo launchctl bootout system/dev.tupac.tupacd        # per-user setup: tupac down
sudo cp <storage>/tupac/state/backups/tupac-2026120403.db <storage>/tupac/state/tupac.db
sudo launchctl bootstrap system /Library/LaunchDaemons/dev.tupac.tupacd.plist   # per-user: tupac up
```

On start, recovery reconciles the restored records with what is actually on disk and running.

## Upgrading

From a release, download the new one and run its `install.sh` (see
[getting started](getting-started.md#from-a-release-recommended)), then restart tupacd:

```sh
curl -fLO https://github.com/swissmarley/tupac/releases/latest/download/tupac-darwin-arm64.tar.gz
rm -rf tupac-darwin-arm64 && tar xzf tupac-darwin-arm64.tar.gz && (cd tupac-darwin-arm64 && sudo ./install.sh)
sudo launchctl kickstart -k system/dev.tupac.tupacd   # per-user setup: tupac down && tupac up
sudo tupac guest install                              # per-user setup: tupac guest install
tupac version
```

From source:

```sh
git pull
make build
sudo make install
sudo launchctl kickstart -k system/dev.tupac.tupacd   # per-user setup: tupac down && tupac up
tupac version
```

- Running sandboxes keep running through the restart and are re-adopted.
- The database schema is migrated automatically on start.
- `tupac guest install` puts the new Linux guest agent (and, from a release, the new kernel)
  in place: new Linux boots get them, running ones keep theirs until their next boot. From
  source, run `tupac guest install --kernel …` again when the agent changed.
- macOS images keep the agent they were sealed with. Seal them again to give new macOS
  sandboxes a newer agent.
- In a cluster, upgrade one node at a time: `tupac node drain`, upgrade, restart,
  `tupac node uncordon`.

## Monitoring

- `tupac status` and the [dashboard](dashboard.md): capacity, macOS slots, every sandbox.
- `tupac events`, or `GET /v1/events`: a live, replayable stream of everything that happens.
- `GET /v1/metrics` (scope `admin`): Prometheus metrics, for example
  `tupac_host_memory_bytes`, `tupac_host_memory_budget_bytes`, `tupac_used_memory_bytes`,
  `tupac_used_vcpus`, `tupac_host_memory_pressure`, `tupac_macos_slots_used`,
  `tupac_macos_slots_total`, `tupac_macos_slots_foreign`, `tupac_macos_queue_length`,
  `tupac_disk_available_bytes`, `tupac_kill_switch_engaged` and `tupac_uptime_seconds`.
- `GET /v1/health`, without a key, for liveness checks.
- TupacBar notifies you when a sandbox fails, a node goes down or the kill switch is engaged.

## Recovery

TUPAC is built to survive crashes of any of its parts:

- **tupacd crashes or restarts:** VMs keep running in their `tupac-vmm` processes. On start,
  tupacd re-adopts them and re-attaches their networks; traffic resumes.
- **A VM process dies:** within about 5 seconds the sandbox goes to `error` with `vmm_lost` or
  `vmm_exited: <reason>`, and its resources and macOS slot are released. A sandbox with a
  [restart policy](sandboxes.md#restart-policy) is restarted; start any other one again with
  `tupac sandbox start`.
- **The Mac reboots:** sandboxes that were running are reported as `stopped` (their guests
  were shut down with the Mac) or `error` (`vmm_lost`, if they were killed). Those with a
  restart policy that asks for it are started again when tupacd starts.
  Sleeping and stopped sandboxes are unaffected, since their memory and disks are on disk.
- **Leftovers:** stray `tupac-vmm` processes without a sandbox are stopped, orphaned sandbox
  directories go to the trash, and interrupted deletions are finished.

## Troubleshooting

| Symptom | Cause and fix |
|---|---|
| `cannot reach the TUPAC daemon` | tupacd is not running: `tupac up` (`sudo tupac up` for the service); read `tupacd.log` |
| `storage root … is not available` | the storage volume is not mounted: attach it. If it was erased or replaced, [start over](#starting-over) |
| `429 capacity/memory-exhausted` | guests are out of memory: sleep or stop sandboxes, or ask for less `--memory`. On 16 GB, 12.5 GiB are available for guests |
| `429 capacity/macos-slots-exhausted` | two macOS VMs already run: sleep one, or create with `--queue` |
| `429 capacity/foreign-macos-vm` | another app (Tart, UTM, Parallels) runs macOS VMs: quit it |
| `507 storage/insufficient-space` | free space on the storage volume: delete sandboxes, snapshots or images |
| Linux sandbox does not boot | `tupac doctor` (`guest.assets`): install the kernel with `tupac guest install`; read `tupac sandbox logs <id>` |
| macOS sandbox times out at first boot | first boots are slow: try again with fewer VMs booting at once, or raise `[compute.macos] boot_timeout`. The error lists what the guest's own logs say |
| A sandbox is in `error` | `tupac sandbox get <id>` shows `stateReason`; `tupac sandbox logs <id> --vmm` shows the VM process log; then `tupac sandbox start <id>` |
| A sandbox cannot reach a site | `tupac events --type net.flow` shows denied flows and why; check its profile and rules with `tupac sandbox egress <id>` |
| Preview shows a certificate warning | install the CA on that device: `tupac ca install` |
| Preview name does not resolve | per-user setup: create `/etc/resolver/tupac.internal` (see [networking.md](networking.md#certificates-and-dns-preview-mode)); other devices: Tailscale split DNS |
| Preview answers 502 | the app listens on `127.0.0.1` only: make it listen on `0.0.0.0`; check with `tupac sandbox ports <id>` |
| `tupac-vmm probe` fails | `tupac doctor --fix` re-signs `tupac-vmm`; make sure you run on Apple Silicon, not in a VM |

Logs to collect when you report a problem: `tupacd.log`, `tupac sandbox logs <id>` and
`tupac sandbox logs <id> --vmm`, and the output of `tupac doctor --json`.

## Starting over and uninstalling

`tupac uninstall` stops tupacd and every VM and removes what TUPAC set up on this Mac: the
LaunchDaemon, the configuration and API key (`~/.config/tupac`), the runtime directory, the
preview resolver and TupacBar's saved key. It lists what it will do and asks first;
`--dry-run` only lists it. The data on the storage volume (sandboxes, images, snapshots and
the state database with the API keys) stays unless you pass `--data`. At the end it lists what
it left in place, with the command that removes each item: the binaries, TupacBar.app, the
`_tupac` account and the power settings that `tupac doctor --fix` changed.

| Setup | Command |
|---|---|
| per user (`tupac up`) | `tupac uninstall` |
| system service (`tupac service install`) | `sudo tupac uninstall`, then `tupac uninstall` as your user |

`tupac uninstall` and `tupac down` find tupacd even when its storage volume is gone: tupacd
records its process ID in the runtime directory, next to its socket.

### Starting over

To start from scratch, on the same volume or on a new one:

```sh
tupac uninstall              # --data also deletes the old sandboxes, images and snapshots
tupac init --storage-root /Volumes/TupacData
tupac doctor --fix
tupac up
tupac guest install          # from a source checkout: tupac guest install --kernel path/to/Image
```

Then pull or build your images again ([images.md](images.md)) and create new API keys, since
the old ones were in the state database.

If the storage volume was erased or replaced, its data is already gone. Its VMs may still run
without their disks: `tupac uninstall` stops them and tupacd. `tupac up` refuses to start while
the volume named in `storage.root` is not mounted, instead of writing to the startup disk.

### Removing TUPAC completely

Run `tupac uninstall --data`, then the commands it lists under "left in place". For a release
install they include:

```sh
sudo rm -f /usr/local/bin/tupac /usr/local/bin/tupacd /usr/local/bin/tupac-vmm
sudo rm -rf /usr/local/libexec/tupac /usr/local/share/tupac
rm -rf /Applications/TupacBar.app
```

Remove TUPAC's CA from the keychain of every other device that trusted it, and the TUPAC
machines from your tailnet.
