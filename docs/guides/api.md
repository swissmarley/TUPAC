# TUPAC API — quick guide (Phase 3)

The daemon `tupacd` serves a REST / WebSocket / SSE API. The full contract is
[`api/openapi/tupac.v1.yaml`](../../api/openapi/tupac.v1.yaml) (also served at
`GET /v1/openapi.yaml`). A Go SDK lives in [`pkg/client`](../../pkg/client), wire types in
[`pkg/types`](../../pkg/types).

## Running the daemon

```sh
tupac up                         # background, logs in <storage>/tupac/logs/tupacd.log
tupac up --foreground            # in the terminal
tupac down                       # running sandboxes keep running; `up` re-adopts them

# 24/7 on the Mac (LaunchDaemon, starts at boot, runs as _tupac if it exists):
sudo tupac init --system --service-account --storage-root /Volumes/TupacData
sudo tupac service install
sudo tupac key create --name me --scope admin --save   # your admin key -> ~/.config/tupac/credentials
```

Listeners (`server.listen`): a Unix socket (default `/var/tupac/run/tupacd.sock`) and
`127.0.0.1:7443`. Non-loopback addresses require `server.tls_cert`/`tls_key`; `0.0.0.0` is
always refused. Tailscale (tsnet) listeners arrive in Phase 4.

## Authentication

* `Authorization: Bearer tpc_<id>_<secret>` on every listener.
* Without a key, a Unix-socket caller running as the daemon's user (or root) is a local admin.
* Scopes: `sandbox:read|write|exec`, `files:read|write`, `snapshot:write`, `image:read|write`,
  `node:read|admin`, `key:admin`, `admin`.
* A **selector** (`--selector owner=agent-7`) confines a key to sandboxes with those labels:
  its sandboxes get the labels automatically, everything else is invisible (404), and it can
  only mint keys that are at least as restricted. Ideal for one key per AI agent.

```sh
tupac key create --name agent-7 --scope sandbox:write --scope sandbox:exec \
  --scope files:read --scope files:write --selector owner=agent-7
```

## curl examples

```sh
T=$(cat ~/.config/tupac/credentials); H="Authorization: Bearer $T"; API=http://127.0.0.1:7443

# Create and wait until running (429 if no capacity; add "scheduling":{"onCapacity":"queue"} to queue)
curl -sH "$H" -H 'Idempotency-Key: job-42' "$API/v1/sandboxes?wait=running" \
  -d '{"image":"ubuntu:24.04","name":"job-42","resources":{"cpu":2,"memoryMiB":2048},"network":{"profile":"bridge"}}'

# Exec (JSON result) and streaming exec (NDJSON frames with base64 data)
curl -sH "$H" "$API/v1/sandboxes/job-42/exec" -d '{"command":"uname -a"}'
curl -sNH "$H" -H 'Accept: application/x-ndjson' "$API/v1/sandboxes/job-42/exec" -d '{"cmd":["ls","-la","/"]}'

# Files: upload, download, list, tar a directory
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

# Events (SSE; resume with Last-Event-ID)
curl -sNH "$H" "$API/v1/events?type=sandbox."

# Delete
curl -sH "$H" -X DELETE "$API/v1/sandboxes/job-42?wait=true"
```

## Interactive exec (WebSocket)

`GET /v1/sandboxes/{id}/exec/ws?cmd=bash&tty=true&rows=40&cols=120` — binary messages whose
first byte is the channel: `0` stdin, `1` stdout, `2` stderr, `3` control JSON
(`resize`, `signal`, `eof` from the client; `exit` from the server). `tupac sandbox ssh` uses it.

## Go SDK

```go
c, _ := client.New("unix:///var/tupac/run/tupacd.sock", "")
sb, err := c.CreateSandbox(ctx, types.CreateSandboxRequest{Image: "ubuntu:24.04"}, client.Wait("running"))
if client.IsType(err, "capacity/macos-slots-exhausted") { /* retry later or queue */ }
res, _ := c.Exec(ctx, sb.ID, types.ExecRequest{Command: "echo hello"})
```

## Networking and previews

```sh
# ports listening in the guest, previews, one-time login link
curl -s -H "Authorization: Bearer $TOKEN" localhost:7443/v1/sandboxes/$ID/ports
curl -s -H "Authorization: Bearer $TOKEN" -d '{"port":3000}' localhost:7443/v1/sandboxes/$ID/previews
curl -s -H "Authorization: Bearer $TOKEN" -X POST localhost:7443/v1/sandboxes/$ID/previews/$PRV/link
# replace egress rules (applied live)
curl -s -H "Authorization: Bearer $TOKEN" -X PATCH localhost:7443/v1/sandboxes/$ID \
  -d '{"network":{"egress":{"allow":["pypi.org","files.pythonhosted.org:443"]}}}'
# internal CA (no auth)
curl -s localhost:7443/v1/ca.crt
```

`GET /v1/sandboxes/{id}/port-forward/ws?port=N` and `GET /v1/sandboxes/{id}/vnc/ws` are raw TCP
tunnels over WebSocket (binary messages; `sandbox:exec`). SDK: `ListPorts`, `CreatePreview`,
`PreviewLink`, `SetEgress`, `PortForward` (returns a `net.Conn`), `VNC`, `CACert`.
Denied (and, with `logConnections`, allowed) outbound flows arrive as `net.flow` events.
See [`networking.md`](networking.md).

## Nodes (cluster)

`GET /v1/nodes` lists every node with live capacity (the controller's own node included);
`POST /v1/nodes/join-tokens` mints a single-use join token; `POST /v1/nodes/{id}/drain`
(`{"sleep": true}` to also sleep its sandboxes), `/uncordon`, `DELETE /v1/nodes/{id}`.
Sandbox and snapshot requests are routed to the owning node transparently; `GET
/v1/sandboxes?node=<id>` filters by node and `scheduling.node` pins a new sandbox. See
[`cluster.md`](cluster.md).

## Dashboard sessions

`POST /v1/ui/sessions` returns a single-use token and the `/ui/#t=…` path that signs a browser
in (`tupac dashboard`). The dashboard's cookie is only honoured together with the
`X-Tupac-UI: 1` header.

## Errors

RFC 9457 `application/problem+json`; stable `type` URIs, e.g.
`https://tupac.dev/problems/capacity/macos-slots-exhausted` (429 + `Retry-After` + `slots`),
`capacity/memory-exhausted` (429), `capacity/admissions-frozen` (503, kill switch),
`storage/insufficient-space` (507), `state/invalid-transition` (409),
`validation/invalid-spec` (422), `idempotency/key-reuse` (422).
