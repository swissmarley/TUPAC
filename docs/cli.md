# CLI reference

`tupac` is a thin client of the [API](api.md): every command maps onto API calls, and
`tupac <command> --help` shows the details of each one. Sandboxes can be named by ID
(`sbx-…`) or by name everywhere.

## Global flags

| Flag | Meaning |
|---|---|
| `--host` | API endpoint: `unix:///path.sock` or `http(s)://host:port` (default `$TUPAC_HOST`, then the local daemon) |
| `--token` | API key (default `$TUPAC_TOKEN`, then `~/.config/tupac/credentials`) |
| `--config` | configuration file (default `$TUPAC_CONFIG`, the system file, then `~/.config/tupac/tupac.toml`) |
| `--json` | machine-readable JSON output |
| `-v`, `--log-level` | verbose output; `debug`, `info`, `warn` or `error` |

## Host and daemon

| Command | What it does |
|---|---|
| `tupac init --storage-root DIR` | create the configuration and storage layout (per user). `--system` writes the system configuration, `--service-account` creates `_tupac`, `--tailscale-authkey -` stores a Tailscale key read from stdin, `--force` overwrites |
| `tupac doctor [--fix] [-y]` | check the host; `--fix` applies the safe fixes |
| `tupac up [--foreground]` | start tupacd (the launchd service if installed) |
| `tupac down` | stop tupacd; running sandboxes keep running |
| `tupac uninstall [--data] [--dry-run] [-y]` | stop tupacd and every VM, remove the configuration, runtime directory and LaunchDaemon; `--data` also deletes the storage ([operations.md](operations.md#starting-over-and-uninstalling)) |
| `tupac status` | capacity, macOS slots and sandboxes |
| `tupac service install [--user U]` / `uninstall` / `print` | the LaunchDaemon for 24/7 operation (root) |
| `tupac guest install [--kernel IMAGE] [--agent BIN]` | install the Linux guest kernel (default: the one a release ships) and build the initramfs |
| `tupac version` | version information |
| `tupac completion bash\|zsh\|fish` | shell completion script |

## Sandboxes

| Command | What it does |
|---|---|
| `tupac sandbox create --image REF [flags]` | create and boot a sandbox (flags in [sandboxes.md](sandboxes.md#create)) |
| `tupac sandbox ls [-a] [--state S] [-l K=V]` | list sandboxes |
| `tupac sandbox get ID` | one sandbox as JSON |
| `tupac sandbox exec ID [-i] [-t] [--shell] [-u USER] [-w DIR] [-e K=V] [--timeout D] -- CMD…` | run a command |
| `tupac sandbox ssh ID [-u USER] [-w DIR] [CMD…]` | interactive shell over vsock |
| `tupac sandbox cp SRC DST` | copy files or directories; `ID:/path` is the sandbox side |
| `tupac sandbox start\|stop [-f]\|sleep\|wake ID…` | lifecycle; `--no-wait` returns at once |
| `tupac sandbox rm ID…` | destroy |
| `tupac sandbox stats ID` | guest load, memory and disk |
| `tupac sandbox logs ID [-f] [--vmm]` | serial console, or the VM process log |
| `tupac sandbox label ID K=V… (K= removes)` | set or remove labels |
| `tupac sandbox egress ID [--allow R]… [--deny R]… [--clear] [--log-connections]` | show or replace egress rules, live |
| `tupac sandbox ports ID` | TCP ports listening in the guest |
| `tupac sandbox preview create ID PORT [--access private\|tailnet\|public]` | HTTPS preview URL |
| `tupac sandbox preview ls ID` / `rm ID PREVIEW\|PORT` / `open ID [PORT] [--print]` | manage and open previews |
| `tupac sandbox port-forward ID [LOCAL:]REMOTE… [--address A]` | forward local ports into the sandbox |
| `tupac sandbox vnc ID [--port N] [--no-open]` | Screen Sharing of a macOS sandbox |

## Processes, snapshots, images

| Command | What it does |
|---|---|
| `tupac process start SANDBOX [-u USER] [-w DIR] -- CMD…` | start a background process |
| `tupac process ls SANDBOX` / `logs SANDBOX PROC [-f]` / `kill SANDBOX PROC [-s N]` | manage background processes |
| `tupac snapshot create SANDBOX [--name N] [--memory]` | snapshot disks (and memory) |
| `tupac snapshot ls [SANDBOX]` / `rm SNAP…` | list and delete snapshots |
| `tupac snapshot restore SANDBOX SNAP [--start]` | roll a sandbox back |
| `tupac image pull REF` / `ls` / `rm REF` | manage images |
| `tupac image prune` | remove the images no sandbox, snapshot or warm pool uses (sealed images stay) |
| `tupac image seal REF --as NEW [--ssh-user U] [--ssh-password P]` | prepare a macOS image |

## Access, events, cluster

| Command | What it does |
|---|---|
| `tupac key create --name N --scope S… [--selector K=V]… [--ttl D] [--save]` | create an API key (shown once) |
| `tupac key ls` / `revoke ID…` | list and revoke keys |
| `tupac ca show` / `install [--system] [--fingerprint F] [-y]` | the internal preview CA |
| `tupac dashboard [--print]` | open the web dashboard, signed in |
| `tupac events [--type PREFIX] [--since SEQ]` | stream events |
| `tupac panic [--mode freeze\|stop\|kill]` / `--release` | the kill switch |
| `tupac node token [--ttl D]` | create a join token (controller) |
| `tupac node join --token T [--name N] [--controller HOST:PORT]` | join a cluster as a worker |
| `tupac node ls` / `drain NODE [--sleep]` / `uncordon NODE` / `rm NODE [--force]` / `leave` | manage nodes |

## Exit codes

`tupac sandbox exec` and `ssh` exit with the guest command's exit code. Other commands exit
with `0` on success and `1` on error, printing the problem's title and detail.
