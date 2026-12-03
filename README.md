# TUPAC
TUPAC - The Unified Private Apple Cloud

A self-hosted framework that turns an Apple Silicon Mac into a programmable private compute
cloud: API-driven, isolated **Linux microVM** and **macOS** sandboxes (create, exec, files,
snapshot, teardown) built on Apple's `Virtualization.framework`, with zero-trust networking over
Tailscale and HTTPS preview URLs.

> **Status:** Phases 2–5 implemented (engine, drivers, guest agent, REST/WebSocket/SSE API,
> SQLite state, auth, CLI, Go SDK, per-sandbox network isolation, HTTPS previews, internal CA,
> Tailscale, web dashboard, TupacBar menu bar app, multi-node cluster); validation on real Macs
> pending.

## What works today

- `tupac doctor` / `tupac init`: Apple Silicon, macOS version, Virtualization.framework +
  entitlement, APFS clone support, external SSD, Spotlight/Time Machine, `pmset` 24/7 settings,
  FileVault vs unattended reboot, iCloud on the host, Tailscale, listener safety; `--fix` applies
  the safe ones.
- **Linux microVMs** from any `linux/arm64` OCI image (unmodified): TUPAC kernel + initramfs with
  `tupac-agent` as PID 1, ext4 root filesystems built by a pure-Go writer and cloned with APFS
  copy-on-write, exec (incl. PTY), file transfer and shell over **vsock**.
- **macOS VMs** from Tart-compatible OCI images, sealed once with the agent; Apple's
  **2 concurrent macOS VMs** limit enforced on three layers (lease store, local gate,
  Virtualization.framework refusal) with HTTP-429 problems or queueing.
- Sleep/wake (memory saved to disk; sleeping macOS sandboxes free their slot), crash recovery
  and re-adoption of running VMs after the CLI/daemon restarts.
- **`tupacd` API** (OpenAPI 3.1): async lifecycle with `?wait=`, exec (JSON, NDJSON streaming,
  interactive WebSocket with PTY), background processes, files (raw, tar, multipart), APFS
  snapshots (disk + memory, restore, fork), SSE events with replay, API keys with scopes and
  label selectors, Idempotency-Key, kill switch, Prometheus metrics. Go SDK in `pkg/client`.
- **Network isolation** per sandbox: a user-space TCP/IP stack (gVisor netstack) behind every
  guest NIC enforces `isolated` / `internet-only` / `bridge` plus allow/deny rules (CIDR, IP,
  domain, port), filtering DNS, live rule updates and an instant egress kill switch — no root,
  no `pf`, identical for Linux and macOS guests.
- **Preview URLs** `https://3000-sbx-….tupac.internal` routed into the guest's own network (no
  host ports): private (API key, one-time link, tailnet identity), tailnet or public access,
  WebSockets, wake-on-request; TLS from a name-constrained internal CA, Let's Encrypt (DNS-01)
  or Tailscale. Port-forward and VNC over WebSocket, guest port discovery.
- **Tailscale**: embedded `tsnet` node or the host app; API, previews and preview DNS on the
  tailnet, WhoIs identities mapped to scopes.
- **Web dashboard** (`tupac dashboard`) and **TupacBar** menu bar app: live telemetry, macOS
  slots, sandboxes and quick actions, previews, egress rules, exec, logs, kill switch.
- **Multi-node**: more Macs join with a one-time token (`tupac node join`); the controller places
  sandboxes across nodes (2 macOS VMs per Mac), forwards every request over mutual TLS, and
  handles drain and node loss.

## Quick start (on the Mac)

```sh
make build
tupac init --storage-root /Volumes/TupacData && tupac doctor --fix
tupac guest install --kernel <Image>                # see guest/kernel/README.md
tupac up                                            # or: sudo tupac service install
tupac sandbox create --image ubuntu:24.04 --name dev --preview 8000
tupac sandbox ssh dev
tupac ca install && tupac sandbox preview open dev 8000
```

Full walkthrough and validation spikes: [`docs/guides/phase2-mac.md`](docs/guides/phase2-mac.md).

## Development (Linux or macOS)

```sh
make test          # unit + integration (fake tupac-vmm running the real agent, ext4 + e2fsck)
make test-qemu     # boots the real guest stack in QEMU (needs TUPAC_KERNEL, qemu-system-aarch64)
make lint
```

## Documents

- Architecture & repository blueprint: [`docs/rfc/0001-architecture.md`](docs/rfc/0001-architecture.md)
- Phase 2 on a real Mac: [`docs/guides/phase2-mac.md`](docs/guides/phase2-mac.md)
- API guide (auth, curl, WebSocket, SDK): [`docs/guides/api.md`](docs/guides/api.md)
- Networking, previews, Tailscale (+ Phase 4 checks on the Mac): [`docs/guides/networking.md`](docs/guides/networking.md)
- Cluster, dashboard, TupacBar (+ Phase 5 checks): [`docs/guides/cluster.md`](docs/guides/cluster.md)
- Guest kernel: [`guest/kernel/README.md`](guest/kernel/README.md)
