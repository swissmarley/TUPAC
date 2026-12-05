# RFC 0001 — TUPAC Architecture & Repository Blueprint

| | |
|---|---|
| **Status** | r8 — implemented (engine, drivers, agent, API, SQLite, CLI, netstack, previews, PKI, Tailscale, dashboard, TupacBar, cluster, shared directories and Rosetta in guests, restart policies, warm pools, image cache policy) and released as signed binaries on GitHub; core engine validated on a Mac mini M1 (Linux and macOS sandboxes, the two-macOS-VM limit, sleep and wake). User documentation: [`docs/`](../README.md) |
| **Scope** | Whole system: compute, control plane, networking, storage, host ops, clustering |
| **Targets** | macOS 15+ on Apple Silicon (`arm64`); feature-detected extras on macOS 26+ |
| **Supersedes** | — |

---

## 0. Summary

TUPAC turns an Apple Silicon Mac into a programmable private compute cloud with a
Daytona-style sandbox API. A single Go daemon (`tupacd`) exposes a REST/WebSocket API,
persists state in SQLite, schedules work onto **compute drivers**, enforces per-sandbox
network policy in a **user-space network stack**, and routes HTTPS preview traffic into
sandboxes. Every VM runs in its own small Swift process (`tupac-vmm`) that wraps
`Virtualization.framework`, so a VM crash never takes down the daemon or other VMs, and a
daemon restart never kills running VMs. A Go guest agent (`tupac-agent`) inside each
sandbox serves exec/files/stats over **virtio-vsock**, so control works even with zero
guest networking.

Two sandbox classes share one API:

| Class | Engine | Concurrency | Boot target | Primary use |
|---|---|---|---|---|
| **Linux microVM** | VZ Linux direct-boot (`VZLinuxBootLoader`), minimal kernel, agent-as-init | bounded only by host CPU/RAM | < 1 s warm-pool, < 2 s cold | untrusted code, AI agents, builds |
| **macOS VM** | VZ macOS guest (`VZMacOSBootLoader`), APFS CoW clones | **hard max 2 per host** | ~20–40 s cold, seconds from saved state | Xcode/CI, macOS-only tooling, computer-use |

The controller/worker split exists from day one behind a Go interface: in single-node mode
it is an in-process call; in cluster mode it is gRPC over mTLS on the tailnet.

### Confirmed parameters

| Parameter | Decision |
|---|---|
| Preferred stack | **Confirmed:** Go (daemon, CLI, agent, proxy, netstack) + Swift (VMM process, menu bar app) + SQLite |
| Primary workload focus | **All three, equal weight:** AI coding / computer-use agents, macOS CI builds, remote dev environments |
| Reference host | **Mac mini M1, 16 GB unified memory, 250 GB internal SSD** — the small end of Apple Silicon; see §2.1 for the resource budget this implies |
| Preview TLS default | **`internal-ca`** (`*.tupac.internal`, split DNS over Tailscale) |
| macOS base images | **Tart-compatible OCI import first**, IPSW builds later; Xcode shipped as a separate *toolchain disk* (§7.4) |

The reference host influences defaults (memory reserve, warm-pool sizes, storage quotas,
blob retention), not the architecture: the same code scales up to larger Macs by config.

### Non-goals (v1)

- Running x86 guests via emulation (Rosetta-for-Linux user-space translation **is** supported as an opt-in).
- Multi-tenant hosting for third parties (see §12.4 on the macOS SLA).
- GPU passthrough (Virtualization.framework exposes paravirtual graphics only).
- Being a general container runtime; Docker-in-sandbox is possible but not a product surface.

---

## 1. Key decisions

| # | Decision | Rationale | Rejected alternatives |
|---|---|---|---|
| D1 | **Go** for `tupacd`, `tupac` CLI, `tupac-agent` | Best ecosystem for HTTP/gRPC/WS, OCI (`go-containerregistry`), user-space TCP/IP (gVisor `netstack`), Tailscale (`tsnet`), ACME (`certmagic`); trivial static cross-compile of the guest agent for `linux/arm64` + `darwin/arm64` | Pure Swift (weak OCI/netstack/tsnet libraries); Rust (fine, but slower iteration and no `tsnet`) |
| D2 | **Swift** for `tupac-vmm` (one process per VM) and the menu bar app | First-class access to new VZ APIs the day Apple ships them; SwiftUI `MenuBarExtra`; Apple's own patterns | Go cgo bindings (`Code-Hex/vz`): workable, but lag new APIs and put VZ objects inside the daemon's address space |
| D3 | **One `tupac-vmm` process per VM**, detached from `tupacd` | Crash isolation; daemon upgrades/restarts do not kill VMs; clean adoption on restart (§9.5). VZ already runs the guest in an XPC helper bound to its client process — the VMM process *is* the VM's lifetime anchor | VMs hosted inside the daemon (one crash kills all, restart kills all) |
| D4 | **vsock guest agent** (gRPC over virtio-vsock, bridged to a host Unix socket by `tupac-vmm`) | Exec/files work in `isolated` sandboxes; no SSH keys, no guest IP discovery, no sshd dependency | SSH-based exec (requires networking + key mgmt); serial console (no multiplexing) |
| D5 | **User-space network stack per sandbox** (gVisor netstack in `tupacd`, guest NIC = `VZFileHandleNetworkDeviceAttachment`) | Per-sandbox egress policy without root/pf, works identically for macOS and Linux guests, inbound preview traffic never binds a host port, isolation-by-construction (each sandbox is its own L2 island) | vmnet NAT + `pf` anchors (root, shared subnet, brittle per-IP rules); `VZBridgedNetworkDeviceAttachment` (needs Apple-restricted `com.apple.vm.networking` entitlement) |
| D6 | **APFS `clonefile(2)`** for disk CoW (raw sparse images; ASIF on macOS 26 after spike) | O(1) provisioning and snapshotting, block-level sharing, no qcow2 layer needed | qcow2/overlay chains (VZ does not support them) |
| D7 | **SQLite (WAL) via `modernc.org/sqlite`**, desired-state/observed-state reconciliation | Zero-ops, crash-safe, single file on the storage root; reconciliation makes crash recovery the normal path, not a special case | Postgres/etcd (overkill for one host; can be revisited for HA controllers) |
| D8 | **Native Go reverse proxy** (`net/http/httputil` + `certmagic`) inside `tupacd` | No extra daemon; proxy dials guests *through the netstack*, so no host ports and no Caddy config sync | Caddy sidecar (another process + admin API sync); nginx |
| D9 | **Tailscale via embedded `tsnet` (default) or host `tailscaled` (opt-in)** | `tsnet` gives TUPAC its own tailnet identity (`tupac.<tailnet>.ts.net`, `tag:tupac` ACLs, `WhoIs` identity auth) independent of how the host's Tailscale app is installed | Port forwarding / public exposure (explicitly out of scope) |
| D10 | **Linux guest = unmodified OCI image + TUPAC initramfs** (agent runs as PID 1, `switch_root`s into the image's ext4 rootfs) | Any `linux/arm64` OCI image works without baking an agent in; no systemd → fast boot | Requiring custom images with an agent preinstalled |
| D11 | **Default Linux driver is TUPAC's own `vz-linux` on both macOS 15 and 26**; `apple-container` is an optional driver on macOS 26+ | Keeps network-policy guarantees uniform (apple/container uses vmnet, outside our netstack); still lets users opt into Apple's runtime. Reuse Apache-2.0 pieces of `apple/containerization` (EXT4 writer, kernel config) where a spike proves it worthwhile | Hard dependency on macOS 26 |
| D12 | **Errors as RFC 9457 `application/problem+json`**; API spec-first in **OpenAPI 3.1**; internal protocols in **protobuf** (`buf`) | Machine-readable error types (`capacity/macos-slots-exhausted`), generated SDKs, stable contracts between processes | Ad-hoc JSON errors |

---

## 2. Platform constraints that shape the design

| Constraint | Consequence in TUPAC |
|---|---|
| macOS SLA + VZ kernel enforcement: **max 2 concurrent macOS guests per host**, counted across *all* processes (Tart, UTM, …), not just ours | Three-layer enforcement (§6): controller accounting → worker hard semaphore → VZ start error treated as authoritative; `doctor` detects foreign macOS VMs |
| Each VZ guest runs in a `com.apple.Virtualization.VirtualMachine` XPC process tied to the client process | `tupac-vmm` lifetime == VM lifetime; per-VM host CPU accounting must map XPC pids (best-effort), guest-side stats come from the agent |
| Bridged networking requires the restricted `com.apple.vm.networking` entitlement | `bridge` profile = full-trust NAT (netstack or `VZNATNetworkDeviceAttachment`); true L2 bridging only for self-built binaries carrying an Apple-granted entitlement |
| `com.apple.security.virtualization` entitlement required | `tupac-vmm` is signed with it (ad hoc, in source builds and in releases; Developer ID signing and notarization are future work); `doctor` verifies the signature |
| `clonefile` works only within one APFS volume | Images, sandboxes, snapshots and volumes all live under one storage root; `doctor` checks `VOL_CAP_INT_CLONE` with a real probe clone |
| Unix socket `sun_path` limit is 104 bytes on macOS | Runtime sockets live under a short fixed dir (`/var/tupac/run/<id>/`), never under the (long) storage path |
| Nested virtualization: macOS-in-macOS-VM impossible; GitHub-hosted macOS runners are VMs | CI runs a `fake` driver; real-VM e2e tests run on a self-hosted Apple Silicon runner (§13) |
| Tailscale MagicDNS has no wildcard subdomains and `tailscale cert` issues only the exact node name | Preview routing offers three TLS/DNS modes (§8.5) |
| FileVault on Apple Silicon blocks unattended boot after power loss | `doctor` flags FileVault + `autorestart` as an availability conflict; operator decides |
| DNS hostnames forbid `_` | Resource IDs are DNS-label-safe: `sbx-k7f3x9m2q4` (Crockford base32, lowercase) |

### 2.1 Reference host profile: Mac mini M1 / 16 GB / 250 GB

The M1 is fully supported (macOS guests, Linux guests, Rosetta for Linux, `saveMachineStateTo`
on macOS 14+ hosts, macOS 26 compatible). It does **not** support nested virtualization
(M3+ only), so no KVM inside Linux sandboxes. The binding constraints are memory and disk.

**CPU** — 8 cores (4 performance + 4 efficiency). Default vCPU overcommit 2.0 → 16 vCPU
budget; macOS VMs default to 4 vCPU, Linux microVMs to 1–2.

**Memory budget** (default `memory_reserve = max(3.5 GiB, 20 %)` → ~3.5 GiB for macOS host +
`tupacd`; ~12.5 GiB schedulable):

| Mix (examples, all valid on this host) | macOS VMs | Linux microVMs | Total guests |
|---|---|---|---|
| **CI-heavy:** one Xcode build VM | 1 × 8 GiB | 4 × 1 GiB | 12 GiB |
| **Computer-use:** two light macOS desktops | 2 × 4 GiB | 4 × 1 GiB | 12 GiB |
| **Agents / dev envs:** Linux only | — | 6 × 2 GiB, or 12 × 1 GiB | 12 GiB |

Consequences:
- The 2-slot rule is still enforced, but on 16 GB memory admission will often be the tighter
  limit (two Xcode-sized VMs do not fit). The scheduler reports which limit was hit
  (`capacity/memory-exhausted` vs `capacity/macos-slots-exhausted`).
- Memory overcommit stays at 1.0 by default; the balloon device is enabled so idle guests can
  be squeezed. On `warning` memory pressure, auto-sleep kicks in for the idlest sandbox
  (sleeping macOS VMs release both their slot and their RAM); on `critical`, admissions stop.
- Linux warm pools are opt-in (`compute.linux.warm_pool`, none by default). Sleeping members
  hold no RAM, only disk.

**Disk budget** — after macOS itself, roughly 150–180 GB are realistically usable internally.
Order-of-magnitude sizes on disk: macOS base image ~25–30 GB, an Xcode install ~40–60 GB,
Linux rootfs images 0.1–2 GB, CoW clones grow only with writes.

Consequences:
- **External Thunderbolt/USB4 NVMe is strongly recommended** as the storage root — for capacity
  and to spare the internal SSD's write endurance (CI builds and swap under memory pressure
  both write heavily). `doctor` warns when the storage root is internal.
- **Internal-only mode** is supported with conservative defaults: `images.keep_blobs = false`
  (compressed OCI blobs are deleted after unpacking, avoiding a ~2× footprint),
  `images.max_cache_size = 80GiB`, `storage.min_free = 25GiB`, at most one cached macOS
  base + one toolchain disk, snapshot retention 3 per sandbox.
- Xcode is a separate toolchain disk shared via `clonefile` (§7.4), so N macOS versions ×
  M Xcode versions do not cost N×M full images.

**Self-hosted e2e runner** — on this host the GitHub runner competes with real workloads;
e2e jobs reserve resources through TUPAC itself (they create sandboxes via the API like any
client) and run serialized with a concurrency group.

---

## 3. Component architecture

```mermaid
flowchart LR
  subgraph Clients
    CLI["tupac CLI"]
    BAR["TupacBar menu bar app"]
    WEB["Web dashboard"]
    SDK["SDKs / MCP server / curl"]
  end

  subgraph Node["Apple Silicon Mac"]
    subgraph D["tupacd (Go)"]
      API["API gateway: REST + WS + SSE, authn/z"]
      CTRL["Controller: store, scheduler, reconcilers"]
      PRX["Preview proxy + TLS + DNS"]
      WRK["Worker: runtime manager, storage, images"]
      NET["Netstack + egress policy engine"]
    end
    DB[("SQLite WAL")]
    STORE[("Storage root: APFS volume")]
    VMM1["tupac-vmm (Swift) sbx-a"]
    VMM2["tupac-vmm (Swift) sbx-b"]
    G1["Guest A: tupac-agent"]
    G2["Guest B: tupac-agent"]
  end

  TS(("Tailnet"))

  CLI & BAR & WEB & SDK -->|"HTTPS / unix socket"| API
  TS --- API
  TS --- PRX
  API --> CTRL
  CTRL --> DB
  CTRL -->|"WorkerAPI: in-proc or gRPC mTLS"| WRK
  WRK --> STORE
  WRK -->|"spawn + JSON-RPC control socket"| VMM1 & VMM2
  VMM1 -->|"virtio-vsock bridge"| G1
  VMM2 -->|"virtio-vsock bridge"| G2
  VMM1 <-->|"ethernet frames, unixgram"| NET
  VMM2 <-->|"ethernet frames, unixgram"| NET
  PRX -->|"dial guest:port inside netstack"| NET
  NET -->|"policy-checked host dial"| INET(("Internet"))
```

### 3.1 Processes

| Process | Language | Runs as | Responsibility |
|---|---|---|---|
| `tupacd --role=all` (default) / `controller` / `worker` | Go | LaunchDaemon, service account `_tupac` | API, auth, state, scheduling, reconciliation, proxy, DNS, netstack, storage, images, telemetry |
| `tupac-vmm` (×N) | Swift | child of worker, `setsid`-detached | One VM: build `VZVirtualMachineConfiguration` from a JSON spec, start/stop/pause/save/restore, vsock→Unix-socket bridge, network frame relay, serial console → log file, JSON-RPC control socket |
| `tupac-agent` | Go (static) | PID 1 in Linux guests; LaunchDaemon in macOS guests | Exec (PTY/non-PTY), file ops, port discovery, stats, FS resize, graceful shutdown |
| `tupac` | Go | user | CLI; talks HTTP(S) to any controller or the local Unix socket |
| TupacBar | Swift/SwiftUI | logged-in user | Menu bar telemetry, sandbox list, quick actions, kill switch |

### 3.2 Logical subsystems inside `tupacd`

- **api** — routing, OpenAPI-generated types, problem+json, idempotency keys, WS/SSE fan-out.
- **auth** — API keys, scopes, label-selector restrictions, Tailscale identity mapping, local-socket peer-credential auth.
- **state** — SQLite repositories, migrations, operation journal.
- **controller** — reconcilers: placement, queue dispatcher, TTL reaper, auto-sleep, snapshot GC, orphan GC.
- **scheduler** — node selection, admission control (CPU/memory/disk), **macOS slot pools**, FIFO queue.
- **worker** — runtime manager (spawn/adopt/kill VMMs), driver registry, per-node reconcile loop.
- **driver/** — `vz-linux`, `vz-macos`, `apple-container` (opt-in, macOS 26+), `fake` (tests).
- **storage** — layout, `clonefile`, sparse resize, quotas, trash/GC.
- **image** — OCI pull/cache, Linux ext4 rootfs build, Tart-compatible macOS image import, IPSW install.
- **netstack** — per-sandbox gVisor stack, DHCP/static IP, DNS forwarder, policy engine, port dialer.
- **proxy** — host-based preview routing, internal CA / ACME / Tailscale certs, VNC-over-WS.
- **cluster** — node join, controller CA, mTLS gRPC, `WorkerAPI` in-proc + remote implementations.
- **doctor** — host checks + fixers. **telemetry** — host + per-sandbox metrics. **events** — bus + audit log.

---

## 4. Security boundaries

```mermaid
flowchart TB
  subgraph Z0["Zone 0 - Host trusted"]
    TD["tupacd"]
    VMM["tupac-vmm"]
    FS[("storage root")]
  end
  subgraph Z1["Zone 1 - Guest untrusted"]
    AG["tupac-agent + user code"]
  end
  subgraph Z2["Zone 2 - Authenticated clients"]
    C["CLI / SDK / UI with API key or tailnet identity"]
  end
  subgraph Z3["Zone 3 - Untrusted networks"]
    LAN["Home LAN, RFC1918"]
    WAN["Internet"]
  end
  C -->|"TLS + bearer / WhoIs"| TD
  TD -->|"vsock only, host-initiated"| AG
  AG -->|"frames, policy-filtered"| TD
  TD -.->|"blocked for internet-only"| LAN
  TD -->|"allowed per profile"| WAN
```

Principles:

1. **Guests are hostile.** Everything from the agent (exec output, file listings, port lists,
   stats) is size-limited and schema-validated on the host. The host only *connects to* the
   guest's vsock port; no host-side vsock listener is exposed to guests. Guests have no
   route to the TUPAC API (the API is not reachable from inside the netstack; host addresses,
   loopback and the tailnet range are denied in every profile except `bridge`).
2. **Minimal device surface.** By default a sandbox gets: virtio-blk (root + tools), virtio-net
   (unless `isolated` *and* no previews), virtio-vsock, virtio-console, entropy, balloon.
   virtio-fs shares, Rosetta, clipboard/graphics (macOS needs graphics for Screen Sharing)
   are explicit opt-ins.
3. **Host path mounts are allowlisted** (`storage.allowed_mount_roots`); default is named
   volumes only. Mount sources are resolved with `O_NOFOLLOW` checks to block symlink escape.
4. **Never bind `0.0.0.0` by default.** Listeners: Unix socket (`/var/tupac/run/tupacd.sock`,
   peer-credential checked), `127.0.0.1:7443`, and the tailnet (`tsnet` node or host
   `tailscale0` address). `--listen-unsafe-all` exists, requires TLS, and `doctor` flags it.
5. **Least-privilege keys.** Scopes + optional label selector (`owner=agent-7`) so an AI agent's
   key can only touch its own sandboxes. Keys cannot mint keys with wider scopes.
6. **Secrets never persisted in plaintext logs.** `env` passed to exec is redacted in logs/audit;
   sandbox-level secrets are stored encrypted at rest (key in the System keychain).
7. **Preview CA is name-constrained** to the configured base domain (X.509 Name Constraints),
   so a leaked TUPAC root cannot mint certificates for any other domain.
8. **Kill switch** (§9.7) first flips a global netstack deny (instant egress cut), then stops VMs.

---

## 5. Data flows

### 5.1 Create a Linux sandbox

```mermaid
sequenceDiagram
  autonumber
  participant C as Client
  participant A as API
  participant S as Scheduler
  participant W as Worker
  participant V as tupac-vmm
  participant G as tupac-agent
  C->>A: POST /v1/sandboxes (Idempotency-Key)
  A->>S: admit(spec)  CPU/mem/disk, slots if macOS
  S-->>A: placed on node n1 (or 429 / 202 queued)
  A-->>C: 201 {id, state: provisioning}
  S->>W: Assign(spec, generation=1)
  W->>W: image ensure, clonefile rootfs, resize, netstack endpoint + policy
  alt warm pool hit
    W->>V: take over a sleeping pool member, resume from its saved state
  else cold
    W->>V: spawn tupac-vmm run --spec vmm.json
  end
  V->>G: boot, agent ready on vsock:1024
  W->>G: Hello / Configure(hostname, user, env, mounts)
  W-->>S: observed=running (generation=1)
  C->>A: GET /v1/sandboxes/{id}?wait=running
  A-->>C: 200 {state: running}
```

### 5.2 Streaming exec

`Client ⇄ API (WS or NDJSON) ⇄ WorkerAPI.Exec stream ⇄ agentclient (gRPC over /var/tupac/run/<id>/agent.sock) ⇄ tupac-vmm vsock bridge ⇄ tupac-agent`.
Backpressure is end-to-end (HTTP/2 + WS flow control); output beyond the sync limit (default 1 MiB per stream) is truncated with `truncated: true`, streaming has no limit.

### 5.3 Preview request

`Browser → https://3000-sbx-k7f3x9m2q4.tupac.internal → proxy (TLS, auth cookie/WhoIs) → netstack.DialTCP(sbx, 192.168.127.2:3000) → guest`.
No host port is opened; the connection originates from inside the sandbox's own virtual network.

### 5.4 Delete

`DELETE → desired=destroyed → worker: agent.Shutdown (grace 10 s) → vmm stop → force-kill after timeout → netstack teardown → release slot lease → move sandbox dir to trash/ → async unlink → tombstone row (kept 7 days for audit)`.
Teardown is idempotent and resumable: each step is journaled so a crash mid-delete resumes at the next reconcile.

---

## 6. Sandbox state machine & macOS slot scheduling

### 6.1 States

```mermaid
stateDiagram-v2
  [*] --> queued: create (no capacity, onCapacity=queue)
  [*] --> provisioning: create (admitted)
  queued --> provisioning: slot/resources available
  queued --> destroyed: queueTimeout / delete
  provisioning --> starting: disks cloned, network ready
  starting --> running: agent handshake OK
  running --> stopping: stop / TTL / delete
  stopping --> stopped: VM exited
  stopped --> starting: start / restartPolicy always
  running --> snapshotting: snapshot
  snapshotting --> running: done
  running --> sleeping: auto-sleep / sleep (state saved to disk)
  sleeping --> starting: wake / exec / preview hit
  stopped --> restoring: restore(snapshot)
  sleeping --> restoring: restore(snapshot)
  restoring --> starting: disk + state swapped
  provisioning --> error
  starting --> error: boot timeout / VZ error
  running --> stopped: guest shut down
  running --> error: VM crashed
  error --> starting: restartPolicy / manual start
  running --> destroying: delete
  stopped --> destroying: delete
  sleeping --> destroying: delete
  error --> destroying: delete
  destroying --> destroyed
  destroyed --> [*]
```

- `sleeping` = memory saved via `saveMachineStateTo` (macOS 14+ API), VMM process exited.
  Falls back to a cold `stopped` if the device set does not support save/restore (spike S2).
- `stopped` = clean shutdown, disk retained.
- Wake-on-demand: an exec, file op or preview request to a `sleeping` sandbox triggers wake
  (if `lifecycle.wakeOnRequest: true`, default for previews) — the proxy holds the request up
  to 30 s.
- Each sandbox row carries `desired_state`, `observed_state`, `generation`,
  `observed_generation`, `state_reason`, `node_id`, `lease_id`.

### 6.2 macOS slot leases (the 2-VM rule)

A **slot lease** is required while a macOS VM process may exist: states `starting`, `running`,
`snapshotting`, `stopping`, `restoring` (when it boots). It is **released** in `stopped`,
`sleeping`, `error` (only after the VMM process is confirmed dead) and `destroyed`. This means
sleeping macOS sandboxes do **not** consume a slot — you can keep many parked macOS sandboxes
and run any two at a time.

Enforcement layers:

1. **Controller accounting** — `slot_leases` table, `UNIQUE(node_id, slot_index)` with
   `slot_index ∈ {0,1}` (min(2, `compute.macos.max_slots`)). Acquired in the same transaction
   that moves the sandbox to `provisioning`. Leases carry a fencing `epoch`.
2. **Worker hard gate** — a local semaphore of size 2 that the worker checks before spawning a
   macOS VMM, even if the controller is wrong (e.g., split-brain in cluster mode).
3. **Platform truth** — a VZ start failure due to the system VM limit is mapped to
   `state_reason=foreign_macos_vm` and the slot is marked **externally occupied** until a probe
   succeeds; `doctor` and `/v1/capacity` show foreign VZ processes.

### 6.3 Behaviour when slots are full

| Request | `scheduling.onCapacity` | Response |
|---|---|---|
| Create / start / wake / restore macOS sandbox | `reject` (default) | **`429 Too Many Requests`**, `Retry-After: <est. seconds>`, `type: https://tupac.dev/problems/capacity/macos-slots-exhausted`, body includes `{slots: {total:2, used:2, foreign:0}, queueLength}` |
| same | `queue` | **`202 Accepted`**, `state: queued`, `queuePosition`, `queueDeadline`; event `sandbox.dequeued` when it starts |
| Queue timeout reached | — | sandbox → `destroyed` with `state_reason=queue_timeout` (or `stopped` for start/wake requests) |
| Insufficient memory/CPU (any OS) | reject / queue | `429` with `capacity/memory-exhausted` or `capacity/cpu-exhausted` |
| Storage below hard floor | — | **`507 Insufficient Storage`**, `storage/insufficient-space` |
| Invalid transition (exec on `stopped`, snapshot while `queued`) | — | `409 Conflict`, `state/invalid-transition` |
| No node has the required driver | — | `422 Unprocessable Content`, `scheduling/no-capable-node` |

`429` (not `503`) is deliberate: the controller is healthy, the *request* exceeds a
per-host quota and is safely retryable; `503` is reserved for "controller unhealthy".
Queue is FIFO with an optional integer `priority`; queued items are cancellable via `DELETE`.

### 6.4 Admission control

- **Memory:** `Σ guest memory ≤ host_total − reserve` (default reserve: `max(3.5 GiB, 20 %)`,
  see §2.1); `overcommit_ratio` (default 1.0) can be raised with balloon reclaim enabled.
  Memory pressure `warning` auto-sleeps the idlest sandbox; `critical` blocks new admissions.
- **CPU:** vCPUs per VM ≤ physical cores; total vCPU overcommit default 2.0.
- **Disk:** sandbox disk size is a *virtual* size (sparse); admission checks free space against
  `storage.min_free` (default `max(25 GiB, 10 %)`) and projected growth.

---

## 7. Compute drivers

### 7.1 Driver interface (Go)

```go
type Driver interface {
    Name() string                                   // "vz-linux", "vz-macos", "apple-container", "fake"
    Probe(ctx context.Context) (Capabilities, error) // OS kind, limits, save/restore support, host version gates
    Prepare(ctx context.Context, sb *Sandbox) (*Runtime, error) // clone disks, render vmm spec, netstack endpoint
    Start(ctx context.Context, rt *Runtime) error
    Stop(ctx context.Context, rt *Runtime, mode StopMode) error // Graceful | Force
    Suspend(ctx context.Context, rt *Runtime) error  // save state to disk, exit process (→ sleeping)
    Resume(ctx context.Context, rt *Runtime) error
    Snapshot(ctx context.Context, rt *Runtime, opt SnapshotOptions) (*SnapshotRef, error)
    Restore(ctx context.Context, rt *Runtime, snap *SnapshotRef) error
    Destroy(ctx context.Context, rt *Runtime) error  // idempotent
    Adopt(ctx context.Context, rec RuntimeRecord) (*Runtime, error) // crash recovery
    Agent(rt *Runtime) agentclient.Conn
}
```

Capabilities drive the scheduler (`MaxConcurrent: 2` for `vz-macos`, `SupportsMemorySnapshot`,
`MinHostVersion`, …). The `fake` driver implements the same contract in memory and is what
CI and API tests run against.

### 7.2 `tupac-vmm` contract (Swift)

- Invocation: `tupac-vmm run --spec /var/tupac/run/<id>/spec.json` (spec: OS kind, CPU, memory,
  disks, boot config, NIC mode, vsock ports, shares, console log path, control socket path).
- Control: newline-delimited **JSON-RPC 2.0** on `/var/tupac/run/<id>/ctl.sock`:
  `status`, `stop{graceful}`, `kill`, `pause`, `resume`, `save{path}`, `restore{path}`,
  `screenshot` (macOS), `stats`. Schema in `api/vmm/vmm.schema.json`.
- vsock bridge: listens on `/var/tupac/run/<id>/agent.sock`; each accepted connection does
  `VZVirtioSocketDevice.connect(toPort: 1024)` and pumps bytes.
- Network: creates a `socketpair(AF_UNIX, SOCK_DGRAM)`, hands one end to
  `VZFileHandleNetworkDeviceAttachment`, relays the other end to the netstack's per-sandbox
  `unixgram` endpoint; if `tupacd` restarts the relay reconnects (guest keeps IP; in-flight TCP
  flows reset — documented trade-off). Alternative NIC modes: `none`, `vz-nat` (trusted fast path).
- Writes `vmm.pid` + process start time; exits with distinct codes (0 clean, 10 guest-crash,
  11 VZ-config-error, 12 vm-limit, …) so the worker can classify failures without parsing logs.

### 7.3 `vz-linux` — Linux microVM

- **Kernel:** TUPAC-maintained minimal `arm64` config (virtio-blk/net/vsock/fs/console/balloon,
  ext4, overlayfs, cgroup v2, namespaces, seccomp; no modules), built reproducibly in CI and
  shipped as a versioned OCI artifact (`ghcr.io/<owner>/tupac-kernel:<ver>`).
- **Boot:** `VZLinuxBootLoader(kernel, initrd=tupac-initramfs, cmdline="console=hvc0 quiet
  tupac.id=… tupac.net=…")`. The initramfs contains only `tupac-agent`, which runs as PID 1:
  mounts `/proc /sys /dev`, mounts `/dev/vda` (image rootfs, ext4), copies itself to a tmpfs at
  `/.tupac`, `switch_root`s while staying PID 1, configures `eth0` from `tupac.net=`
  (`none` | `dhcp` | `static:…`), then supervises `tupac-agent serve` (restarting it if it dies)
  and reaps orphans. No systemd ⇒ boot dominated by kernel init.
- **Rootfs:** OCI image (`linux/arm64`) layers are flattened (whiteouts applied) into a cached
  `rootfs.tar.gz`, then written into an ext4 image by TUPAC's **pure-Go ext4 writer**
  (`internal/ext4`: extents, jbd2 journal, sparse superblocks; verified with `e2fsck` and real
  kernel mounts). Building on the host needs no e2fsprogs, no root and no case-sensitive
  filesystem. Bases are cached **per (digest, size)**; a sandbox disk is a `clonefile` of the
  matching base. If a disk is later enlarged, init grows the mounted filesystem online
  (`EXT4_IOC_RESIZE_FS`, reading the true block count from the superblock). The agent lives in the
  initramfs and is copied to a tmpfs at `/.tupac`, so no tools disk is needed and images stay
  unmodified.
- **Warm pool:** per `(image digest, cpu, memory)` class, N sandboxes booted once and put to
  sleep (memory saved to disk), so they hold no CPU or RAM. A create of the same class (same
  disk size, no volumes or Rosetta, whose devices a saved VM lacks) takes one over under its
  own spec and wakes it; `Configure` applies the identity, and the network policy lives in our
  netstack, so it is set at take-over. tupacd refills the pools in the background and replaces
  members of an older image digest. Pool sizes are config-driven (default: none).
- **Optional:** Rosetta for Linux (`VZLinuxRosettaDirectoryShare`) for amd64 binaries;
  virtio-fs workspace mounts.

### 7.4 `vz-macos` — macOS VM

- **Images (primary path, Phase 2):** import **Tart-compatible OCI images** (config + chunked
  compressed disk + NVRAM). This is the most effective path: ready-made, maintained public
  macOS bases exist, it needs no Setup Assistant automation, and it gives a working macOS
  sandbox early. On first boot TUPAC installs `tupac-agent` as a LaunchDaemon (via a one-time
  bootstrap over the guest's SSH or a provisioning disk) and seals the result as a local
  TUPAC base image.
- **Images (secondary path, later):** `tupac image create macos --ipsw latest` via
  `VZMacOSRestoreImage` + `VZMacOSInstaller`, followed by scripted first-boot provisioning
  (Screen Sharing + agent + `admin` user). No private APIs.
- **Toolchain disks:** Xcode (and other large SDKs) live on a separate APFS disk image
  (`images/toolchains/xcode-<ver>.img`) attached as a second virtio-blk device and mounted by
  the agent at `/Applications/Xcode-<ver>.app` (symlink + `xcode-select`). Each sandbox gets a
  `clonefile` of it, so the base image stays ~25–30 GB and Xcode versions are stored once.
  Spec field: `"toolchains": ["xcode-16.4"]`.
- **Clone:** `clonefile(disk.img)`, `clonefile(aux.img)` (NVRAM); a **fresh
  `VZMacMachineIdentifier`** per sandbox; same `VZMacHardwareModel` as the base.
- **Devices:** `VZMacGraphicsDeviceConfiguration` (headless, 1920×1080), keyboard/trackpad,
  virtio-net, vsock, virtio-fs (macOS 13+ guests automount), balloon.
- **Access:** exec/files via agent; GUI via the guest's Screen Sharing (VNC on 5900) reached
  through the netstack and exposed as an authenticated WS (noVNC) or a CLI-forwarded local port
  (`tupac sandbox vnc` → opens Screen Sharing.app).
- **Snapshots:** disk-only (`clonefile` while the VM is briefly paused) or disk + memory
  (`saveMachineStateTo`, macOS 14+). Forking *new* sandboxes from a memory snapshot is gated
  behind spike S2 (state is bound to machine identity).

### 7.5 `apple-container` (opt-in, macOS 26+)

Thin adapter over Apple's `container` runtime/API server when `doctor` detects it. Network
profiles other than `bridge` are rejected with `422` unless a later spike shows we can attach our
netstack. Value: Apple-maintained kernel and init, per-container vmnet IPs.

### 7.6 Driver selection

`image.os` + host capabilities pick the driver: `linux → vz-linux` (or `apple-container` if
configured), `macos → vz-macos`. A sandbox spec may pin `driver` explicitly.

---

## 8. Networking

### 8.1 Topology

Each sandbox gets its **own** virtual L2 segment inside `tupacd`'s netstack: gateway
`192.168.127.1`, guest `192.168.127.2/24`, DNS at the gateway. Because segments are disjoint,
every sandbox can reuse the same addressing and there is **no sandbox-to-sandbox path** by
default. Guest TCP/UDP flows terminate in the netstack and are re-originated by `tupacd` on the
host *only after a policy decision*.

### 8.2 Profiles

| Profile | Egress | DNS | Inbound (previews/VNC) | Use |
|---|---|---|---|---|
| `isolated` | none (NIC absent, or present for previews with all egress dropped) | none | via proxy only | untrusted code with no network |
| `internet-only` *(default)* | public internet only | filtered forwarder | via proxy only | AI agents, untrusted builds |
| `bridge` | everything the host can reach (LAN, tailnet) — NAT through host | host resolver | via proxy (+ optional `vz-nat` fast path) | trusted dev |

`internet-only` denies, for IPv4 and IPv6: `0.0.0.0/8`, `10/8`, `100.64/10` (CGNAT **incl.
Tailscale**), `127/8`, `169.254/16` (incl. cloud metadata), `172.16/12`, `192.0.0/24`,
`192.168/16`, `198.18/15`, `224/4`, `240/4`, `::1`, `fc00::/7` (incl. Tailscale `fd7a:115c:a1e0::/48`),
`fe80::/10`, `ff00::/8`, NAT64 embeddings of the above, and **every address of the host's own
interfaces**. Enforcement is at connect time on the resolved destination IP, which defeats DNS
rebinding; the DNS forwarder additionally strips private answers (defence in depth).

Per-sandbox refinements (`network.egress`): `allow`/`deny` lists of CIDRs, `host:port`, or
domains (domains enforced by binding DNS answers to the sandbox's flow table), connection-rate
and bandwidth limits, and `logConnections: true` for audit of every outbound flow.

### 8.3 Inbound & port discovery

The agent reports listening sockets (Linux `/proc/net/tcp*`, macOS `netstat` parsing) →
`GET /v1/sandboxes/{id}/ports`. Previews are created explicitly or via `previews.auto: true`.
`tupac sandbox port-forward sbx-… 5432:5432` tunnels a local port over WS, no host exposure.

### 8.4 Preview hostnames

`https://{port}-{sandboxId}.{baseDomain}` and `https://{sandboxId}.{baseDomain}` (primary port).
Access modes per preview: `private` (default — API key, session cookie from a one-time signed
link, or mapped Tailscale identity), `tailnet` (any peer the tailnet ACL lets reach TUPAC),
`public` (no auth; still only reachable on TUPAC's listeners, never the internet unless the
operator explicitly publishes it).

### 8.5 DNS + TLS modes

| Mode | Base domain | DNS | Certificate | Client setup |
|---|---|---|---|---|
| `internal-ca` *(default)* | `tupac.internal` (`.internal` is reserved for private use) | embedded DNS responder on TUPAC's tailnet IP answers `*.tupac.internal`; configured as **Tailscale split DNS** | TUPAC root CA (ECDSA P-256, **name-constrained** to the base domain) issues `*.tupac.internal` | `tupac ca install` on each client |
| `acme` | operator domain, e.g. `tupac.example.com` | public wildcard A/AAAA → TUPAC's 100.x / fd7a:… address (unroutable from the internet) | Let's Encrypt wildcard via **DNS-01** (`certmagic` + libdns provider) | none |
| `tailnet-path` | `tupac.<tailnet>.ts.net` | MagicDNS | Tailscale-issued cert for the node name | none; path routing `/preview/{id}/{port}/` (may break apps that assume `/`) |

### 8.6 Tailscale integration

- **`tsnet` mode (default):** `tupacd` joins the tailnet as node `tupac` with tag `tag:tupac`
  (auth key from `tupac init`, stored in the System keychain). Listeners for API, proxy and DNS
  are tailnet-only. `WhoIs` maps tailnet users/tags to scopes (`auth.tailscale_identities`).
  A sample ACL (`deploy/tailscale/acl.hujson`) grants `group:tupac-admins → tag:tupac:443,53`.
- **`host` mode:** bind to the host `tailscale0` IPs discovered via the LocalAPI / `tailscale
  status --json`; works with the App Store or standalone Tailscale apps.
- Cluster workers also join as `tag:tupac-worker`; controller↔worker traffic stays on the tailnet.

---

## 9. Control plane

### 9.1 API conventions

- Base path `/v1`, JSON, OpenAPI 3.1 source of truth at `api/openapi/tupac.v1.yaml`.
- Auth: `Authorization: Bearer tpc_<keyId>_<secret>`; local Unix socket accepts peer-credential
  auth (uid `_tupac` or members of group `tupac-admin`).
- `Idempotency-Key` on all non-idempotent POSTs (24 h retention).
- `X-Request-Id` echoed; cursor pagination `?limit=&cursor=`; filtering `?state=&os=&label=k=v`.
- Long operations return the resource immediately; `?wait=<state>&timeout=60s` blocks.
- Errors: `application/problem+json` with stable `type` URIs and `code`.
- Streaming: `application/x-ndjson` for HTTP streaming, WebSocket for bidirectional, SSE for
  events/logs.

### 9.2 Exec protocol

- **Sync:** `POST /exec` → `{exitCode, stdout, stderr, truncated, durationMs}`.
- **HTTP streaming:** same endpoint with `Accept: application/x-ndjson` → frames
  `{"stream":"stdout","data":"<base64>"}` … `{"exit":{"code":0}}`.
- **WebSocket:** `GET /v1/sandboxes/{id}/exec/ws` — binary frames with a 1-byte channel prefix
  (`0` stdin, `1` stdout, `2` stderr, `3` control JSON: `start`, `resize`, `signal`, `exit`,
  `error`). Used by `tupac sandbox ssh` (PTY) and the dashboard terminal.
- **Background processes:** `POST /processes` returns a `pid`; logs retrievable and followable;
  `DELETE /processes/{pid}` sends a signal.

### 9.3 Auth & scopes

API keys: 256-bit secret, stored as `HMAC-SHA256(pepper, secret)`; metadata: scopes, optional
label selector, expiry, last-used, creator. Scopes:

`sandbox:read` · `sandbox:write` · `sandbox:exec` · `files:read` · `files:write` ·
`snapshot:write` · `image:read` · `image:write` · `volume:write` · `preview:write` ·
`node:read` · `node:admin` · `key:admin` · `admin` (implies all, incl. kill switch).

`tupac init` mints the bootstrap admin key into `~/.config/tupac/credentials` (0600) and the
login keychain. Rate limits per key (token bucket), concurrency limits per key on exec.

### 9.4 State store (SQLite, WAL, `busy_timeout`, `BEGIN IMMEDIATE` writes)

| Table | Key columns |
|---|---|
| `nodes` | id, name, address, capabilities JSON, macos_slots, state (ready/draining/down), last_heartbeat |
| `images` | id, ref, digest, os, driver_format, size, local_path, pulled_at, last_used_at |
| `sandboxes` | id, name, spec JSON, desired_state, observed_state, state_reason, generation, observed_generation, node_id, lease_id, labels JSON, created_at, expires_at, last_activity_at |
| `slot_leases` | id, node_id, slot_index, sandbox_id, epoch, acquired_at — `UNIQUE(node_id, slot_index)` |
| `queue` | sandbox_id, class, priority, enqueued_at, deadline |
| `snapshots` | id, sandbox_id, kind (disk/memory), parent_id, path, size, created_at |
| `volumes` | id, name, node_id, path, size_limit |
| `previews` | id, sandbox_id, port, hostname, access, created_at |
| `api_keys` | id, hash, scopes, selector, expires_at, last_used_at, revoked_at |
| `operations` | id, sandbox_id, kind, step, status, error, started_at — journal for resumable ops |
| `events` | seq, ts, type, subject, actor, payload JSON — audit + SSE replay (ring, 30 days) |
| `schema_migrations` | version |

Migrations are embedded SQL files applied at startup; the DB lives at
`<storage_root>/tupac/state/tupac.db` with hourly online backups (`VACUUM INTO`).

### 9.5 Reconciliation & crash recovery

Controller loops (each idempotent, leader-only in future HA): placement/queue dispatch,
TTL reaper, idle auto-sleep (activity = exec, file op, proxy bytes, agent-reported CPU),
snapshot retention, tombstone GC.

Worker startup sequence:

1. Read runtime records `/var/tupac/run/*/record.json` + DB rows assigned to this node.
2. For each record: verify the process is *ours* (pid + process start time + executable path +
   `--spec` arg) → connect `ctl.sock` → `status` → **adopt** (re-attach netstack endpoint,
   agent conn, log tailers).
3. Live `tupac-vmm` processes without a DB row → SIGTERM, grace, SIGKILL; event `orphan.killed`.
4. DB says running but no process → `error(reason=host_restart|vmm_crash)`; release lease
   only after confirming no VMM; apply `restartPolicy` (`never` default, `on-failure`, `always`).
5. Disk GC: sandbox dirs without rows → `trash/` → delete after grace (24 h).
6. Recompute slot occupancy from adopted macOS VMMs; bump lease epochs.

### 9.6 Events

`sandbox.{created,queued,dequeued,starting,running,sleeping,stopped,error,destroyed}`,
`exec.{started,exited}`, `snapshot.created`, `preview.created`, `node.{joined,down}`,
`capacity.changed`, `killswitch.engaged`. Delivered via `GET /v1/events` (SSE, resumable with
`Last-Event-ID`) and `/v1/events/ws`.

### 9.7 Kill switch

`POST /v1/admin/kill-switch {mode}` — `freeze` (stop admissions, global egress deny, pause all
VMs), `stop` (freeze + graceful stop all), `kill` (global egress deny + SIGKILL all VMMs).
Available from CLI (`tupac panic`), menu bar (confirm dialog) and dashboard. Re-arm with
`DELETE /v1/admin/kill-switch`.

---

## 10. Storage & images

### 10.1 Layout (single APFS volume, default `/Volumes/TupacData`)

```
<storage_root>/tupac/
├── state/                 tupac.db, backups/, ca/ (encrypted keys)
├── images/
│   ├── blobs/sha256/…     OCI content store (shared by all image kinds)
│   ├── linux/<digest>/    rootfs.ext4, image.json
│   ├── macos/<digest>/    disk.img, aux.img, hw-model.bin, config.json
│   └── guest/<ver>/       kernel, initramfs, tools.img (agent)
├── sandboxes/<id>/        disk.img (clone), aux.img, machine-id.bin, state.vzsave, logs/
├── snapshots/<id>/        disk.img (clone), state.vzsave, meta.json
├── volumes/<name>/        directory (virtio-fs) or volume.ext4
└── trash/                 pending deletion
/var/tupac/run/<id>/       spec.json, record.json, exit.json, vmm.log, ctl.sock, agent.sock (short paths)
```

### 10.2 Policies

- `doctor` requires APFS + clone capability on the storage root and recommends: external
  Thunderbolt NVMe, Spotlight indexing **off** (`mdutil -i off`), Time Machine exclusion,
  "Ignore ownership" **off**.
- Images are reference-counted by sandboxes/snapshots/pools; `tupac image prune` and an LRU
  policy (`images.max_cache_size`) evict unused ones. `images.keep_blobs` (default `false` when
  the storage root is under 500 GB) drops compressed OCI blobs once unpacked; re-push or
  re-pull re-fetches them.
- Disk reclamation: deleting a clone frees only its unique blocks; free-space accounting uses
  `ATTR_CMNEXT_PRIVATESIZE` (private size) per file so the UI reports real usage, not the
  virtual size.
- OCI: `go-containerregistry` with registry auth from `~/.docker/config.json` or
  `tupac registry login`; pulls are digest-pinned and resumable; `tupac image push` publishes
  snapshots as images (Linux: ext4 as a layer; macOS: Tart-compatible layout).

---

## 11. Host operations

### 11.1 `tupac doctor` checks (✔ / ⚠ / ✖, `--json`, `--fix` where safe)

| Area | Check |
|---|---|
| Hardware | `arm64` (`hw.optional.arm64`), chip model, core counts (P/E), memory size, running **nested** inside a VM (`kern.hv_vmm_present`) |
| OS | macOS ≥ 15.0; feature flags for 26+ (`apple/container`, ASIF, newer vmnet APIs); automatic macOS update installs enabled (⚠ surprise reboots) |
| Virtualization | `tupac-vmm probe`: VZ supported, max CPU/memory, entitlement + signature valid; foreign VZ VM processes present (⚠ slot theft) |
| Storage | root exists, APFS, clone probe succeeds, free space vs thresholds, internal vs external + bus (Thunderbolt/USB) via `diskutil info -plist`, Spotlight/Time Machine status |
| Power (24/7) | `pmset`: `sleep 0`, `disksleep 0`, `autorestart 1`, `womp 1`, `powernap 0`; `--fix` applies with sudo |
| Availability | FileVault on + unattended reboot (⚠ blocks boot after power loss); restart-on-freeze |
| Service | `_tupac` account exists, LaunchDaemon `dev.tupac.tupacd` loaded/healthy, runtime dir perms, DB integrity (`PRAGMA quick_check`) |
| Network | Tailscale/tsnet logged in, MagicDNS/split DNS for base domain, listener addresses (✖ if `0.0.0.0` without TLS), app firewall state, port conflicts |
| Accounts | iCloud signed-in on the admin/console user (⚠ — run the host as a dedicated, non-iCloud machine; the daemon itself runs as `_tupac`) |
| Guest assets | kernel/initramfs/agent versions present and matching daemon version |

### 11.2 `tupac init`

Interactive (or `--non-interactive` with flags): pick storage root (lists APFS volumes), create
layout + `_tupac` service account, write `/Library/Application Support/TUPAC/tupac.toml`,
install LaunchDaemon (`KeepAlive`, `RunAtLoad`, `UserName=_tupac`, `ThrottleInterval`), optional
`pmset` fixes, Tailscale setup (tsnet auth key or host mode), preview TLS mode, fetch guest
assets, mint admin key, run `doctor`.

### 11.3 Configuration

TOML; precedence: flags > `TUPAC_*` env > file > defaults. Client contexts in
`~/.config/tupac/config.toml` (kubeconfig-style: `tupac context use home-mini`).

```toml
[server]
listen = ["unix:///var/tupac/run/tupacd.sock", "127.0.0.1:7443"]
role   = "all"            # all | controller | worker

[storage]
root = "/Volumes/TupacData"   # internal-only mode: "/Users/Shared/TUPAC" (doctor warns)
min_free = "25GiB"
allowed_mount_roots = []

[images]
keep_blobs = false
max_cache_size = "80GiB"

[compute.macos]
max_slots = 2             # clamped to 2
default_cpu = 4
default_memory = "4GiB"
[compute.linux]
warm_pool = [{ image = "ubuntu:24.04", cpu = 1, memory = "1GiB", size = 1 }]

[resources]
memory_reserve = "3.5GiB"   # effective: max(this, 20% of RAM)
overcommit_cpu = 2.0
overcommit_memory = 1.0

[network]
default_profile = "internet-only"

[tailscale]
mode = "tsnet"            # tsnet | host | off
hostname = "tupac"

[preview]
mode = "internal-ca"      # internal-ca | acme | tailnet-path
base_domain = "tupac.internal"
```

---

## 12. Cluster-ready architecture

### 12.1 Interface

`controller` depends only on `cluster.WorkerAPI` (Assign/Unassign/Exec/Files/Dial/Stats/
Watch). Single-node: in-process implementation, zero serialization. Multi-node: gRPC
implementation generated from `api/proto/cluster/v1/cluster.proto`.

### 12.2 Protocol

- **Join:** `tupac node join https://tupac.<tailnet>.ts.net --token <one-time join token>` →
  worker generates a key, sends a CSR → controller CA returns a short-lived (24 h, auto-rotated)
  client+server certificate with SPIFFE-style SAN `spiffe://tupac/node/<id>`.
- **Control stream (worker → controller):** long-lived bidi gRPC `Session` stream: `Register`
  (capabilities, drivers, macOS slots, CPU/RAM/disk), `Heartbeat` (5 s, with telemetry),
  `Assignment{sandbox spec, generation}` pushes, `Status{observed_state, observed_generation}`.
  Worker-initiated so it survives NAT and controller restarts (reconnect + full resync).
- **Data plane (controller → worker):** direct gRPC over mTLS on the worker's tailnet address for
  `Exec`, `Files`, `Dial` (preview/VNC tunnels), `Logs`.
- **Failure semantics:** missed heartbeats (30 s) → node `down`; sandboxes stay assigned
  (VMs may still be running) and are reported `unknown`; no automatic rescheduling of stateful
  sandboxes. Draining (`POST /v1/nodes/{id}/drain`) stops admissions and optionally sleeps
  sandboxes. macOS slots are per node, so N Macs = 2N concurrent macOS VMs.

### 12.3 Placement

Filter (driver, OS, image cached, free slots, resources, labels/`scheduling.node`) → score
(image locality, least-loaded memory, warm-pool hit) → bind with lease in one transaction.

### 12.4 Licensing note

TUPAC enforces the 2-VM technical limit but does not interpret the macOS Software License
Agreement for you; the SLA has specific terms for permitted purposes and for leasing to third
parties. Running TUPAC as a service for others requires your own review.

---

## 13. Observability & testing

- **Logs:** `log/slog` JSON to stdout (captured by launchd → `<storage_root>/tupac/logs/` with
  rotation); Swift `swift-log` JSON handler in `tupac-vmm`. Correlation fields: `request_id`,
  `sandbox_id`, `node_id`, `op_id`. Guest serial console and agent logs per sandbox.
- **Metrics:** Prometheus endpoint `/metrics` (admin scope): host CPU, memory pressure level,
  swap, thermal state, disk free/private-size, slots used/foreign, queue length, boot latency
  histograms, exec latency, netstack flows/bytes/denies.
- **Tests:**
  - Unit (Linux + macOS CI): state machine, scheduler & slot leases (incl. property tests for
    "never > 2"), policy engine CIDR matrix, auth/scopes, API handlers against the `fake` driver.
  - Contract: OpenAPI schema conformance tests; protobuf breaking-change checks (`buf breaking`).
  - Integration (macOS CI, no VMs): storage clonefile, doctor checks, launchd plist rendering.
  - E2E (self-hosted Apple Silicon runner, `-tags e2e`): real Linux + macOS sandboxes, exec,
    files, snapshot/restore, 3rd-macOS-VM rejection, network profile escape attempts
    (LAN, metadata IP, tailnet, host loopback, DNS rebinding), crash recovery (kill `tupacd`
    mid-operation, kill `tupac-vmm`).

---

## 14. Monorepo blueprint

```
TUPAC/
├── README.md
├── LICENSE
├── Makefile                         # build/test/sign/package for Go, Swift, guest, UI
├── go.mod                           # module github.com/swissmarley/tupac
├── buf.yaml · buf.gen.yaml
├── .github/workflows/
│   ├── ci-go.yml                    # lint + unit (ubuntu, fake driver)
│   ├── ci-macos.yml                 # Go darwin build + Swift build/test (macos-15, no VMs)
│   ├── guest-artifacts.yml          # kernel, initramfs, agent → OCI artifacts (linux/arm64)
│   ├── e2e.yml                      # real VMs on self-hosted Apple Silicon runner
│   └── release.yml                  # kernel + QEMU boot, macOS build (signed ad hoc), GitHub release
├── api/
│   ├── openapi/tupac.v1.yaml        # REST/WS contract (source of truth)
│   ├── proto/agent/v1/agent.proto   # host ⇄ guest agent (gRPC over vsock)
│   ├── proto/cluster/v1/cluster.proto # controller ⇄ worker
│   └── vmm/vmm.schema.json          # worker ⇄ tupac-vmm JSON-RPC
├── cmd/
│   ├── tupac/                       # CLI
│   ├── tupacd/                      # daemon (roles: all | controller | worker)
│   └── tupac-agent/                 # guest agent (linux/arm64, darwin/arm64)
├── internal/
│   ├── api/                         # HTTP/WS/SSE handlers, generated types, problem+json
│   │   ├── middleware/              # auth, request-id, logging, rate limit, recovery
│   │   └── ui/                      # embedded dashboard assets (go:embed)
│   ├── auth/                        # keys, scopes, selectors, tailscale identity, peer-cred
│   ├── config/                      # TOML schema, defaults, validation, contexts
│   ├── state/                       # Phase 2: JSON + flock store; Phase 3: SQLite + migrations
│   ├── controller/                  # reconcilers: placement, queue, ttl, autosleep, gc
│   ├── scheduler/                   # admission, slot pools, queue, scoring
│   ├── engine/                      # worker core: admission, lifecycle, recovery/adoption, macOS seal
│   ├── driver/                      # Driver interface
│   │   ├── vz/                      # vz-linux + vz-macos (spec rendering, tupac-vmm supervision)
│   │   └── applecontainer/          # opt-in, macOS 26+ (later)
│   ├── vmm/                         # tupac-vmm contract: spec, records, spawn/identify, JSON-RPC client
│   │   └── fakevmm/                 # Go test double of tupac-vmm (end-to-end tests on Linux)
│   ├── ext4/                        # pure-Go ext4 image writer + online grow
│   ├── cli/                         # `tupac` commands
│   ├── initsetup/                   # `tupac init`
│   ├── execx/                       # host command runner (fakeable)
│   ├── agentclient/                 # gRPC client over agent.sock
│   ├── agent/                       # guest-side: init (PID 1), exec, files, ports, stats
│   ├── storage/                     # layout, clonefile, sparse resize, private-size, GC
│   ├── image/                       # OCI pull/push, ext4 builder, tart format, IPSW install
│   ├── netstack/                    # gVisor stack per sandbox, policy engine, DNS, relay
│   ├── proxy/                       # preview router, VNC-over-WS, port-forward tunnels
│   ├── pki/                         # internal CA (name-constrained), node certs, ACME
│   ├── tailscale/                   # tsnet + host-mode helpers, WhoIs
│   ├── cluster/                     # WorkerAPI (in-proc + gRPC), join, sessions
│   ├── doctor/                      # checks + fixers
│   ├── platform/                    # darwin (cgo: sysctl, mach, IOKit, launchd, pmset) + stubs
│   ├── telemetry/                   # host + sandbox metrics, Prometheus
│   ├── events/                      # bus, audit, SSE/WS fan-out
│   └── logging/
├── pkg/
│   └── client/                      # public Go SDK (used by CLI, e2e tests)
├── swift/
│   ├── Package.swift
│   ├── Sources/
│   │   ├── TupacVMM/                # tupac-vmm executable
│   │   ├── TupacVZ/                 # VM configuration builders (macOS, Linux), save/restore
│   │   └── TupacKit/                # Swift API client shared with TupacBar
│   ├── Tests/
│   └── Entitlements/tupac-vmm.entitlements
├── apps/
│   ├── TupacBar/                    # SwiftUI MenuBarExtra (XcodeGen project.yml, Sources/)
│   └── dashboard/                   # Vite + Preact + TypeScript → internal/api/ui
├── guest/
│   ├── kernel/                      # arm64 config + reproducible build script
│   ├── initramfs/                   # build script (agent as /init)
│   ├── macos/                       # agent LaunchDaemon plist, provisioning scripts
│   └── images/                      # curated base image definitions (Linux Dockerfiles, macOS recipes)
├── sdk/                             # generated from OpenAPI (python/, typescript/) — Phase 3+
├── deploy/
│   ├── launchd/dev.tupac.tupacd.plist
│   ├── homebrew/tupac.rb
│   └── tailscale/acl.hujson
├── docs/
│   ├── rfc/0001-architecture.md     # this document
│   ├── adr/                         # one file per decision as they evolve
│   ├── playground/index.html        # interactive architecture explainer
│   └── *.md                         # guides: getting started, sandboxes, networking, API, operations, security
├── test/
│   ├── qemuboot/                    # boots the real guest stack in QEMU (build tag qemu)
│   ├── e2e/                         # Go, build tag e2e
│   └── fixtures/
└── scripts/                         # build-tupacbar.sh, package-release.sh, install-release.sh
```

---

## 15. OpenAPI endpoint summary (`/v1`)

### System & admin
| Method | Path | Scope | Notes |
|---|---|---|---|
| GET | `/health` | none | liveness only, no data |
| GET | `/info` | any key | version, features, drivers, host OS |
| GET | `/capacity` | `node:read` | per node: macOS slots (used/foreign/queued), CPU/mem/disk headroom |
| GET | `/telemetry` | `node:read` | snapshot; `/telemetry/stream` (WS/SSE) live |
| GET | `/events` | `sandbox:read` | SSE; `/events/ws` WebSocket |
| POST · DELETE | `/admin/kill-switch` | `admin` | engage (`freeze`/`stop`/`kill`) · re-arm |
| GET | `/metrics` | `admin` | Prometheus |

### Auth
| Method | Path | Scope |
|---|---|---|
| GET · POST | `/keys` | `key:admin` |
| DELETE | `/keys/{keyId}` | `key:admin` |

### Nodes (cluster)
| Method | Path | Scope | Notes |
|---|---|---|---|
| GET | `/nodes` · `/nodes/{nodeId}` | `node:read` | |
| POST | `/nodes/join-tokens` | `node:admin` | one-time token |
| POST | `/nodes/{nodeId}/drain` · `/uncordon` | `node:admin` | |
| DELETE | `/nodes/{nodeId}` | `node:admin` | must be drained |

### Images
| Method | Path | Scope | Notes |
|---|---|---|---|
| GET | `/images` · `/images/{imageId}` | `image:read` | |
| POST | `/images` | `image:write` | pull `{ref, os?}` → 202 + progress events |
| POST | `/images/build/macos` | `image:write` | IPSW install pipeline |
| DELETE | `/images/{imageId}` | `image:write` | 409 if referenced |

### Sandboxes
| Method | Path | Scope | Notes |
|---|---|---|---|
| POST | `/sandboxes` | `sandbox:write` | 201 / 202 (queued) / 429 / 507; `?wait=running` |
| GET | `/sandboxes` | `sandbox:read` | filters, pagination |
| GET | `/sandboxes/{id}` | `sandbox:read` | `?wait=<state>&timeout=` |
| PATCH | `/sandboxes/{id}` | `sandbox:write` | labels, TTL, auto-sleep, egress rules |
| DELETE | `/sandboxes/{id}` | `sandbox:write` | `?force=true`; 202 → `destroying` |
| POST | `/sandboxes/{id}/start` · `/stop` · `/sleep` · `/wake` | `sandbox:write` | lifecycle actions |
| GET | `/sandboxes/{id}/logs` | `sandbox:read` | console/agent/lifecycle; `?follow=true` (SSE) |
| GET | `/sandboxes/{id}/stats` | `sandbox:read` | guest CPU/mem/disk/net |

### Exec & processes
| Method | Path | Scope | Notes |
|---|---|---|---|
| POST | `/sandboxes/{id}/exec` | `sandbox:exec` | sync JSON, or NDJSON stream via `Accept` |
| GET | `/sandboxes/{id}/exec/ws` | `sandbox:exec` | WebSocket, PTY, stdin, resize, signals |
| POST · GET | `/sandboxes/{id}/processes` | `sandbox:exec` | background processes |
| GET · DELETE | `/sandboxes/{id}/processes/{pid}` | `sandbox:exec` | status · signal |
| GET | `/sandboxes/{id}/processes/{pid}/logs` | `sandbox:exec` | `?follow=true` |

### Files
| Method | Path | Scope | Notes |
|---|---|---|---|
| GET | `/sandboxes/{id}/files?path=` | `files:read` | file → octet-stream (Range supported); dir → JSON listing; `Accept: application/x-tar` → archive |
| POST | `/sandboxes/{id}/files?path=` | `files:write` | multipart or `application/x-tar` (extract); `mode`, `overwrite` |
| DELETE | `/sandboxes/{id}/files?path=` | `files:write` | `?recursive=true` |
| POST | `/sandboxes/{id}/files/move` · `/files/mkdir` | `files:write` | |

### Snapshots
| Method | Path | Scope | Notes |
|---|---|---|---|
| POST | `/sandboxes/{id}/snapshot` | `snapshot:write` | `{name, includeMemory}` → 201 |
| POST | `/sandboxes/{id}/restore` | `snapshot:write` | `{snapshotId}` in place |
| GET | `/snapshots` · `/snapshots/{snapshotId}` | `sandbox:read` | |
| DELETE | `/snapshots/{snapshotId}` | `snapshot:write` | |
| POST | `/snapshots/{snapshotId}/push` | `image:write` | publish as OCI image |
| — | `POST /sandboxes` with `source: {snapshot: id}` | `sandbox:write` | clone a new sandbox from a snapshot |

### Networking, previews, remote access
| Method | Path | Scope | Notes |
|---|---|---|---|
| GET | `/sandboxes/{id}/ports` | `sandbox:read` | discovered listening ports |
| POST · GET | `/sandboxes/{id}/previews` | `preview:write` · `sandbox:read` | `{port, access}` → URL |
| DELETE | `/sandboxes/{id}/previews/{previewId}` | `preview:write` | |
| GET | `/sandboxes/{id}/port-forward/ws?port=` | `sandbox:exec` | raw TCP tunnel over WS |
| GET | `/sandboxes/{id}/vnc/ws` | `sandbox:exec` | VNC over WS (noVNC) |

### Volumes
| Method | Path | Scope |
|---|---|---|
| GET · POST | `/volumes` | `sandbox:read` · `volume:write` |
| GET · DELETE | `/volumes/{volumeId}` | `sandbox:read` · `volume:write` |

### Create request example

```json
{
  "name": "agent-42",
  "image": "ghcr.io/acme/py-agent:3.12",
  "resources": { "cpu": 2, "memoryMiB": 2048, "diskGiB": 20 },
  "network": {
    "profile": "internet-only",
    "egress": { "allow": ["pypi.org:443", "files.pythonhosted.org:443"], "logConnections": true }
  },
  "mounts": [{ "volume": "ws-42", "target": "/workspace" }],
  "env": { "PYTHONUNBUFFERED": "1" },
  "lifecycle": { "ttl": "4h", "autoSleepAfter": "15m", "wakeOnRequest": true, "restartPolicy": "never" },
  "scheduling": { "onCapacity": "queue", "queueTimeout": "10m", "priority": 0 },
  "previews": [{ "port": 3000, "access": "private" }],
  "labels": { "owner": "agent-7" }
}
```

### CLI surface (maps 1:1 onto the API)

`tupac init` · `tupac up` / `down` (load/unload daemon) · `tupac doctor [--fix] [--json]` ·
`tupac status` · `tupac sandbox create|ls|get|exec|ssh|cp|logs|stop|start|sleep|wake|snapshot|restore|rm` ·
`tupac sandbox port-forward|preview|vnc` · `tupac image pull|ls|rm|build|push` ·
`tupac volume …` · `tupac key create|ls|revoke` · `tupac node join|ls|drain` ·
`tupac context use|ls` · `tupac ca install` · `tupac panic` · `tupac mcp` (stdio MCP server
exposing sandbox tools to AI agents — Phase 3 stretch).

---

## 16. Phase plan & exit criteria

| Phase | Deliverables | Exit criteria |
|---|---|---|
| **2 — Core engine & diagnostics** | config, `doctor`/`init` (checks + safe fixers), storage manager (clonefile, layout, GC), image pull + Linux ext4 builder + Tart-format import, `Driver` interface + `fake`, `tupac-vmm` (Swift), `vz-linux`, `vz-macos`, slot pools + queue, agent v0 (handshake, exec, files), worker adoption; temporary NIC = `none`/`vz-nat` | `doctor` green on the reference M1 host; Linux sandbox p50 boot measured (target < 2 s cold, < 1 s warm); 3rd macOS VM refused with the documented error; killing `tupacd` leaves VMs running and they are re-adopted; spikes S1–S5 resolved |
| **3 — API, exec, CLI** | OpenAPI spec, HTTP/WS/SSE server, SQLite store + migrations, auth & scopes, idempotency, sync/stream/WS exec, files, snapshots/restore, events, `tupac` CLI, Go SDK | e2e suite green on self-hosted runner; API conformance tests; CLI covers every endpoint |
| **4 — Networking & previews** | netstack + relay, profiles + egress rules, DNS forwarder, preview proxy, internal CA / ACME / tailnet-path, tsnet & host Tailscale modes, port-forward, VNC-over-WS | escape-attempt test matrix all denied for `internet-only`; previews reachable from a second tailnet device over HTTPS; netstack ≥ 1 Gbps |
| **5 — UI & clustering** | TupacBar, web dashboard, kill switch UI, cluster join + mTLS + session/data-plane gRPC, placement across nodes | 2-node cluster runs 4 macOS VMs; node loss handled per §12.2; UI shows live telemetry & slots |

---

## 17. Risks, spikes & open questions

| ID | Question | Plan / fallback |
|---|---|---|
| S1 | Do VZ macOS + Linux guests run reliably from a LaunchDaemon under a non-GUI service account, headless, after reboot without login? | Spike first in Phase 2. Fallback: LaunchAgent + auto-login of a dedicated user (conflicts with FileVault — documented) |
| S2 | `saveMachineStateTo` compatibility with file-handle NICs, vsock, virtio-fs; restoring into a clone with a different machine identifier ("fork") | If unsupported: `sleeping` degrades to `stopped`; memory snapshots are restore-in-place only |
| S3 | Linux cold-boot latency on VZ with our kernel; warm-pool memory cost vs benefit | Measure on the Mac (`scripts/spikes/run-all.sh`). Already validated off-Mac: the guest stack (kernel 6.8 from `guest/kernel`, agent as PID 1, ext4 writer, DHCP, online resize, PTY exec, files, PSCI power-off) boots Ubuntu 24.04, Alpine 3.20 and Debian images in QEMU TCG with the agent ready in ~2.5-7 s *under emulation* |
| S4 | Netstack relay throughput & latency (frame relay in `tupac-vmm`) | Target ≥ 1 Gbps; fallback: hand the socketpair directly to `tupacd` via SCM_RIGHTS (no relay, loses restart-survival of NIC) |
| S5 | ASIF images (macOS 26) vs raw sparse with `clonefile`; online disk growth | Raw sparse default; ASIF only if clone + resize semantics hold |
| S6 | Unattended macOS base image provisioning without private VNC APIs | Prefer Tart-compatible image import; IPSW path uses guest Screen Sharing + scripted keystrokes |
| S7 | Exact VZ error surfaced when the system macOS VM limit is hit, across macOS 15/26 | Map in `tupac-vmm` to exit code 12; integration test |
| S8 | `apple/container` API stability (pre-1.0) | Keep driver opt-in and isolated behind the interface |

| S9 | Toolchain disk approach for Xcode (mounting at `/Applications`, `xcode-select`, license acceptance, simulator runtimes) | Fallback: Xcode baked into a dedicated base image (larger, but proven) |

### Decision log

| Date | Decision |
|---|---|
| 2026-11-29 | Stack confirmed: Go + Swift + SQLite |
| 2026-11-29 | Workload focus: agents (coding + computer-use), macOS CI, remote dev envs — equal weight |
| 2026-11-29 | Reference host: Mac mini M1, 16 GB, 250 GB internal (§2.1 budgets) |
| 2026-11-29 | Preview TLS default: `internal-ca` |
| 2026-11-29 | macOS images: Tart-compatible OCI import first, IPSW later; Xcode as toolchain disk |
| 2026-11-29 | Phase 2: runtime dir is `/var/tupac/run` (short for `sun_path`, survives daemon restarts; `/var/run` is wiped at boot and root-only) |
| 2026-11-29 | Phase 2: Linux rootfs built by a pure-Go ext4 writer cached per (digest, size) instead of a builder microVM |
| 2026-11-29 | Phase 2: `internet-only` is refused (HTTP 422) until the Phase 4 netstack enforces it; `bridge` = VZ NAT, `isolated` = no NIC; `network.allow_unenforced` is a dev-only escape hatch |
| 2026-11-29 | Phase 2: macOS base images are "sealed" once (`tupac image seal`): boot over NAT, install tupac-agent via SSH, register a new image; sandboxes then use vsock only |
| 2026-11-29 | Phase 2: engine state is JSON + flock (multi-process safe for the CLI); SQLite arrives with the Phase 3 daemon behind the same interfaces |
| 2026-11-29 | Phase 2: foreign macOS VMs are inferred from Virtualization.framework refusals (exit 12), not from counting VZ processes, so Docker Desktop & co. (Linux VZ guests) never steal macOS slots |
| 2026-11-29 | Phase 3: API wire types live in `pkg/types` (stable public contract); the server maps domain records to them. Environment values are never returned (`envKeys` only) |
| 2026-11-29 | Phase 3: create/start admit synchronously (so `429`/`503` are immediate) and boot in the background; every lifecycle call supports `?wait=<state>&timeout=` |
| 2026-11-29 | Phase 3: background processes are tracked inside the guest (`/tmp/.tupac/proc`), so they survive API restarts with no host state |
| 2026-11-29 | Phase 3: snapshots are APFS clones taken while the VM is paused; memory snapshots restore in place only; new sandboxes can be created from disk snapshots (`source.snapshot`) |
| 2026-11-29 | Phase 3: kill switch = freeze admissions + pause/stop/kill VMs, persisted across daemon restarts; the egress cut joins in Phase 4 |
| 2026-11-29 | Phase 3: TCP listeners must be loopback unless `server.tls_cert/tls_key` are set; `0.0.0.0`/`::` are always refused. A Unix-socket caller running as the daemon user or root is a local admin (peer credentials) |
| 2026-11-29 | Phase 3: image index stays a JSON file next to the images; the operation journal (§9.4 `operations`) is deferred — teardown resumes via the `destroying` state instead |
| 2026-11-30 | Phase 4: `network.mode = "netstack"` (default) gives **every** sandbox a file-handle NIC into its own gVisor stack — `isolated` included, so previews work with all egress dropped. `nat` remains a trusted fast path (no policy; `internet-only` refused there) |
| 2026-11-30 | Phase 4: guest addressing is fixed per sandbox (`192.168.127.2/24`, gateway/DNS `.1`); Linux gets it on the kernel command line, macOS via the netstack's DHCP server. Each sandbox is its own L2 island, so identical addresses never collide |
| 2026-11-30 | Phase 4: egress policy order — always-denied (loopback, link-local/metadata, multicast) → host's own addresses → `isolated` → deny rules → allowlist → `internet-only` non-public deny. Domain rules match the names the guest resolved through the gateway DNS (answers recorded per sandbox); a domain allowlist cannot open private addresses, an explicit CIDR can |
| 2026-11-30 | Phase 4: DNS forwarder refuses names outside a domain-only allowlist and strips private answers in `internet-only` (DNS-rebinding defence); NAT64 / IPv4-mapped destinations are canonicalized before policy |
| 2026-11-30 | Phase 4: tupac-vmm relays frames between a `SOCK_DGRAM` socketpair (VZ side) and fixed unixgram paths (`vnet.sock` ↔ `net.sock`), so tupacd can restart while VMs keep running; adoption re-attaches the netstack |
| 2026-11-30 | Phase 4: the kill switch cuts egress first (closes every tracked flow, refuses new ones), then freezes/stops VMs |
| 2026-11-30 | Phase 4: previews are persisted (`previews` table, one per sandbox port) and routed by host `{port}-{id}.{base}` (or `/preview/{id}/{port}/` in `tailnet-path`); the primary preview `{id}.{base}` is the lowest port |
| 2026-11-30 | Phase 4: private previews authenticate by API key (`sandbox:read` + selector), a mapped tailnet identity, or a single-use 5-minute login link that sets a host-scoped `__Host-` session cookie (HMAC-signed, default 12 h). TUPAC credentials (Authorization, session cookie) are stripped before reaching the guest. `public` previews need the admin scope |
| 2026-11-30 | Phase 4: the internal CA is name-constrained to the base domain **and** to loopback + Tailscale ranges (`127/8`, `::1`, `100.64/10`, `fd7a:115c:a1e0::/48`); one serving certificate (`*.base`, `base`, `api.base`, node addresses) valid 180 days, renewed 30 days before expiry. `tupac ca install` is trust-on-first-use with a fingerprint check |
| 2026-11-30 | Phase 4: listener specs `tailscale:<port>` bind on the tailnet once Tailscale is up (tsnet node or host app); defaults API `tailscale:7443`, previews `127.0.0.1:8443` + `tailscale:443`, preview DNS `127.0.0.1:53535` (5353 is mDNS on macOS) + `tailscale:53`. `tupac init --system` writes `/etc/resolver/<base>` for the host itself |
| 2026-11-30 | Phase 4: tsnet starts only with a stored node identity or an auth key (`tupac init --tailscale-authkey`, deleted after first login), so a fresh install never blocks on an interactive login |
| 2026-11-30 | Phase 4: VNC = tunnel to the macOS guest's own Screen Sharing (port 5900) through the netstack; no private VZ APIs |
| 2026-11-30 | Phase 5: cluster data plane = the worker's own REST API forwarded over mTLS (instead of a separate gRPC `Exec/Files/Dial` service), so every feature — WebSocket exec, files, snapshots, previews, port-forward, VNC — works across nodes with one implementation. gRPC is used only for Join and the control Session |
| 2026-11-30 | Phase 5: rich Session payloads (capacity, sandboxes, previews, snapshots, events) are the JSON of `pkg/types` inside protobuf `bytes` fields, so the cluster protocol never diverges from the public API schema |
| 2026-11-30 | Phase 5: join tokens (`tpj1.…`) embed the controller's cluster endpoints and pin the cluster CA by SHA-256 fingerprint; the cluster CA is separate from the preview CA and only trusted by TUPAC processes; identities are verified by SPIFFE URI, not hostname |
| 2026-11-30 | Phase 5: the controller learns remote sandboxes from heartbeats and from create responses (so a new sandbox is addressable by name at once); images are pulled on the chosen node before a forwarded create |
| 2026-11-30 | Phase 5: a node that misses heartbeats for `cluster.down_after` (30 s) is `down`; its sandboxes are reported `unknown` and nothing is rescheduled; drain = cordon + frozen admissions on the worker (+ optional sleep) |
| 2026-11-30 | Phase 5: dashboard is plain HTML/CSS/JS embedded with `go:embed` (no Vite/Preact build step, no third-party code) under a strict CSP; sessions = single-use token in the URL fragment → HttpOnly SameSite=Strict cookie, honoured only with the `X-Tupac-UI` header (CSRF); key-based sessions die with the key |
| 2026-11-30 | Phase 5: TupacBar talks to the API over loopback TCP/HTTPS with an API key in the login Keychain (URLSession cannot use the root-owned Unix socket); notifications for sandbox errors, node down/up and kill switch |
