# API

Everything TUPAC does goes through the API that `tupacd` serves: the CLI, the web dashboard,
TupacBar and your own programs use the same endpoints.

- **Contract:** OpenAPI 3.1 in [`api/openapi/tupac.v1.yaml`](../api/openapi/tupac.v1.yaml),
  also served by every daemon at `GET /v1/openapi.yaml`.
- **Go SDK:** [`pkg/client`](../pkg/client), with wire types in [`pkg/types`](../pkg/types).
- **Styles:** JSON over HTTP for requests; NDJSON for streamed exec output; WebSocket for
  interactive exec, port-forward and VNC; server-sent events for the event stream.

## Endpoints and listeners

`server.listen` in the [configuration](configuration.md) lists where tupacd listens:

| Listener | Default | Notes |
|---|---|---|
| Unix socket | `unix:///var/tupac/run/tupacd.sock` (per-user setup: `/tmp/tupac-<uid>/tupacd.sock`) | local clients |
| Loopback TCP | `127.0.0.1:7443` | plain HTTP is accepted on loopback only |
| Tailscale | `tailscale:7443` | HTTPS with TUPAC's certificates, reachable from your tailnet |

Any other address needs `server.tls_cert` and `server.tls_key`, and `0.0.0.0` is always
refused: TUPAC is never meant to listen on every interface.

Clients pick an endpoint with `--host` or `TUPAC_HOST` (`unix:///path.sock`,
`http://127.0.0.1:7443`, `https://api.tupac.internal:7443`), and a key with `--token` or
`TUPAC_TOKEN`. The CLI also reads a key from `~/.config/tupac/credentials`.

## Authentication

Send an API key as a bearer token on every request:

```
Authorization: Bearer tpc_<id>_<secret>
```

Two kinds of callers need no key:

- a process on the Mac that connects to the **Unix socket** as the daemon's user or as root
  is a local administrator;
- a **tailnet identity** (user or tag) mapped to scopes in `tailscale.identities` (see
  [networking.md](networking.md#tailscale)).

TUPAC stores only a keyed hash of each key (HMAC-SHA256 with a per-installation secret), so the
database alone cannot be used to forge or recover keys. A key is shown once, at creation.

### Creating keys

```sh
sudo tupac key create --name me --scope admin --save      # your admin key, saved to ~/.config/tupac/credentials
tupac key create --name ci --scope sandbox:write --scope sandbox:exec --ttl 720h
tupac key ls
tupac key revoke key_…
```

### Scopes

| Scope | Allows |
|---|---|
| `sandbox:read` | list and inspect sandboxes, stats, logs, ports, previews, snapshots; the event stream |
| `sandbox:write` | create, change, start, stop, sleep, wake and delete sandboxes |
| `sandbox:exec` | exec (including interactive), background processes, port-forward, VNC |
| `files:read`, `files:write` | read, or write, files in sandboxes |
| `snapshot:write` | create, restore and delete snapshots |
| `preview:write` | create and delete previews |
| `image:read`, `image:write` | list images; pull, seal, delete and prune them |
| `node:read`, `node:admin` | see capacity and cluster nodes; join tokens, drain, uncordon, remove |
| `key:admin` | create, list and revoke API keys |
| `admin` | everything, including the kill switch, metrics and public previews |

### Selectors: one key per agent

A selector confines a key to the sandboxes that carry certain labels. Sandboxes the key creates
get those labels automatically, every other sandbox is invisible to it (`404`), and it can only
create keys that are at least as restricted. This is the way to give each AI agent or CI job
its own corner of the Mac:

```sh
tupac key create --name agent-7 --selector owner=agent-7 \
  --scope sandbox:write --scope sandbox:exec --scope files:read --scope files:write
```

## Using the API with curl

```sh
T=$(cat ~/.config/tupac/credentials); H="Authorization: Bearer $T"; API=http://127.0.0.1:7443

# Create and wait until it runs. Without capacity: 429, or queue with "scheduling":{"onCapacity":"queue"}
curl -sH "$H" -H 'Idempotency-Key: job-42' "$API/v1/sandboxes?wait=running" \
  -d '{"image":"ubuntu:24.04","name":"job-42","resources":{"cpu":2,"memoryMiB":2048}}'

# Exec: buffered JSON result, or streamed NDJSON frames (base64 data)
curl -sH "$H" "$API/v1/sandboxes/job-42/exec" -d '{"command":"uname -a"}'
curl -sNH "$H" -H 'Accept: application/x-ndjson' "$API/v1/sandboxes/job-42/exec" -d '{"cmd":["ls","-la","/"]}'

# Files: upload, download, list a directory, download a directory as tar
curl -sH "$H" --data-binary @main.py "$API/v1/sandboxes/job-42/files?path=/work/main.py"
curl -sH "$H" "$API/v1/sandboxes/job-42/files?path=/work/main.py"
curl -sH "$H" "$API/v1/sandboxes/job-42/files?path=/work"
curl -sH "$H" -H 'Accept: application/x-tar' "$API/v1/sandboxes/job-42/files?path=/work" > work.tar

# Background process
curl -sH "$H" "$API/v1/sandboxes/job-42/processes" -d '{"command":"python3 -m http.server 8000"}'

# Snapshot, fork, restore
curl -sH "$H" "$API/v1/sandboxes/job-42/snapshot" -d '{"name":"before-tests"}'
curl -sH "$H" "$API/v1/sandboxes?wait=running" -d '{"source":{"snapshot":"snp-…"},"name":"fork"}'
curl -sH "$H" "$API/v1/sandboxes/job-42/restore" -d '{"snapshotId":"snp-…","start":true}'

# Previews and live egress rules
curl -sH "$H" "$API/v1/sandboxes/job-42/previews" -d '{"port":8000}'
curl -sH "$H" -X PATCH "$API/v1/sandboxes/job-42" \
  -d '{"network":{"egress":{"allow":["pypi.org","files.pythonhosted.org:443"]}}}'

# Events (server-sent events; resume with Last-Event-ID)
curl -sNH "$H" "$API/v1/events?type=sandbox."

# Delete and wait until it is gone
curl -sH "$H" -X DELETE "$API/v1/sandboxes/job-42?wait=true"
```

Lifecycle calls are asynchronous: they return the sandbox at once, and `?wait=<state>` makes
the call return only when that state is reached.

`Idempotency-Key` makes create calls safe to retry: within 24 hours, the same key and body
return the first response again. The same key with a different body is refused
(`422 idempotency/key-reuse`).

## WebSockets

| Endpoint | Purpose |
|---|---|
| `GET /v1/sandboxes/{id}/exec/ws?cmd=bash&tty=true&rows=40&cols=120` | interactive exec |
| `GET /v1/sandboxes/{id}/port-forward/ws?port=N` | raw TCP tunnel to a guest port |
| `GET /v1/sandboxes/{id}/vnc/ws` | the macOS guest's Screen Sharing (subprotocol `binary` for noVNC) |

Interactive exec uses binary messages whose first byte is the channel: `0` stdin, `1` stdout,
`2` stderr, `3` control JSON (`resize`, `signal` and `eof` from the client; `exit` from the
server). `tupac sandbox ssh` is built on it.

## Go SDK

```go
import (
	"github.com/swissmarley/tupac/pkg/client"
	"github.com/swissmarley/tupac/pkg/types"
)

c, err := client.New("unix:///var/tupac/run/tupacd.sock", "") // or an https:// URL and an API key
sb, err := c.CreateSandbox(ctx, types.CreateSandboxRequest{Image: "ubuntu:24.04"}, client.Wait("running"))
if client.IsType(err, "capacity/macos-slots-exhausted") {
	// retry later, or queue
}
res, err := c.Exec(ctx, sb.ID, types.ExecRequest{Command: "echo hello"})
```

The client covers the whole API: sandboxes, exec and interactive exec, processes, files,
snapshots, images, previews, egress rules, port-forward (`PortForward` returns a `net.Conn`),
VNC, keys, nodes, events and the kill switch.

## Events

`GET /v1/events` streams server-sent events. Each event has a sequence number, so a client
that reconnects with `Last-Event-ID` (or `tupac events --since N`) misses nothing. Filter by
type prefix with `?type=`.

| Type | When |
|---|---|
| `sandbox.<state>` | every state change (`sandbox.running`, `sandbox.error`, …) |
| `sandbox.restart` | the [restart policy](sandboxes.md#restart-policy) restarts a sandbox |
| `pool.claimed` | a create took over a [warm-pool](configuration.md#warm-pools) member |
| `snapshot.created`, `.restored`, `.deleted` | snapshots |
| `preview.created`, `.deleted` | previews |
| `sandbox.egress.updated` | egress rules changed |
| `net.flow` | a denied outbound flow, or any flow with `logConnections` |
| `exec.started`, `exec.exited` | commands |
| `image.pull`, `image.pull.succeeded`, `image.seal` | images |
| `image.removed` | the image cache policy or a prune removed an unused image |
| `node.joined`, `.up`, `.down`, `.removed` | cluster nodes |
| `killswitch.engaged`, `killswitch.released` | the kill switch |
| `audit.*` | key and administrative actions |

Events are kept for 30 days.

## Errors

Errors are [RFC 9457](https://www.rfc-editor.org/rfc/rfc9457) problem documents
(`application/problem+json`) with stable `type` URIs under `https://tupac.dev/problems/`:

| Type | Status | Meaning |
|---|---|---|
| `capacity/memory-exhausted` | 429 | not enough unreserved memory |
| `capacity/cpu-exhausted` | 429 | vCPU budget used up |
| `capacity/macos-slots-exhausted` | 429 | two macOS VMs already run (`Retry-After` and `slots` included) |
| `capacity/foreign-macos-vm` | 429 | macOS VMs of other apps hold the slots |
| `capacity/cluster-exhausted` | 429 | no node of the cluster has room |
| `capacity/admissions-frozen` | 503 | the kill switch is engaged |
| `storage/insufficient-space` | 507 | not enough free disk |
| `scheduling/no-capable-node` | 422 | no node can run this kind of sandbox |
| `state/invalid-transition` | 409 | the sandbox is not in a state that allows this |
| `resource/name-taken` | 409 | another sandbox already has this name |
| `image/in-use` | 409 | a sandbox, a snapshot or a warm pool uses the image |
| `validation/invalid-spec` | 422 | the request is invalid; `detail` says why |
| `idempotency/key-reuse` | 422 | an `Idempotency-Key` reused with a different request |
| `resource/not-found` | 404 | no such sandbox, snapshot, image, … (or not visible to this key) |

Clients should branch on `type`, never on the message text. A queued sandbox that waits longer
than its `scheduling.queueTimeout` is dropped, with `scheduling/queue-timeout` as its
`stateReason`.

## Limits and metrics

- Each key may send `server.rate_limit` requests per second (50 by default; `0` is unlimited).
- `GET /v1/metrics` exposes Prometheus metrics (`admin` scope).
- `GET /v1/health` needs no key and reports liveness; `GET /v1/info` reports the version, the
  features and the caller's own scopes to any authenticated caller.
