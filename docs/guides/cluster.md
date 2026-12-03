# Cluster, dashboard and TupacBar (Phase 5)

## Multi-node: more Macs, more macOS VMs

Apple allows two concurrent macOS VMs per Mac, so capacity scales by adding Macs. One tupacd
is the **controller** (it keeps serving the API, previews and the dashboard, and by default runs
sandboxes too); every other Mac runs tupacd as a **worker**. Clients always talk to the
controller.

```
          clients (CLI, SDK, dashboard, TupacBar)
                       │ HTTPS / API keys / tailnet identity
              ┌────────▼────────┐  Session (gRPC, mTLS, worker-initiated) :7444
              │   controller    │◀───────────────────────────────┐
              │ API · previews  │  data plane: API over mTLS :7445│
              └────────┬────────┘────────────────────────────┐   │
                       │ local VMs                           ▼   │
                                                       ┌──────────┴─┐
                                                       │   worker   │ local VMs
                                                       └────────────┘
```

- **Join:** `tupac node token` on the controller prints a single-use token (default 1 h). It
  embeds the controller's cluster endpoints and the SHA-256 fingerprint of the cluster CA, so
  `sudo tupac node join --token tpj1.…` on the new Mac verifies it is talking to the right
  controller before sending anything. The worker gets a 24-hour certificate
  (`spiffe://tupac/node/<id>`) that it renews over its session; restart tupacd afterwards.
- **Session:** the worker connects to the controller (so NAT and controller restarts are fine),
  sends a heartbeat every 5 s with its capacity, macOS slots, sandboxes, previews, snapshots
  and cached images, and forwards its events (they appear in the controller's event stream
  with `actor = node:<id>`).
- **Data plane:** every request for a sandbox on a worker — exec (including WebSockets), files,
  logs, snapshots, previews, port-forward, VNC — is forwarded verbatim to the worker's API over
  mutual TLS. Only the controller's certificate is accepted there.
- **Placement:** driver/OS support → `scheduling.node` pin → free macOS slots and memory; the
  score prefers the node that already has the image, then free memory, then fewer sandboxes.
  An image missing on the chosen node is pulled there first. With `scheduling.onCapacity =
  queue` the sandbox waits on the best capable node; otherwise a full cluster answers `429
  capacity/cluster-exhausted`.
- **Node loss:** after 30 s without heartbeats a node is `down`; its sandboxes are listed as
  `unknown` (last state in `stateReason`) and requests for them fail with 502/503 — nothing is
  rescheduled (VMs are stateful and may still be running). When the worker comes back it
  re-adopts its VMs and the node is `ready` again.
- **Drain:** `tupac node drain <node> [--sleep]` stops placements (and optionally sleeps its
  sandboxes); `tupac node uncordon` reverts; `tupac node rm` removes an empty, drained node.
- **Kill switch:** `tupac panic` on the controller is relayed to every worker.

### Setup with Tailscale (recommended)

1. On every Mac: `sudo tupac init --system --storage-root /Volumes/TupacData`, then set a
   distinct `[tailscale] hostname` (e.g. `tupac`, `tupac-mini2`) and an auth key tagged
   `tag:tupac` (controller) or `tag:tupac-worker` (workers): `echo tskey-… | sudo tupac init
   --system --tailscale-authkey -`. Merge `deploy/tailscale/acl.hujson` into your policy.
2. Start tupacd on the controller; `tupac node token`.
3. On each worker: `sudo tupac node join --token tpj1.…`, then restart tupacd.
4. `tupac node ls` shows every Mac, its macOS slots and memory.

Defaults: controller `cluster.listen = ["tailscale:7444"]`, workers
`cluster.worker_listen = ["tailscale:7445"]`. Without Tailscale use `host:port` listeners on a
trusted network and `cluster.advertise = "https://<worker>:7445"` on workers. Keep the same
`[preview] base_domain` everywhere (preview URLs are served by the controller).

## Web dashboard

`tupac dashboard` opens `http://127.0.0.1:7443/ui/` (or your `--host`) already signed in: it asks
the API for a single-use token (valid 2 minutes, carried in the URL fragment, never sent to
servers or logs) which the page exchanges for an HttpOnly, SameSite=Strict session cookie
(12 h). Every cookie-authenticated request must also carry the `X-Tupac-UI` header, so other
sites cannot drive the API through your browser. From other devices you can also sign in with
an API key; revoking the key ends its sessions immediately.

It shows live node telemetry (macOS slots, memory, vCPU, disk, memory pressure), all sandboxes
across the cluster with lifecycle actions, per-sandbox details (guest stats, previews with
one-click login, live egress rules, exec, logs), a create form (node pinning, queueing,
previews), the activity feed, and the kill switch (admin only, with confirmation). The page
loads no third-party code and runs under a strict Content-Security-Policy.

## TupacBar (menu bar app)

`make bar` builds `bin/TupacBar.app` (ad-hoc signed; macOS 15+). It shows connection and
cluster health in the menu bar icon, per-node macOS slots and memory, every sandbox with quick
actions (open preview, sleep/start/stop, copy ID or shell command), *Open Dashboard*, and the
kill switch (with a confirmation dialog), and posts notifications when a sandbox fails, a node
goes down or comes back, or the kill switch is engaged.

Settings: API endpoint (default `http://127.0.0.1:7443`) and an API key stored in the login
Keychain (`tupac key create --name tupacbar --scope admin`); without one it falls back to
`~/.config/tupac/credentials` and `$TUPAC_TOKEN`. *Open at login* registers it as a login item.

## Phase 5 checks on the Macs

1. `make build bar` on macOS 15: tupac-vmm, TupacBar.app and `swift test` (TupacBar model tests).
2. Dashboard: `tupac dashboard` opens signed in; create, sleep, wake and delete a sandbox; the
   activity feed updates live; engage and release the kill switch.
3. TupacBar: icon state changes when the kill switch is engaged or tupacd is stopped;
   notifications appear (allow them on first launch); *Open preview* signs Safari in.
4. Two Macs: join the second one; `tupac node ls` shows both `ready`.
5. Exit criterion: create four macOS sandboxes from the controller — two land on each Mac, the
   fifth answers 429 (or queues with `--queue`).
6. On a worker sandbox: `tupac sandbox exec/ssh/cp`, `preview open`, `port-forward`, `vnc` via
   the controller.
7. Unplug the worker's network: within ~30 s it is `down` and its sandboxes `unknown`; reconnect
   and everything resumes without restarting VMs. Reboot the worker: VMs are re-adopted or
   reported as crashed, and the node returns to `ready`.
8. `tupac node drain`/`uncordon` on the worker; `tupac panic` freezes both Macs.
