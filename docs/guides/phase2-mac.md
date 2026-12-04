# Phase 2 on a real Mac — build, set up, validate

This guide takes a Mac mini M1 (macOS 15+) from a fresh clone to running Linux and macOS
sandboxes with the Phase 2 engine, and runs the validation spikes from RFC 0001 §17.
Since Phase 3 the `tupac` CLI talks to the `tupacd` daemon: run `tupac up` after `tupac init`
(see [api.md](api.md)). VMs run in detached `tupac-vmm` processes and survive daemon restarts.

## 1. Build

Requirements: Xcode command line tools (Swift 5.10+), Go 1.24+.

```sh
make build            # bin/tupac, bin/tupac-vmm (signed), bin/tupac-agent-{linux,darwin}-arm64
bin/tupac-vmm probe   # must print "vzSupported": true
sudo make install     # optional: /usr/local/bin + /usr/local/libexec/tupac
```

`make sign` ad-hoc signs `tupac-vmm` with `com.apple.security.virtualization`, which is all
Virtualization.framework needs for NAT networking (no Apple-granted entitlement required).

> The Swift sources were written without a Mac at hand; if `swift build` reports an API
> mismatch, please paste the error — fixes are expected to be small.

## 2. Initialize

```sh
# External SSD (recommended on 250 GB): format it APFS first, e.g. "TupacData".
tupac init --storage-root /Volumes/TupacData
tupac doctor           # read the report
tupac doctor --fix     # pmset (no sleep, auto-restart), Spotlight off, Time Machine exclusion
tupac up               # start the daemon for this session (or: sudo tupac service install)
```

Without an external disk, use a directory on the internal SSD, e.g.
`tupac init --storage-root ~/TupacData` (doctor will warn about internal storage).

## 3. Linux microVMs

Get a kernel (see `guest/kernel/README.md`; the `guest-artifacts` CI workflow publishes one),
then:

```sh
tupac guest install --kernel ~/Downloads/Image          # agent defaults to bin/tupac-agent-linux-arm64
tupac image pull alpine:3.20
tupac sandbox create --image alpine:3.20 --name a1 --network bridge
tupac sandbox exec a1 -- uname -a
tupac sandbox ssh a1                                     # interactive shell over vsock
tupac sandbox cp ./script.sh a1:/root/script.sh
tupac status
tupac sandbox sleep a1 && tupac sandbox start a1          # save/restore memory
tupac sandbox rm a1
```

A saved state restores only into a VM with the machine identifier it was saved with, so each
sandbox keeps its identifier in `machine-id.bin` in its directory. If a saved state cannot be
restored (for example one saved by an older TUPAC, or after a macOS update), `start` boots the
sandbox from its disk instead and logs a warning: the processes that were running are gone, the
files are not.

Network profiles: `internet-only` (default: public internet only, never your LAN or the Mac),
`bridge` (everything the Mac can reach; trusted workloads) and `isolated` (none). They are
enforced by TUPAC's netstack; with `network.mode = "nat"` only `bridge` and `isolated` are
available (see [networking](networking.md)).

## 4. macOS VMs

```sh
tupac image pull ghcr.io/cirruslabs/macos-sequoia-base:latest    # ~25-30 GB on disk
tupac image seal ghcr.io/cirruslabs/macos-sequoia-base:latest --as macos-15-tupac
tupac sandbox create --image macos-15-tupac --name mac1 --network isolated
tupac sandbox exec mac1 -- sw_vers
```

`image seal` boots the image once on its own sandbox network (the TUPAC netstack gives it an
address by DHCP; with `network.mode = "nat"` it uses Apple's NAT instead), logs in via SSH
(`admin`/`admin` for these base images, override with `--ssh-user/--ssh-password`), installs
`tupac-agent` as a LaunchDaemon on vsock port 1024, turns off what must not act inside
sandboxes (Tart's guest agent, which TUPAC's agent replaces, and automatic macOS updates,
which would retry and restart the guest at every boot without internet; the launchd files are
kept in `/Library/TUPAC/disabled`), turns Screen Sharing on for `tupac sandbox vnc`, shuts
macOS down cleanly, boots the sealed disk a second
time to prove the agent starts on its own and that macOS then stays up for two minutes (if
not, the error includes who restarted the guest according to launchd, the agent log and
`launchctl` state, collected over SSH) and registers a new image. macOS boots are
bounded by `[compute.macos] boot_timeout` (default 10 minutes; first boots of a clone and
external hard disks are slow). Sealed sandboxes need neither SSH nor networking. When a macOS
sandbox fails its first boot, its error (`tupac sandbox get`) lists the other macOS VMs running
at the time and what the guest's own logs say (launchd restarts and shutdowns, the agent log,
crash and shutdown reports), read from its disk attached read-only on the host. Disks of
sandboxes that already ran, or were made from a snapshot, are never attached on the host.
The macOS SLA governs how you may use those images; review it for your use case.

Try the 2-slot rule. Memory is checked before slots: guests get the host's RAM minus a reserve
of max(`[resources] memory_reserve`, 20% of RAM), 12.5 GiB on a 16 GB Mac. Two 8 GiB macOS
sandboxes do not fit there (the second gets HTTP 429 `capacity/memory-exhausted`), so on
16 GB use 4 GiB each:

```sh
tupac sandbox sleep mac1                                                       # frees its slot and memory
tupac sandbox create --image macos-15-tupac --memory 4GiB --name mac2          # 1st slot
tupac sandbox create --image macos-15-tupac --memory 4GiB --name mac3          # 2nd slot
tupac sandbox create --image macos-15-tupac --memory 4GiB                      # HTTP 429 macos-slots-exhausted
tupac sandbox create --image macos-15-tupac --memory 4GiB --name mac4 --queue  # queued until a slot frees
tupac sandbox sleep mac2                                                       # frees a slot -> mac4 starts
```

Shells and commands can run as a guest account: `tupac sandbox ssh mac1 -u admin`.

## 5. Crash recovery

```sh
tupac sandbox create --image alpine:3.20 --name r1
pkill -9 -f "tupac-vmm run --spec .*$(tupac sandbox get r1 | jq -r .id)"
tupac status            # within 2 min r1 -> error (vmm_lost); `tupac sandbox start r1` boots it again
tupac down && tupac up  # running VMs are re-adopted by the restarted daemon
```

## 6. Validation spikes

```sh
MACOS_IMG=macos-15-tupac scripts/spikes/run-all.sh alpine:3.20
```

Please share the summary block. It measures Linux boot latency (S3), verifies save/restore
preserves memory (S2), re-adoption (S1 in CLI form), NAT connectivity, and the third-macOS-VM
refusal (S7). S1 in its daemon form (LaunchDaemon under `_tupac`, headless, after reboot) is
validated with the Phase 3 daemon.
