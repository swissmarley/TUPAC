# Configuration

TUPAC reads one TOML file. `tupac init` writes it with the values you choose; everything you
leave out takes the default shown below.

| Setup | File | Written by |
|---|---|---|
| System service | `/Library/Application Support/TUPAC/tupac.toml` | `sudo tupac init --system` |
| Per user | `~/.config/tupac/tupac.toml` | `tupac init` |

The first file found is used, in this order: `--config`, `$TUPAC_CONFIG`, the system file, the
per-user file. Without any file, TUPAC runs with per-user defaults: data in `~/.tupac`, runtime
files in `/tmp/tupac-<uid>`, text logs.

Settings apply in this order of precedence: command-line flags, then environment variables,
then the file, then the defaults. These environment variables override the file:

| Variable | Overrides |
|---|---|
| `TUPAC_CONFIG` | which configuration file to read |
| `TUPAC_STORAGE_ROOT` | `storage.root` |
| `TUPAC_RUNTIME_DIR` | `server.runtime_dir` |
| `TUPAC_LOG_LEVEL` | `logging.level` |
| `TUPAC_VMM_PATH` | `vmm.path` |
| `TUPAC_HOST`, `TUPAC_TOKEN` | the CLI's `--host` and `--token` (client side only) |

tupacd reads the file when it starts: restart it after a change (`tupac down && tupac up`, or
`sudo launchctl kickstart -k system/dev.tupac.tupacd` for the service). `tupac doctor` checks
the file (`config.file`).

Sizes are written as strings such as `"512MiB"`, `"25GiB"` or `"1TB"`, durations as `"30s"`,
`"10m"` or `"24h"`.

## Example

```toml
[server]
listen = ["unix:///var/tupac/run/tupacd.sock", "127.0.0.1:7443", "tailscale:7443"]

[storage]
root = "/Volumes/TupacData"
allowed_mount_roots = ["/Users/me/src"]

[compute.macos]
default_memory = "6GiB"

[network]
default_profile = "internet-only"

[tailscale]
mode = "tsnet"
hostname = "tupac"

[tailscale.identities]
"alice@example.com" = ["admin"]
"tag:ci" = ["sandbox:read", "sandbox:write", "sandbox:exec"]
```

## `[server]`

| Key | Default | Meaning |
|---|---|---|
| `listen` | `["unix:///var/tupac/run/tupacd.sock", "127.0.0.1:7443", "tailscale:7443"]` | API listeners: `unix://path`, `host:port`, or `tailscale:port` (the tailnet address, once Tailscale is up). Non-loopback TCP needs `tls_cert`/`tls_key`; `0.0.0.0` and `::` are refused |
| `role` | `"all"` | `all`: run sandboxes and, if `cluster.listen` is set, accept workers. `controller`: accept workers but run no sandboxes itself. `worker`: a node that has joined a cluster |
| `runtime_dir` | `"/var/tupac/run"` | sockets and per-VM runtime files. Unix socket paths are limited to 104 bytes on macOS, so keep it short |
| `tls_cert`, `tls_key` | | certificate and key for TCP listeners that are not loopback |
| `rate_limit` | `50` | API requests per second per key (`0` = unlimited) |

## `[storage]`

| Key | Default | Meaning |
|---|---|---|
| `root` | `"/Volumes/TupacData"` | one APFS volume or directory; TUPAC keeps everything under `<root>/tupac` |
| `min_free` | `"25GiB"` | free space that must remain after a new sandbox's disk |
| `allowed_mount_roots` | `[]` | host directories that `--volume /host/path:/target` may share |
| `trash_grace` | `"24h"` | how long destroyed sandboxes, snapshots and images stay in the trash |
| `allow_copy_fallback` | `false` | copy files where the volume cannot clone them (development on non-APFS file systems only) |

## `[images]`

| Key | Default | Meaning |
|---|---|---|
| `keep_blobs` | auto | keep a Linux image's root file system archive after its first disk is built. Auto: keep it on volumes of 500 GB or more. Without it, a disk of another size fetches the archive again, by digest |
| `max_cache_size` | `"80GiB"` | images that no sandbox, snapshot or warm pool uses are removed, least recently used first, while the image cache is larger than this. `"0"`: no limit |

The cache policy runs when tupacd starts, after each pull and every hour. It removes only
images that can be pulled again and that were not pulled or used in the last hour; sealed
macOS images, made on this Mac, always stay. `tupac image prune` removes every unused image
at once. See [images](images.md#storage-and-cleanup).

## `[compute.macos]`

| Key | Default | Meaning |
|---|---|---|
| `max_slots` | `2` | concurrent macOS VMs; can be lowered, never raised above Apple's limit of 2 |
| `default_cpu` | `4` | vCPUs when a request gives none |
| `default_memory` | `"4GiB"` | memory when a request gives none (minimum 2 GiB) |
| `default_disk` | `"80GiB"` | disk size when a request gives none |
| `boot_timeout` | `"10m"` | how long a boot may take until the guest agent answers |

## `[compute.linux]`

| Key | Default | Meaning |
|---|---|---|
| `default_cpu` | `1` | vCPUs when a request gives none |
| `default_memory` | `"1GiB"` | memory when a request gives none (minimum 128 MiB) |
| `default_disk` | `"10GiB"` | disk size when a request gives none |
| `kernel_path` | `<root>/tupac/images/guest/current/vmlinux` | the guest kernel, normally installed by `tupac guest install` |
| `initramfs_path` | `<root>/tupac/images/guest/current/initramfs.cpio.gz` | the guest initramfs, likewise |
| `boot_timeout` | `"30s"` | how long a boot may take until the guest agent answers |
| `warm_pool` | `[]` | warm pools: Linux sandboxes booted ahead of time and kept asleep, see below |

### Warm pools

Each `[[compute.linux.warm_pool]]` entry keeps `size` Linux sandboxes of one image booted
once and then asleep. A create with the same image, vCPUs, memory and disk, and no volumes,
Rosetta or snapshot source, takes one over and wakes it from its saved memory instead of
booting a new VM. The sandbox gets the request's name, labels, environment, network policy,
lifecycle and previews; only the boot is skipped.

```toml
[[compute.linux.warm_pool]]
image = "ubuntu:24.04"
cpu = 2              # default: compute.linux.default_cpu
memory = "2GiB"      # default: compute.linux.default_memory
size = 3
```

| Key | Default | Meaning |
|---|---|---|
| `image` | (required) | image of the class; pulled if missing |
| `cpu` | `default_cpu` | vCPUs of a member: a create must ask for the same |
| `memory` | `default_memory` | memory of a member: a create must ask for the same |
| `size` | `0` | sleeping members to keep ready (`0` turns the class off) |

- Members use the default disk size, so a create that asks for another size boots as usual.
- Asleep, a member holds no CPU or memory: it costs its disk clone and its saved memory
  image on disk.
- tupacd refills the pools in the background, within about 30 seconds of a take-over, and
  replaces members when the image is pulled again with new content. It adds nothing while
  the kill switch is engaged or sandboxes wait in the queue.
- Members are not listed by `tupac ps` or the API; `tupac status` shows each pool as
  `ready/size`. An image a pool keeps warm cannot be removed until its class is gone.
- With `network.mode = "nat"`, a member only serves creates with the default network
  profile, which decides its virtual NIC. With the netstack (the default) it serves any
  profile.

## `[resources]`

| Key | Default | Meaning |
|---|---|---|
| `memory_reserve` | `"3584MiB"` | memory kept for macOS itself; the effective reserve is the larger of this and 20 % of RAM |
| `overcommit_cpu` | `2.0` | total vCPUs may be this many times the host's cores |
| `overcommit_memory` | `1.0` | guest memory may be this many times the unreserved RAM (`1.0` = no overcommit) |

## `[network]`

| Key | Default | Meaning |
|---|---|---|
| `default_profile` | `"internet-only"` | profile for sandboxes that do not choose one: `internet-only`, `isolated` or `bridge` |
| `mode` | `"netstack"` | `netstack`: TUPAC's network stack enforces every policy. `nat`: Apple's NAT, without policy (troubleshooting only) |
| `dns_upstreams` | see meaning | resolvers (`"ip:port"`) that guest DNS queries are forwarded to. By default `bridge` sandboxes use the Mac's resolvers and the others `1.1.1.1` and `9.9.9.9`, so private split DNS (such as MagicDNS) never leaks into them |
| `allow_unenforced` | `false` | NAT mode only: let `internet-only` sandboxes run without enforcement. Your LAN is then **not** blocked |

## `[tailscale]`

| Key | Default | Meaning |
|---|---|---|
| `mode` | `"tsnet"` | `tsnet`: tupacd joins the tailnet as its own device. `host`: use the Mac's Tailscale app. `off` |
| `hostname` | `"tupac"` | the device name on the tailnet (tsnet) |
| `auth_key_file` | | an auth key for the first tsnet login; `tupac init --tailscale-authkey` stores it and tupacd deletes it after use |
| `state_dir` | `<root>/tupac/state/tsnet` | the tsnet device identity |
| `control_url` | Tailscale's | another coordination server, for example Headscale |

### `[tailscale.identities]`

Maps tailnet login names (`"alice@example.com"`) and tags (`"tag:ci"`) to API scopes, for
callers that come over the tailnet without an API key.

## `[preview]`

| Key | Default | Meaning |
|---|---|---|
| `mode` | `"internal-ca"` | `internal-ca`, `acme` or `tailnet-path` (see [networking.md](networking.md#certificates-and-dns-preview-mode)) |
| `base_domain` | `"tupac.internal"` | preview URLs are `https://<port>-<id>.<base_domain>` |
| `listen` | `["127.0.0.1:8443", "tailscale:443"]` | preview proxy listeners |
| `url_port` | automatic | the port written in preview URLs: 443 with Tailscale, otherwise the first local listener's |
| `dns_listen` | `["127.0.0.1:53535", "tailscale:53"]` | DNS for `*.<base_domain>` (`internal-ca` and `acme`) |
| `cert_file`, `key_file` | | use your own certificate (for example a wildcard) in any mode |
| `session_ttl` | `"12h"` | lifetime of the browser session a one-time preview link starts |

### `[preview.acme]`

| Key | Default | Meaning |
|---|---|---|
| `email` | | ACME account e-mail |
| `provider` | `"cloudflare"` | DNS provider for DNS-01 challenges |
| `token_env` | `"CLOUDFLARE_API_TOKEN"` | environment variable that holds the provider's API token |
| `directory` | Let's Encrypt production | ACME directory URL |

## `[cluster]`

| Key | Default | Meaning |
|---|---|---|
| `listen` | `["tailscale:7444"]` | controller: where workers connect; empty to accept none |
| `worker_listen` | `["tailscale:7445"]` | worker: its mutual-TLS API for the controller |
| `advertise` | from `worker_listen` | worker: the URL the controller should use to reach it |
| `heartbeat` | `"5s"` | worker heartbeat interval |
| `down_after` | `"30s"` | silence after which a node counts as down |

## `[logging]`

| Key | Default | Meaning |
|---|---|---|
| `level` | `"info"` | `debug`, `info`, `warn` or `error` |
| `format` | `"json"` (`"text"` per user) | log format of tupacd |

## `[vmm]` and `[guest]`

| Key | Default | Meaning |
|---|---|---|
| `vmm.path` | next to `tupac`, then `PATH` | the `tupac-vmm` binary |
| `guest.darwin_agent` | `tupac-agent-darwin-arm64` next to `tupac` | the macOS agent that `image seal` installs |
