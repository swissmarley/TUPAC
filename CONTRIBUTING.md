# Contributing to TUPAC

Thank you for helping. This page explains how the code is organized, how to build and test it,
and what a good change looks like. Security problems go through [SECURITY.md](SECURITY.md), not
public issues.

## Before you start

- For anything larger than a small fix, open an issue first to agree on the approach.
- Read the [architecture overview](docs/architecture.md). The full design and the reasons
  behind each decision are in [RFC 0001](docs/rfc/0001-architecture.md); a change that goes
  against one of its decisions should say why.

## Development setup

| You want to work on | You need |
|---|---|
| Go code (daemon, CLI, agent, netstack, API) | Go 1.27+ on Linux or macOS |
| `tupac-vmm`, TupacBar | a Mac with Apple Silicon, macOS 15+, Xcode Command Line Tools (Swift 5.10+) |
| The guest kernel | Linux on arm64, or the `guest-artifacts` workflow |

```sh
make build        # tupac, tupacd and the agents (plus tupac-vmm, signed, on macOS)
make test         # unit and integration tests
make test-race    # with the race detector, as CI runs them
make lint         # gofmt, go vet for linux and darwin (and the QEMU boot test)
```

Most of the system can be developed and tested on Linux. The integration tests replace
`tupac-vmm` with a fake (`internal/vmm/fakevmm`) that speaks the same process contract and runs
the **real** guest agent, so lifecycle, exec, files, networking, previews, snapshots, recovery
and the cluster are tested end to end without a Mac. Tests that build ext4 file systems check
them with `e2fsck` (package `e2fsprogs`); some tests need root and are skipped without it.

On a Mac:

```sh
cd swift && swift build && swift test     # tupac-vmm and TupacBar
make build && bin/tupac-vmm probe         # a real VM host
```

`make test-qemu` boots the real Linux guest stack (kernel, initramfs, agent as PID 1) in QEMU;
it needs `TUPAC_KERNEL` pointing at a kernel `Image` and `qemu-system-aarch64`.

## Project layout

| Path | Contents |
|---|---|
| `cmd/` | `tupac`, `tupacd` and `tupac-agent` entry points |
| `internal/` | everything else in Go (see [architecture.md](docs/architecture.md#where-to-read-the-code)) |
| `pkg/client`, `pkg/types` | the public Go SDK and wire types |
| `api/openapi/tupac.v1.yaml` | the public API contract |
| `api/proto/` | internal gRPC protocols (guest agent, cluster); generated code in `api/gen/` |
| `api/vmm/vmm.schema.json` | the VM spec that tupacd hands to `tupac-vmm` |
| `swift/` | `tupac-vmm` (`TupacVMM`, `TupacVZ`) and the menu bar app (`TupacBar`) |
| `guest/kernel/` | the Linux guest kernel configuration and build script |
| `deploy/` | launchd and Tailscale samples |
| `docs/` | user, operator and design documentation |

## Making a change

- **Keep the contracts in sync.** An API change updates `api/openapi/tupac.v1.yaml`,
  `pkg/types`, `pkg/client` and the docs together. A change to the VM spec updates
  `internal/vmm/spec.go`, `api/vmm/vmm.schema.json` and the Swift `Spec.swift` together. Proto
  changes are regenerated with `make proto` (`buf`).
- **Add tests.** Bug fixes come with a test that fails without the fix. Prefer the fake-VMM
  integration tests for anything that crosses components.
- **Errors are API.** New failure modes get a problem type (`internal/sandbox/problems.go`) that
  clients can branch on, with a title and detail a person can act on.
- **Treat guests as hostile.** Validate and size-limit everything that comes from inside a
  sandbox.
- **Document behavior.** User-visible changes update the guides in `docs/` and, when relevant,
  the [playground](docs/playground/index.html).
- **Style.** `gofmt`; Go doc comments on exported identifiers; small, focused commits whose
  message says what changed and why.

## Continuous integration

Every push and pull request runs:

- **ci-go** (Linux): `gofmt`, `go vet` for linux and darwin (and the QEMU boot test), OpenAPI
  validation, `buf lint`, `go test -race ./...` as root, and a cross-build of the CLI, daemon
  and agents;
- **ci-macos**: Go tests on macOS, the Swift build and tests, `tupac-vmm probe` and an
  informational `tupac doctor`;
- **guest-artifacts** (when the kernel or agent changes): builds the kernel and boots the full
  guest stack in QEMU.

A pull request is merged when CI is green and the change is reviewed.

## Releasing

Releases are cut from `main` by the **release** workflow: *Actions → release → Run workflow*
with a version such as `v1.2.3` (`v1.2.3-rc.1` makes a pre-release), or by pushing a tag
`v1.2.3`. The workflow:

1. builds the Linux guest kernel on an arm64 runner and boots the full guest stack in QEMU;
2. on macOS, stamps the version into `tupac-vmm`, builds and signs everything
   (`make build bar VERSION=v1.2.3`) and packages it with `scripts/package-release.sh`;
3. publishes a GitHub release with `tupac-darwin-arm64.tar.gz` (binaries, agents, kernel,
   TupacBar.app and `scripts/install-release.sh` as `install.sh`), the kernel alone, the Linux
   source it was built from (GPL-2.0) and `SHA256SUMS`, with generated release notes.

Running it again for an existing release replaces its assets. To package by hand on a Mac:
`make build bar VERSION=v1.2.3 && make package VERSION=v1.2.3 KERNEL=dist/guest`.

## License

By contributing, you agree that your contributions are licensed under the project's
[MIT License](LICENSE).
