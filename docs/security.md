# Security model

TUPAC exists to run code you do not fully trust (AI agents, third-party builds, experiments) on
a Mac you do trust. This page describes what protects what, and how to harden a host. To report
a vulnerability, see [SECURITY.md](../SECURITY.md).

## Trust zones

| Zone | Contains | Trust |
|---|---|---|
| Host | tupacd, tupac-vmm, the storage volume | trusted |
| Guests | everything inside a sandbox: the agent and the user's code | **hostile** |
| Clients | CLI, SDK, dashboard, TupacBar with an API key or a tailnet identity | authenticated, limited by scopes |
| Networks | your LAN, the internet | untrusted |

## Isolation between guest and host

- **Hardware virtualization.** Every sandbox, Linux or macOS, is a full virtual machine under
  Apple's Virtualization.framework, not a container sharing the host kernel.
- **One process per VM.** Each VM runs in its own `tupac-vmm` process. A crash affects only
  that VM.
- **Minimal devices.** A sandbox gets a disk, a network card, a vsock channel, a serial
  console, an entropy source and a memory balloon. Shared directories, Rosetta and (for macOS)
  graphics are added only when asked for or needed.
- **The host talks to the guest, never the reverse.** Control goes through vsock connections
  that the host opens to the guest agent. No host-side vsock listener is exposed to guests.
- **Guest output is untrusted input.** Exec output, file listings, port lists and stats from
  the agent are size-limited and validated on the host.
- **Host directories are opt-in.** A sandbox can mount a host directory only under
  `storage.allowed_mount_roots` (empty by default); symlinks are resolved before the check.

## Network isolation

- Every sandbox is its own layer-2 network. Sandboxes cannot reach each other.
- All guest traffic goes through TUPAC's per-sandbox network stack, which enforces the
  sandbox's profile and rules (see [networking.md](networking.md)). The default,
  `internet-only`, blocks your LAN, the Mac itself, the tailnet, link-local and cloud metadata
  addresses, also when a public domain resolves to a private address (DNS rebinding).
- The Mac's own addresses, and with them the TUPAC API, are unreachable from every sandbox,
  whatever its profile.
- Previews, port-forward and VNC are dialed from inside the sandbox's network. No host port is
  ever opened for a sandbox.
- The kill switch (`tupac panic`) cuts all egress at once, then freezes or stops every VM.

## API access

- **Listeners.** By default tupacd listens on a Unix socket, on loopback and on the tailnet.
  Other TCP addresses need TLS, and `0.0.0.0`/`::` are always refused.
- **Keys.** API keys (`tpc_<id>_<secret>`) are stored only as HMAC-SHA256 hashes keyed with a
  per-installation secret (`state/pepper`). Keys can expire (`--ttl`) and be revoked at once.
- **Least privilege.** Each key has scopes, and optionally a label selector that confines it
  to its own sandboxes. A key can only create keys that are at most as powerful as itself.
- **Local administrators.** A process on the Mac that connects to the Unix socket as the
  daemon's user or as root is trusted without a key. TUPAC checks the peer's user ID; other
  local users need a key like any remote client.
- **Tailnet identities.** Tailscale users and tags can be mapped to scopes. TUPAC identifies
  them with Tailscale's `WhoIs`, which cannot be spoofed from inside the tailnet.
- **Rate limiting.** Each key is limited to `server.rate_limit` requests per second.
- **Audit.** Key creation and revocation, kill switch use, dashboard sign-ins, sandbox
  creation and cluster changes produce `audit.*` events. Exec events record only the program
  name, never its arguments or environment.

## Browsers

- **Previews** strip TUPAC's credentials before requests reach the guest, so a malicious guest
  app cannot steal API keys or session cookies.
- **One-time links** for previews and the dashboard are single-use and short-lived. Dashboard
  tokens travel in the URL fragment, which never reaches servers or logs.
- **Sessions** use `HttpOnly`, `SameSite=Strict` cookies. Dashboard API calls must also carry
  an `X-Tupac-UI` header, which other websites cannot add.
- **The dashboard** loads no third-party code and runs under a strict Content-Security-Policy.

## Certificates

- The preview CA is **name-constrained** (X.509 Name Constraints) to the preview base domain and
  to loopback and Tailscale addresses. Even if its key leaked, it could not sign a certificate
  for any other website.
- `tupac ca install` shows the CA's SHA-256 fingerprint so you can compare it with
  `tupac ca show` on the Mac before trusting it.

## Cluster

- Workers join with a single-use, expiring token that pins the cluster CA's fingerprint, so a
  worker cannot be tricked into joining another controller.
- Node certificates last 24 hours and are renewed over the session.
- All controller-worker traffic is mutual TLS. A worker's API accepts only the controller's
  certificate.

## Hardening checklist

- [ ] Run TUPAC as the `_tupac` service account (`sudo tupac init --system --service-account`).
- [ ] Keep `network.default_profile = "internet-only"` (or `isolated`) and `network.mode =
      "netstack"`. Use `bridge` only for trusted workloads.
- [ ] Give each agent or CI job its own key with only the scopes it needs, a selector and a
      TTL. Do not hand out `admin`.
- [ ] Prefer Tailscale for remote access, with an ACL based on
      [`deploy/tailscale/acl.hujson`](../deploy/tailscale/acl.hujson). Do not expose TUPAC's
      ports to the internet.
- [ ] Leave `storage.allowed_mount_roots` empty unless you need host directories, and never
      list your home directory.
- [ ] Do not sign the host into iCloud (`tupac doctor`, `accounts.icloud`), and use the Mac for
      TUPAC only.
- [ ] Decide about FileVault knowingly (see [operations.md](operations.md#preparing-the-mac)).
- [ ] Keep macOS and TUPAC up to date; read `tupac doctor` after every update.
- [ ] Back up `<storage>/tupac/state`, which holds the key-hashing secret and the CAs, and
      protect the backup like a password.

## Known limits

- Virtualization.framework is the isolation boundary. A vulnerability in it, or in the
  Apple Silicon hypervisor, could let a guest escape. Keep macOS updated.
- `bridge` sandboxes can reach everything the Mac can reach.
- `public` previews are reachable without authentication by anyone who can reach TUPAC's
  preview listener.
- The macOS license allows two macOS VMs per Mac and is not meant for hosting third parties'
  workloads on your Macs. TUPAC is a private cloud, not a multi-tenant service.
