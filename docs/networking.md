# Networking, previews and Tailscale

Every sandbox gets its own isolated network. TUPAC decides what each sandbox may reach, gives
guest web apps private HTTPS URLs, and makes the whole system reachable from your other
devices over Tailscale, without opening ports on the Mac or exposing anything to the internet.

## How it works

```
guest NIC (virtio-net)
   └─ tupac-vmm frame relay ─ socket pair ─ tupacd netstack (gVisor, one per sandbox)
                                               ├─ gateway 192.168.127.1: DHCP, filtering DNS
                                               ├─ egress policy ─► host sockets (allowed flows only)
                                               └─ previews, port-forward and VNC dial in from here
```

- Each sandbox is its own layer-2 island: the guest is `192.168.127.2/24` and its gateway and
  DNS server is `192.168.127.1`. Sandboxes cannot see each other.
- The guest's Ethernet frames go to tupacd, which runs a user-space TCP/IP stack (gVisor
  netstack) per sandbox. Every outbound connection ends there, is checked against the
  sandbox's policy and, if allowed, is opened again from the host. Nothing else leaves.
- Inbound traffic (previews, port-forward, VNC) is dialed from inside the sandbox's own
  network stack. **No host port is ever opened for a sandbox.**
- The same mechanism serves Linux and macOS guests. It needs no root, no `pf` rules and no
  Apple-granted entitlement.

## Profiles

| Profile | Outbound traffic | DNS |
|---|---|---|
| `internet-only` *(default)* | the public internet only | public resolvers (`1.1.1.1`, `9.9.9.9`); answers with private addresses are dropped |
| `isolated` | none | refused |
| `bridge` | everything the Mac can reach, including your LAN | the host's resolvers |

`internet-only` never reaches:

- your LAN and other private ranges (`10/8`, `172.16/12`, `192.168/16`, `fc00::/7`, …);
- the Mac itself, through any of its addresses;
- Tailscale addresses (`100.64/10`) and link-local addresses, including cloud metadata
  endpoints (`169.254.169.254`);
- other sandboxes;
- documentation, benchmark and reserved ranges.

Choose the profile at creation (`--network`) or set a default with `network.default_profile`.
Use `bridge` only for trusted workloads.

## Egress rules

Rules refine a profile per sandbox:

```sh
tupac sandbox create --image python:3.12 --allow pypi.org --allow files.pythonhosted.org --log-connections
tupac sandbox egress dev                                  # show the rules
tupac sandbox egress dev --allow '*.github.com' --allow api.example.com:443
tupac sandbox egress dev --deny 203.0.113.0/24            # replace the rules, live
tupac sandbox egress dev --clear                          # back to the plain profile
tupac events --type net.flow                              # denied flows; all flows with --log-connections
```

A rule is a CIDR (`10.1.2.0/24`), an IP, a domain (`pypi.org`) or a wildcard domain
(`*.github.com`, subdomains only), optionally followed by a port (`api.example.com:443`,
`[2001:db8::1]:443`). Changes apply immediately to running sandboxes, without a restart.

How a connection is decided, in order:

1. Addresses that are never valid destinations are always denied: `0.0.0.0/8`, loopback,
   multicast, broadcast, `::` and `::1`.
2. The Mac's own addresses are always denied.
3. `isolated` denies everything.
4. A matching **deny** rule denies. Deny always wins.
5. If there are **allow** rules, only matching destinations are allowed (an allowlist).
6. `internet-only` denies non-public addresses. A domain rule never opens a private address,
   but an explicit CIDR or IP rule does: for example an internal package mirror.
7. Anything left is allowed.

Domain rules match the addresses the guest resolved through the gateway's DNS. With an
allowlist made only of domains, DNS refuses every other name, so the guest fails fast instead
of timing out. IPv4-mapped and NAT64 IPv6 addresses are checked as the IPv4 address they
carry.

### Kill switch

```sh
tupac panic                    # freeze: no new sandboxes, all egress cut, every VM paused
tupac panic --mode stop        # ... and every VM shut down (or --mode kill: powered off)
tupac panic --release          # re-arm
```

The kill switch cuts egress first and closes open connections, then acts on the VMs. In a
cluster it is relayed to every node.

## Previews: HTTPS URLs for guest apps

```sh
tupac sandbox create --image node:22 --name web --preview 3000
tupac sandbox preview create web 8080 --access tailnet    # or add one later
tupac sandbox ports web                                   # what is listening inside the guest
tupac sandbox preview open web 3000                       # opens the browser, signed in
tupac sandbox preview ls web
tupac sandbox preview rm web 8080
```

A preview gets `https://<port>-<sandbox id>.tupac.internal`. The URL without a port prefix
points to the sandbox's lowest-port preview. The app must listen on `0.0.0.0` or `::`: an app
bound only to `127.0.0.1` cannot be reached, and `ports` flags such listeners.

Access modes:

| Access | Who gets in |
|---|---|
| `private` *(default)* | an API key with `sandbox:read` (`Authorization: Bearer`); a tailnet identity mapped in `tailscale.identities`; or a browser session started from a single-use link (`preview open`, valid 5 minutes; the session lasts `preview.session_ttl`, 12 h) |
| `tailnet` | anyone connecting over your tailnet, or from the Mac itself |
| `public` | anyone who can reach TUPAC's preview listener, without authentication; creating one needs the `admin` scope |

Even `public` previews are served only on TUPAC's own listeners (loopback and the tailnet by
default). Nothing is published to the internet.

TUPAC removes its own credentials (API keys, session cookies) before requests reach the guest.
WebSockets and server-sent events pass through. A sleeping sandbox wakes on the first request,
unless it was created with `--no-wake`.

### Certificates and DNS (`[preview] mode`)

| Mode | URLs | Certificates | Client setup |
|---|---|---|---|
| `internal-ca` *(default)* | `*.tupac.internal` | TUPAC's own CA | install the CA once per device; DNS as below |
| `acme` | `*.<your domain>` | Let's Encrypt wildcard via DNS-01 (Cloudflare) | a public wildcard DNS record pointing to TUPAC's tailnet address |
| `tailnet-path` | `https://<node>.<tailnet>.ts.net/preview/<id>/<port>/` | Tailscale HTTPS certificates | none (apps that assume they live at `/` may break) |

**internal-ca.** TUPAC creates a root CA that is X.509 *name-constrained*: it can only sign
names under the preview base domain and loopback or Tailscale addresses, so it cannot be used to
impersonate any other website. Trust it on each device:

```sh
tupac ca show                                     # on the Mac: certificate and SHA-256 fingerprint
tupac ca install                                  # on the Mac, or from another device with --host
tupac --host https://<tupac tailnet IP>:7443 ca install --fingerprint <fingerprint>
```

`ca install` adds the CA to the login keychain (`--system` for all users, with `sudo`).

tupacd answers DNS for `*.tupac.internal` on `127.0.0.1:53535` and on its tailnet address,
port 53:

- On the Mac, `sudo tupac init --system` writes `/etc/resolver/tupac.internal`. With the
  per-user setup, create it yourself:
  `printf 'nameserver 127.0.0.1\nport 53535\n' | sudo tee /etc/resolver/tupac.internal`
- On other devices, use Tailscale split DNS: in the Tailscale admin console, open *DNS*, add a
  custom nameserver with TUPAC's 100.x address and restrict it to the domain `tupac.internal`.

**acme.** Set `preview.base_domain` to a domain you control, `preview.acme.email`, and export a
Cloudflare API token with DNS edit rights in `CLOUDFLARE_API_TOKEN` (the variable name is
`preview.acme.token_env`). Point a wildcard record `*.<base_domain>` at TUPAC's tailnet
addresses: the name resolves publicly, but only tailnet devices can connect.

## Port-forward and VNC

```sh
tupac sandbox port-forward dev 5432           # localhost:5432 -> guest port 5432
tupac sandbox port-forward dev 8000:3000 9229 # several, with different local ports
tupac sandbox vnc mac1                        # macOS: opens Screen Sharing on a local tunnel
```

Both tunnel TCP over the API's WebSocket, so they work wherever the API is reachable,
including from other devices and through a cluster controller. VNC connects to the guest's own
Screen Sharing service, which `tupac image seal` turns on. Log in with a guest macOS account
(`admin`/`admin` on the Cirrus Labs base images).

## Tailscale

Tailscale makes TUPAC reachable from your laptop, phone or CI without exposing anything
publicly. Choose how in `[tailscale] mode`:

- **`tsnet`** *(default)*: tupacd joins your tailnet as its own device (hostname `tupac`). In
  the Tailscale admin console, create an auth key tagged `tag:tupac`, then:

  ```sh
  echo tskey-auth-… | sudo tupac init --system --tailscale-authkey -
  ```

  The key is used once for the first login and then deleted. The device identity is kept in
  `<storage>/tupac/state/tsnet`.
- **`host`**: use the Mac's own Tailscale app and its 100.x address.
- **`off`**: local access only.

Listeners written as `tailscale:<port>` bind on the tailnet as soon as it is up. By default the
API is on `tailscale:7443`, previews on `tailscale:443` and preview DNS on `tailscale:53`.
[`deploy/tailscale/acl.hujson`](../deploy/tailscale/acl.hujson) is a sample access policy to
merge into yours.

Map tailnet users and tags to scopes, so that they need no API key:

```toml
[tailscale.identities]
"alice@example.com" = ["admin"]
"tag:ci" = ["sandbox:read", "sandbox:write", "sandbox:exec"]
```

From another device on the tailnet:

```sh
tupac --host https://<tupac tailnet IP>:7443 ca install
export TUPAC_HOST=https://api.tupac.internal:7443
tupac sandbox ls                 # as a mapped identity, or with --token / TUPAC_TOKEN
```

## NAT mode

`network.mode = "nat"` hands guests to Apple's built-in NAT instead of TUPAC's network stack.
Only `bridge` and `isolated` work there: no egress rules, no filtering DNS, no previews. It
exists for troubleshooting, and `tupac doctor` warns about it.
