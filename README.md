# TUPAC

**The Unified Private Apple Cloud** turns Apple Silicon Macs into a private, programmable
compute cloud. Create isolated **Linux microVMs** and **macOS virtual machines** through one
API, run commands and move files in them, snapshot and fork them, put them to sleep, and reach
their web apps over HTTPS, all on hardware you own.

```sh
tupac sandbox create --image python:3.12 --name agent-1 --allow pypi.org --preview 8000
tupac sandbox exec agent-1 -- python3 -c 'print("hello from a microVM")'
tupac sandbox create --image macos-15-tupac --name ci-mac --memory 4GiB
tupac sandbox exec ci-mac -- sw_vers
```

TUPAC is built for:

- **AI agents**: give every agent its own disposable machine, with egress limited to what it
  needs and an API key that can only touch its own sandboxes.
- **macOS CI and builds**: clean macOS environments from sealed images, two at a time per Mac,
  with instant copy-on-write clones and snapshots.
- **Remote development**: long-lived Linux or macOS dev boxes that sleep when idle and wake on
  the first request, reachable from your laptop or phone over Tailscale.

## Features

- **Two kinds of sandbox, one API.** Linux microVMs from any unmodified `linux/arm64` OCI image,
  booted in seconds by a minimal kernel, and full macOS VMs from Tart-compatible images.
  Both run under Apple's Virtualization.framework.
- **Fast and space-efficient.** Disks, forks and snapshots are APFS copy-on-write clones: they
  take no time and no space until they diverge.
- **Full control without SSH.** Exec (streaming, interactive with a terminal), files,
  background processes and stats go through a guest agent over virtio-vsock, so they work even
  without a network.
- **Sleep and wake.** A sandbox's memory is saved to disk and restored later, so processes
  continue where they were. A sleeping macOS sandbox frees its slot.
- **Network isolation by default.** Every sandbox has its own network stack in user space.
  The default profile reaches the public internet but never your LAN, the Mac or your tailnet.
  Allow and deny rules by CIDR, IP, domain and port apply live, and a kill switch cuts all
  egress instantly.
- **HTTPS previews.** `https://3000-<sandbox>.tupac.internal` reaches a guest port without
  opening any host port, with private, tailnet or public access, WebSockets and
  wake-on-request. Certificates come from a name-constrained internal CA, Let's Encrypt or
  Tailscale.
- **Capacity you can trust.** Admission control for memory, CPU and disk, Apple's limit of two
  concurrent macOS VMs per Mac, queueing with priorities, and precise, typed errors.
- **Built to run unattended.** A headless LaunchDaemon, crash recovery that re-adopts running
  VMs, hourly database backups, `tupac doctor` for host readiness, Prometheus metrics and a
  replayable event stream.
- **Secure access.** API keys with scopes and label selectors, Tailscale identities, a Unix
  socket for local administration, and no listener on public interfaces.
- **Clients for everyone.** The `tupac` CLI, a REST/WebSocket/SSE API described in OpenAPI 3.1,
  a Go SDK, a web dashboard and TupacBar for the macOS menu bar.
- **Scales with Macs.** Join more Macs with a one-time token. The controller places sandboxes
  across them and forwards every request over mutual TLS.

## How it works

```
  tupac CLI · Go SDK · dashboard · TupacBar
                 │  REST / WebSocket / SSE  (Unix socket · loopback · Tailscale)
  ┌──────────────▼───────────────────────────────────────────────┐
  │ tupacd: API · auth · scheduler · netstack · previews · SQLite │
  └──────┬───────────────────────────────┬───────────────────────┘
         │ one process per VM             │ copy-on-write disks
  ┌──────▼───────┐                ┌───────▼────────┐
  │  tupac-vmm   │  Swift,        │ APFS storage   │
  │  (VZ)        │  Virtualization└────────────────┘
  └──────┬───────┘  .framework
         │ vsock
  ┌──────▼───────┐
  │ tupac-agent  │  Linux or macOS guest
  └──────────────┘
```

A Go daemon, `tupacd`, serves the API, schedules sandboxes, enforces network policy and keeps
state in SQLite. Each VM runs in its own small Swift process, `tupac-vmm`, so a VM crash never
affects the daemon or other VMs, and the daemon can restart without stopping any VM. Inside
each guest, `tupac-agent` serves exec and files over vsock.

Read the [architecture overview](docs/architecture.md), explore the interactive
[architecture playground](docs/playground/index.html), or dive into the full design in
[RFC 0001](docs/rfc/0001-architecture.md).

## Requirements

- A Mac with Apple Silicon (M1 or later), macOS 15 Sequoia or later, 16 GB of memory or more.
- An APFS volume for images and sandboxes, ideally on an external SSD.
- To build from source only: Xcode Command Line Tools (Swift 5.10+) and Go 1.27+.

## Quick start

Install the [latest release](https://github.com/swissmarley/tupac/releases/latest):

```sh
curl -fLO https://github.com/swissmarley/tupac/releases/latest/download/tupac-darwin-arm64.tar.gz
tar xzf tupac-darwin-arm64.tar.gz && (cd tupac-darwin-arm64 && sudo ./install.sh)

tupac init --storage-root /Volumes/TupacData
tupac doctor --fix
tupac up

tupac guest install                               # the Linux guest kernel shipped with the release
tupac sandbox create --image ubuntu:24.04 --name dev
tupac sandbox ssh dev
```

The [getting started guide](docs/getting-started.md) walks through every step, including
building from source and your first macOS sandbox. To run TUPAC 24/7 as a system service, see
[operations](docs/operations.md#running-247-as-a-system-service).

## Documentation

| | |
|---|---|
| [Getting started](docs/getting-started.md) | install TUPAC and run your first sandboxes |
| [Sandboxes](docs/sandboxes.md) | lifecycle, exec, files, snapshots, capacity and queueing |
| [Images](docs/images.md) | Linux OCI images, sealed macOS images, guest kernel, toolchain disks |
| [Networking](docs/networking.md) | profiles, egress rules, HTTPS previews, Tailscale |
| [API](docs/api.md) | keys and scopes, REST and WebSocket API, Go SDK, errors |
| [CLI reference](docs/cli.md) | every `tupac` command |
| [Dashboard and TupacBar](docs/dashboard.md) | the web dashboard and the menu bar app |
| [Cluster](docs/cluster.md) | several Macs as one cloud |
| [Operations](docs/operations.md) | 24/7 service, backups, upgrades, monitoring, troubleshooting |
| [Configuration](docs/configuration.md) | every setting of `tupac.toml` |
| [Security model](docs/security.md) | isolation, access control, hardening |

## Current limitations

- At most two macOS VMs run at the same time on each Mac (Apple's license and
  Virtualization.framework limit). Add Macs to run more.
- Linux sandboxes need `linux/arm64` images; x86_64 programs run through Rosetta.
- Releases are signed ad hoc, not with an Apple Developer ID, and are not notarized. macOS
  quarantines them when they are downloaded with a browser; `install.sh` lifts the quarantine.

## Development

The Go code builds and tests on Linux and macOS. Integration tests run the real guest agent
against a fake `tupac-vmm`, and build ext4 file systems that are checked with `e2fsck`.

```sh
make test          # unit and integration tests
make test-race     # the same with the race detector
make test-qemu     # boot the real guest stack in QEMU (needs TUPAC_KERNEL and qemu-system-aarch64)
make lint
```

On a Mac, `make build` also compiles and signs `tupac-vmm`, and `cd swift && swift test` runs
the Swift tests. See [CONTRIBUTING.md](CONTRIBUTING.md) for the project layout and how to
contribute.

## Security

To report a vulnerability, follow [SECURITY.md](SECURITY.md). Please do not open a public
issue.

## License

TUPAC is released under the [MIT License](LICENSE).

TUPAC is an independent project and is not affiliated with or endorsed by Apple Inc. Apple,
Apple Silicon, Mac and macOS are trademarks of Apple Inc. Running macOS in virtual machines is
subject to the macOS software license agreement.
