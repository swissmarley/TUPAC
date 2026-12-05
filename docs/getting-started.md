# Getting started

This guide takes an Apple Silicon Mac from nothing to running Linux and macOS sandboxes. It
takes about 30 minutes, most of it downloading a macOS base image.

The examples use `tupac` as installed in `/usr/local/bin`. If you build from source and do
not install, use `bin/tupac` from the checkout instead: TUPAC finds its companion binaries
(`tupacd`, `tupac-vmm`, the guest agents) next to the `tupac` binary you run.

## Requirements

| | Minimum | Notes |
|---|---|---|
| Mac | Apple Silicon (M1 or later) | Intel Macs cannot run Virtualization.framework guests this way |
| macOS | 15 Sequoia or later | |
| Memory | 16 GB | TUPAC keeps max(3.5 GiB, 20 %) for macOS itself; the rest is for guests |
| Storage | an APFS volume | an external SSD is strongly recommended; a macOS base image needs ~30 GB |
| Build tools | only to build from source: Xcode Command Line Tools (Swift 5.10+), Go 1.27+ | `xcode-select --install`, `brew install go` |
| Linux guests | an arm64 kernel `Image` | shipped with each release; from source, see step 4 |

TUPAC runs on the Mac itself; you can then use it from other devices through its API, the
web dashboard or Tailscale.

## 1. Install

### From a release (recommended)

Each [release](https://github.com/swissmarley/tupac/releases) ships the binaries built and
signed for Apple Silicon, the Linux guest kernel and the TupacBar menu bar app:

```sh
curl -fLO https://github.com/swissmarley/tupac/releases/latest/download/tupac-darwin-arm64.tar.gz
tar xzf tupac-darwin-arm64.tar.gz && (cd tupac-darwin-arm64 && sudo ./install.sh)
tupac version
tupac-vmm probe              # must print "vzSupported": true
```

`install.sh` puts the files in place, and running it again upgrades:

| Installed to | What |
|---|---|
| `/usr/local/bin` | `tupac` (command line client), `tupacd` (the daemon: API, scheduler, networking, storage) and `tupac-vmm` (one process per VM, wraps Virtualization.framework; signed with the `com.apple.security.virtualization` entitlement) |
| `/usr/local/libexec/tupac` | the guest agents: `tupac-agent-linux-arm64` (PID 1 of Linux microVMs) and `tupac-agent-darwin-arm64` (LaunchDaemon in macOS VMs) |
| `/usr/local/share/tupac/guest` | the Linux guest kernel (`Image`), used by `tupac guest install` |
| `/Applications` | TupacBar.app, the menu bar app (see [dashboard](dashboard.md); `NO_BAR=1` skips it) |

The binaries are signed ad hoc, not notarized. A browser download is quarantined by macOS,
which then refuses to run them; `install.sh` lifts the quarantine, and `curl` downloads are not
quarantined. To check the download, fetch `SHA256SUMS` from the same release and run
`grep darwin-arm64 SHA256SUMS | shasum -a 256 -c`.

### From source

```sh
git clone https://github.com/swissmarley/tupac.git
cd tupac
make build                   # bin/tupac, bin/tupacd, bin/tupac-vmm (signed), the agents
bin/tupac-vmm probe          # must print "vzSupported": true
sudo make install            # optional: binaries -> /usr/local/bin, agents -> /usr/local/libexec/tupac
make bar                     # optional: bin/TupacBar.app (see dashboard.md)
```

A source build has no Linux guest kernel: get one in step 4.

## 2. Prepare a storage volume

TUPAC keeps images, sandbox disks and snapshots on one APFS volume, so that it can clone
disks instantly with copy-on-write (`clonefile`). Create one in Disk Utility, for example a
volume named `TupacData` on an external SSD (`/Volumes/TupacData`).

Without an external disk, use a directory on the internal SSD (for example `~/TupacData`).
`tupac doctor` will warn about it, but it works.

## 3. Initialize and start the daemon

```sh
tupac init --storage-root /Volumes/TupacData
tupac doctor            # read the report: ✔ ok, ⚠ warning, ✖ failure
tupac doctor --fix      # applies the safe fixes: power settings, Spotlight, Time Machine exclusion
tupac up                # starts tupacd in the background
tupac status
```

This is the per-user setup:

- The configuration is written to `~/.config/tupac/tupac.toml` ([reference](configuration.md)).
- Data lives in `/Volumes/TupacData/tupac`.
- tupacd runs as your user while you are logged in, with its log in
  `/Volumes/TupacData/tupac/logs/tupacd.log`.

The CLI talks to tupacd over a Unix socket. As the same user you are an administrator, so no
API key is needed on the Mac itself.

To run TUPAC 24/7 as a system service that starts at boot without anyone logged in, see
[operations](operations.md#running-247-as-a-system-service).

## 4. Your first Linux sandbox

Linux microVMs boot a small TUPAC kernel, with the guest agent in an initramfs. A release
ships the kernel, so one command installs both:

```sh
tupac guest install
```

From source, pass a kernel `Image` instead: `tupac guest install --kernel path/to/Image`. Take
it from a release (`tupac-guest-kernel-<linux version>-arm64.tar.gz`), from the latest
successful `guest-artifacts` run in the repository's *Actions* tab, or build it yourself (see
[guest/kernel/README.md](../guest/kernel/README.md)).

Then:

```sh
tupac sandbox create --image alpine:3.20 --name a1
tupac sandbox exec a1 -- uname -a
tupac sandbox ssh a1                      # interactive shell (over vsock, no sshd needed)
tupac sandbox rm a1
```

Any `linux/arm64` OCI image works unmodified (`ubuntu:24.04`, `python:3.12`, `node:22`, …).
It is pulled the first time you use it. The default network profile is `internet-only`: the
sandbox can reach the public internet, but not your LAN, the Mac or your tailnet (see
[networking](networking.md)).

## 5. Your first macOS sandbox

macOS sandboxes start from a Tart-compatible OCI image, which TUPAC *seals* once: it installs
its guest agent and prepares the image for unattended sandboxes.

```sh
tupac image pull ghcr.io/cirruslabs/macos-sequoia-base:latest                     # ~25-30 GB
tupac image seal ghcr.io/cirruslabs/macos-sequoia-base:latest --as macos-15-tupac  # a few minutes
tupac sandbox create --image macos-15-tupac --name mac1 --memory 4GiB
tupac sandbox exec mac1 -- sw_vers
tupac sandbox vnc mac1                    # opens Screen Sharing (login admin/admin on this base image)
```

Keep in mind:

- **Two macOS VMs at a time.** Apple allows two macOS guests per Mac. A third gets
  `HTTP 429 capacity/macos-slots-exhausted`, or waits in the queue with `--queue`. Sleeping
  and stopped macOS sandboxes do not count, so you can keep many and run any two.
- **Memory first.** On a 16 GB Mac, guests share 12.5 GiB, so two 8 GiB macOS VMs do not
  fit. Use `--memory 4GiB` for two at once.
- **First boots are slow.** The first boot of a new sandbox takes a few minutes, more on an
  external hard disk or while another macOS VM boots. The limit is
  `[compute.macos] boot_timeout`, 10 minutes by default.

See [images](images.md) for what `seal` changes and [sandboxes](sandboxes.md) for the full
lifecycle.

## Next steps

- [Sandboxes](sandboxes.md): exec, files, sleep/wake, snapshots, capacity and queueing
- [Networking](networking.md): profiles, egress rules, HTTPS previews, Tailscale
- [API](api.md): API keys, REST/WebSocket API, Go SDK
- [Operations](operations.md): run 24/7, upgrade, back up, troubleshoot
- [Architecture playground](playground/index.html): how it all works, interactively
