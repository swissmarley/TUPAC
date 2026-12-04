# Cluster: more Macs, more capacity

Apple allows two macOS VMs per Mac, so you scale TUPAC by adding Macs. One tupacd is the
**controller**; every other Mac runs tupacd as a **worker**. Clients (CLI, SDK, dashboard,
TupacBar) only ever talk to the controller, which places sandboxes on the right Mac and forwards
every request to it.

```
            clients (CLI, SDK, dashboard, TupacBar)
                         │  HTTPS, API keys or tailnet identity
                ┌────────▼────────┐
                │   controller    │  API, previews, dashboard; runs sandboxes too
                └──┬──────────▲───┘
   data plane      │          │  session: gRPC over mutual TLS,
   (API over mTLS, │          │  opened by the worker (heartbeats, events)
    port 7445)     ▼          │  port 7444
                ┌─────────────┴───┐
                │     worker      │  runs sandboxes
                └─────────────────┘
```

## Setting up (with Tailscale)

1. **On every Mac**, install TUPAC and initialize it as a system service (see
   [operations.md](operations.md#running-247-as-a-system-service)). Give each Mac its own
   `[tailscale] hostname` (for example `tupac` for the controller, `tupac-mini2` for a worker)
   and a Tailscale auth key tagged `tag:tupac` (controller) or `tag:tupac-worker` (workers):

   ```sh
   echo tskey-auth-… | sudo tupac init --system --tailscale-authkey -
   ```

   Merge [`deploy/tailscale/acl.hujson`](../deploy/tailscale/acl.hujson) into your tailnet
   policy: it lets workers reach the controller's cluster port and the controller reach the
   workers' data-plane port.
2. **On the controller**, start tupacd and create a join token:

   ```sh
   tupac node token            # single-use, valid 1 hour (--ttl up to 168h)
   ```
3. **On each worker**, join and restart tupacd:

   ```sh
   sudo tupac node join --token tpj1.…
   sudo launchctl kickstart -k system/dev.tupac.tupacd
   ```
4. **Check** from the controller:

   ```sh
   tupac node ls               # every Mac, its state, macOS slots and memory
   ```

Keep the same `[preview] base_domain` on every Mac: preview URLs are served by the controller.

Without Tailscale, use `host:port` listeners on a trusted network: `cluster.listen` on the
controller, `cluster.worker_listen` on workers, and `cluster.advertise =
"https://<worker>:7445"` so the controller knows how to reach each worker.

## How it works

**Joining.** The join token carries the controller's cluster endpoints and the SHA-256
fingerprint of the cluster CA. The worker checks it is talking to that controller before it
sends anything, then receives a certificate (`spiffe://tupac/node/<id>`) valid for 24 hours,
which it renews over its session.

**Session.** Each worker keeps a gRPC session open to the controller, so workers behind NAT and
controller restarts are fine. Every 5 seconds it reports its capacity, macOS slots, sandboxes,
previews, snapshots and cached images, and it forwards its events, which appear in the
controller's event stream with `actor = node:<id>`.

**Data plane.** Every request for a sandbox on a worker (exec and its WebSockets, files, logs,
snapshots, previews, port-forward, VNC) is forwarded unchanged to that worker's API over mutual
TLS. The worker accepts only the controller's certificate there.

**Placement.** For a new sandbox the controller picks a node in this order:

1. nodes that can run it (macOS or Linux support), honoring a `scheduling.node` pin
   (`tupac sandbox create --node mini2`);
2. nodes with a free macOS slot (for macOS) and enough memory;
3. the best score: the image already cached, then the most free memory, then the fewest
   sandboxes.

If the chosen node lacks the image, it pulls it first. When no node has room, the request fails
with `429 capacity/cluster-exhausted`, or waits on the best node with `--queue`.

## Operating a cluster

```sh
tupac node ls
tupac node drain mini2 [--sleep]   # stop placing sandboxes there (--sleep: also sleep its sandboxes)
tupac node uncordon mini2          # schedulable again
tupac node rm mini2                # remove a drained, empty node (--force: even if not)
tupac node leave                   # on a worker: forget its cluster identity
tupac sandbox ls                   # sandboxes of every node; the API filters with ?node=<id>
tupac panic                        # the kill switch is relayed to every node
```

**Losing a node.** After 30 seconds without heartbeats a node is `down`. Its sandboxes are
listed as `unknown`, with their last known state in `stateReason`, and requests for them fail
with 502 or 503. Nothing is rescheduled elsewhere: VMs keep state on their own Mac's disk, and
may well still be running. When the worker comes back, it re-adopts its VMs and the node is
`ready` again.

**Upgrades.** Upgrade workers one at a time: drain, upgrade, restart, uncordon. Running VMs
survive a tupacd restart (see [operations.md](operations.md#upgrading)).
