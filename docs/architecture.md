# Architecture

A short tour of how TUPAC is built. For an interactive version with simulators of the
scheduler, the egress policy and the lifecycle, open the
[architecture playground](playground/index.html). The full design, with every decision and
its alternatives, is [RFC 0001](rfc/0001-architecture.md).

## Components

```
 clients: tupac CLI · Go SDK · web dashboard · TupacBar · curl
        │  REST / WebSocket / SSE  (Unix socket, loopback, tailnet)
┌───────▼──────────────────────────────── tupacd (Go) ───────────────────────────────┐
│ API + auth   scheduler + admission   engine (lifecycle)   recovery   events        │
│ netstack (one per sandbox)   preview proxy + CA + DNS   tsnet   cluster   SQLite   │
└───────┬───────────────────────────────┬───────────────────────────────┬────────────┘
        │ spawns, then detaches         │ Ethernet frames               │ files
┌───────▼────────┐                      │                       ┌───────▼────────────┐
│ tupac-vmm      │ one per VM (Swift)  ◄┘                       │ storage volume     │
│ Virtualization │                                              │ APFS clones        │
│ .framework     │                                              └────────────────────┘
└───────┬────────┘
        │ vsock (gRPC)
┌───────▼────────┐
│ guest          │ tupac-agent: exec, files, processes, stats
│ Linux / macOS  │
└────────────────┘
```

| Component | Language | Role |
|---|---|---|
| `tupacd` | Go | the daemon: API, authentication, scheduling, lifecycle, networking, previews, storage, events, cluster |
| `tupac` | Go | the CLI, a thin client of the API |
| `tupac-vmm` | Swift | one process per VM: configures and runs it with Virtualization.framework, relays its network frames, bridges vsock to a host socket |
| `tupac-agent` | Go | inside every guest: PID 1 on Linux, a LaunchDaemon on macOS; serves exec, files, processes and stats over vsock |
| TupacBar | Swift | the menu bar app |
| Dashboard | HTML/JS | served by tupacd at `/ui/` |

## Design principles

- **One process per VM.** A VM crash takes down nothing else, and tupacd can restart or be
  upgraded while VMs keep running: it re-adopts them when it comes back.
- **Control over vsock.** The host drives each guest through its agent over virtio-vsock, so
  exec and files work even in sandboxes without any network, with no SSH keys and no sshd.
- **Networking in user space.** Every guest NIC is connected to a gVisor network stack inside
  tupacd. Policy is enforced per sandbox without root or `pf`, identically for Linux and macOS,
  and inbound traffic never needs a host port.
- **Copy-on-write storage.** Disks are APFS clones (`clonefile`): a new sandbox or a snapshot
  costs no time and no space until it diverges.
- **Unmodified Linux images.** A small TUPAC kernel boots with the agent as PID 1, which then
  switches into the image's file system. Any `linux/arm64` OCI image works as is.
- **Reconciliation.** The database holds the desired state; recovery compares it with the VMs
  that actually run, at start and every two minutes. Crash recovery is the normal path, not a
  special case.
- **Enforced capacity.** Admission checks memory, CPU, disk and Apple's two-macOS-VM limit
  before anything starts, and answers with precise, typed errors or a queue.

## What happens on `sandbox create`

1. The API authenticates the caller and checks its scopes; in a cluster, the controller picks
   a node and forwards the request.
2. The engine validates the spec and **admits** it: memory budget, vCPUs, free disk and, for
   macOS, a slot lease.
3. The driver **clones** the image's disk into the sandbox's directory.
4. tupacd creates the sandbox's **network stack**, with its egress policy, and the socket the
   VM's network frames will flow through.
5. The driver writes a VM spec and **spawns `tupac-vmm`**, which detaches and boots the VM.
6. tupacd waits for the **agent** to answer over vsock and configures it: hostname,
   environment, default working directory and user.
7. The sandbox is `running`; events go out to every subscriber.

Exec, files and processes then go API → vsock → agent; preview requests go proxy → the
sandbox's network stack → the guest port.

## Where to read the code

| Path | What |
|---|---|
| `cmd/` | entry points: `tupac`, `tupacd`, `tupac-agent` |
| `internal/engine` | sandbox lifecycle, snapshots, recovery, previews |
| `internal/scheduler` | admission, macOS slot leases, queue |
| `internal/driver/vz` | the Virtualization.framework driver |
| `internal/vmm` | the VM spec and process contract with `tupac-vmm` |
| `internal/netstack` | per-sandbox network stacks and egress policy |
| `internal/proxy`, `internal/pki` | preview proxy, DNS, internal CA, ACME |
| `internal/api`, `internal/auth` | HTTP API and authentication |
| `internal/state` | SQLite store and migrations |
| `internal/image`, `internal/ext4`, `internal/storage` | images, the ext4 writer, the storage layout and APFS clones |
| `internal/agent`, `internal/agentclient` | the guest agent and its host-side client |
| `internal/cluster` | join, sessions and placement for multiple Macs |
| `internal/doctor`, `internal/initsetup` | host checks and setup |
| `swift/` | `tupac-vmm` and TupacBar |
| `api/openapi`, `api/proto` | the public API contract and internal protocols |
| `guest/kernel` | the Linux guest kernel configuration and build |
