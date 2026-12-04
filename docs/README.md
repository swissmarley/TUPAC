# TUPAC documentation

## Using TUPAC

| Guide | Read it to |
|---|---|
| [Getting started](getting-started.md) | build TUPAC and run your first Linux and macOS sandboxes |
| [Sandboxes](sandboxes.md) | create, run commands, move files, sleep and wake, snapshot and fork, understand capacity |
| [Images](images.md) | use Linux OCI images, seal macOS images, install the guest kernel, attach toolchain disks |
| [Networking](networking.md) | choose network profiles and egress rules, publish HTTPS previews, use Tailscale |
| [API](api.md) | authenticate with keys and scopes, call the REST and WebSocket API, use the Go SDK, handle errors |
| [CLI reference](cli.md) | look up any `tupac` command |
| [Dashboard and TupacBar](dashboard.md) | use the web dashboard and the menu bar app |
| [Cluster](cluster.md) | add more Macs and operate them as one cloud |

## Running TUPAC

| Guide | Read it to |
|---|---|
| [Operations](operations.md) | run TUPAC 24/7, back it up, upgrade, monitor and troubleshoot it |
| [Configuration](configuration.md) | look up every setting of `tupac.toml` |
| [Security model](security.md) | understand what isolates what, and harden a host |

## How it works

| Document | What it is |
|---|---|
| [Architecture](architecture.md) | a short tour of the components and design principles |
| [Architecture playground](playground/index.html) | an interactive explainer with simulators of the scheduler, the egress policy and the lifecycle. Open the file in a browser |
| [RFC 0001](rfc/0001-architecture.md) | the full design: decisions and their alternatives, protocols, data flows, risks |
| [Guest kernel](../guest/kernel/README.md) | how the Linux guest kernel is configured and built |
