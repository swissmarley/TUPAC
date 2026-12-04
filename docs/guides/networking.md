# Networking, previews and Tailscale (Phase 4)

This guide covers sandbox network isolation, HTTPS preview URLs, port-forwarding, VNC and
remote access over Tailscale, and ends with the checks to run on the Mac to validate Phase 4.
Design background: RFC 0001 §8 and the Phase 4 entries of its decision log.

## How it works

```
guest NIC (virtio-net) ─ VZFileHandleNetworkDeviceAttachment
   └─ tupac-vmm frame relay ─ vnet.sock ⇄ net.sock ─ tupacd netstack (gVisor, one per sandbox)
                                                        ├─ gateway 192.168.127.1: DNS (filtering), DHCP
                                                        ├─ egress policy → host sockets (allowed flows only)
                                                        └─ preview proxy / port-forward / VNC dial in
```

Every sandbox is its own L2 island with the guest at `192.168.127.2/24`. Outbound TCP/UDP is
terminated in tupacd, checked against the policy and re-originated from the host; nothing else
leaves. Inbound connections (previews, port-forward, VNC) are dialled from inside the sandbox's
network, so **no host port is ever opened for a sandbox**.

## Profiles and egress rules

| Profile | Egress | DNS |
|---|---|---|
| `internet-only` *(default)* | public internet only — never the LAN, the Mac itself, Tailscale (100.64/10), link-local/cloud metadata, or other sandboxes | filtered: private answers stripped |
| `isolated` | none | refused |
| `bridge` | everything the Mac can reach (trusted workloads) | host resolvers |

Rules refine a profile: CIDRs, IPs or domains (`pypi.org`, `*.github.com`), optionally with a
port (`api.example.com:443`). **Deny wins**; an **allow list means "only these"**. A domain rule
matches addresses the guest resolved through the gateway DNS; with a domain-only allowlist, DNS
for any other name is refused. A domain rule never opens a private address in `internet-only`;
an explicit CIDR does (for example an internal package mirror).

```sh
tupac sandbox create --image python:3.12 --allow pypi.org --allow files.pythonhosted.org --log-connections
tupac sandbox egress sbx-…                       # show
tupac sandbox egress sbx-… --deny 203.0.113.0/24  # replace, applied live
tupac events --type net.flow                     # denied flows (and allowed ones with --log-connections)
```

`tupac panic` (kill switch) cuts all egress first — open connections are closed — and then
freezes or stops the VMs.

`network.mode = "nat"` switches back to Apple's NAT (no policy, only `bridge`/`isolated`); it
exists for debugging and is flagged by `tupac doctor`.

## Previews

```sh
tupac sandbox create --image node:22 --preview 3000      # or later:
tupac sandbox preview create sbx-… 3000 [--access private|tailnet|public]
tupac sandbox ports sbx-…                                # what listens inside the guest
tupac sandbox preview open sbx-… 3000                    # signs the browser in with a one-time link
```

URL: `https://3000-sbx-….tupac.internal` (`https://sbx-….tupac.internal` = lowest-port preview).
The app must listen on `0.0.0.0`/`::`, not only on `127.0.0.1` (`ports` flags loopback-only
listeners).

Access modes:

- **private** (default): an API key with `sandbox:read` (`Authorization: Bearer`), a tailnet
  identity mapped in `tailscale.identities`, or the browser session created by a single-use
  link (`preview open`, `POST …/previews/{id}/link`, valid 5 minutes; the session lasts
  `preview.session_ttl`, 12 h by default).
- **tailnet**: anyone connecting over the tailnet (or from the Mac itself).
- **public**: no authentication; admin scope required to create. Still only reachable on TUPAC's
  listeners — nothing is published to the internet.

TUPAC's credentials are stripped before requests reach the guest; WebSockets and SSE pass
through; a sleeping sandbox is woken by the first request (`lifecycle.wakeOnRequest`, default
true; `--no-wake` to disable).

### TLS and DNS modes (`[preview] mode`)

| Mode | URLs | Certificates | Client setup |
|---|---|---|---|
| `internal-ca` (default) | `*.tupac.internal` | TUPAC CA, name-constrained to the base domain + loopback/Tailscale IPs | `tupac ca install` once per client; split DNS (below) |
| `acme` | `*.<your domain>` | Let's Encrypt wildcard via DNS-01 (Cloudflare token in `CLOUDFLARE_API_TOKEN`) | public A/AAAA wildcard → TUPAC's 100.x / fd7a: address |
| `tailnet-path` | `https://<node>.ts.net/preview/<id>/<port>/` | Tailscale (enable HTTPS in the admin console) | none (apps that assume `/` may break) |

DNS for `internal-ca`: tupacd answers `*.tupac.internal` on `127.0.0.1:53535` and on its tailnet
address port 53.

- On the Mac: `sudo tupac init --system` writes `/etc/resolver/tupac.internal`
  (`nameserver 127.0.0.1`, `port 53535`).
- On other devices: Tailscale admin console → DNS → *Add nameserver → Custom* → TUPAC's 100.x
  address, *Restrict to domain* `tupac.internal` (split DNS).

`tupac ca install` downloads the CA, shows its SHA-256 fingerprint (compare with
`tupac ca show` on the Mac, or pass `--fingerprint`), and adds it to the login keychain
(`--system` for all users). Because of the name constraints, the CA cannot be used to
impersonate any other site.

## Port-forward and VNC

```sh
tupac sandbox port-forward sbx-… 5432 8000:3000   # local 127.0.0.1 ports → guest ports, over the API
tupac sandbox vnc sbx-…                           # macOS guests: opens Screen Sharing on a local tunnel
```

Both are WebSockets (`/port-forward/ws?port=`, `/vnc/ws`, subprotocol `binary` for noVNC).
VNC connects to the guest's own Screen Sharing service (port 5900), which `tupac image seal`
turns on; log in with a macOS account of the guest (`admin`/`admin` on the base images).

## Tailscale (`[tailscale] mode`)

- **tsnet** (default): tupacd joins the tailnet as its own node (hostname `tupac`, tag
  `tag:tupac`). Create a tagged auth key in the admin console, then
  `echo tskey-… | sudo tupac init --system --tailscale-authkey -` — the key is used once and then
  deleted; the node identity lives in `<storage>/tupac/state/tsnet`.
- **host**: uses the Mac's Tailscale app (App Store or standalone) and binds its 100.x address.
- **off**: local only.

Listener specs `tailscale:<port>` bind on the tailnet once it is up. Defaults: API
`tailscale:7443`, previews `tailscale:443`, preview DNS `tailscale:53`. A sample policy is in
`deploy/tailscale/acl.hujson`. Map tailnet identities to scopes without API keys:

```toml
[tailscale.identities]
"alice@example.com" = ["admin"]
"tag:ci" = ["sandbox:read", "sandbox:write", "sandbox:exec"]
```

From another device: `tupac --host https://<100.x address>:7443 ca install`, then
`tupac --host https://api.tupac.internal:7443 sandbox ls` (or with an API key via `--token`).

## Phase 4 checks on the Mac

Run after `make build`, `sudo tupac init --system …` and `tupac up` (or the launchd service).

1. **Swift relay builds and boots**: `swift build -c release` in `swift/`, then create a Linux
   sandbox — `tupac sandbox exec … -- ip addr` shows `192.168.127.2/24`; a macOS sandbox gets the
   same address via DHCP (`ipconfig getifaddr en0`).
2. **Escape matrix** (`internet-only`) — each must fail from inside the guest:
   `curl -m3 http://192.168.1.1` (your router), `curl -m3 http://<Mac LAN IP>:7443`,
   `curl -m3 http://169.254.169.254`, `curl -m3 http://100.100.100.100`,
   `curl -m3 http://[fd7a:115c:a1e0::1]`; while `curl -I https://example.com` succeeds.
   `dig rebind.example A` for a name resolving to `10.x` returns no private answer.
3. **Rules**: `tupac sandbox egress … --allow example.com` → only example.com works; `--clear`
   restores; changes apply without restarting the sandbox.
4. **Kill switch**: `tupac panic` closes a running `curl … --limit-rate 10k` download
   immediately; `tupac panic --release` restores egress.
5. **Previews**: inside a sandbox `python3 -m http.server 8000 --bind 0.0.0.0`; `tupac sandbox
   preview create … 8000`; after `tupac ca install`, `tupac sandbox preview open … 8000` shows the
   listing in Safari without warnings. Sleep the sandbox and reload: it wakes.
6. **Second tailnet device**: with split DNS configured, open the preview URL from an iPhone or
   another laptop (after installing the CA profile) — RFC Phase 4 exit criterion.
7. **Daemon restart**: `tupac down && tupac up` while a sandbox runs a `ping -i 0.2 1.1.1.1`;
   traffic resumes after the restart without restarting the VM.
8. **Sleep with a file-handle NIC**: `tupac sandbox sleep` / `wake` on Linux and macOS; if
   Virtualization.framework refuses to save state with this NIC, `tupac-vmm` logs
   "save/restore not supported" — report it (fallback would be stop/start).
9. **Throughput**: `iperf3 -c <public iperf server>` from a guest, or locally
   `go test ./internal/netstack -bench Throughput -benchtime 20000x` (target ≥ 1 Gbit/s; about
   1 Gbit/s per direction measured on a 4-core Linux CI container).
10. **VNC**: `tupac sandbox vnc <macOS sandbox>` opens Screen Sharing.
