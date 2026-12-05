# Images

Sandboxes start from local images. TUPAC handles two kinds:

| | Linux | macOS |
|---|---|---|
| Source | any `linux/arm64` OCI image (Docker Hub, GHCR, private registries) | Tart-compatible OCI images, for example `ghcr.io/cirruslabs/macos-sequoia-base` |
| Preparation | none: images run unmodified | `tupac image seal`, once per image |
| On disk | flattened root filesystem, turned into an ext4 disk per disk size | the macOS disk, auxiliary storage and hardware model |
| Per sandbox | an APFS clone of the ext4 disk | an APFS clone of the sealed disk |

```sh
tupac image pull ubuntu:24.04
tupac image ls
tupac image rm ubuntu:24.04
```

`sandbox create --image REF` pulls a missing image itself, so `image pull` is only needed to
fetch ahead of time.

## Linux images

TUPAC pulls the `linux/arm64` variant and flattens its layers once. When a sandbox first needs
a given disk size, it builds an ext4 file system of that size from them. Every later sandbox of
that image and size gets an instant copy-on-write clone (APFS `clonefile`), so it takes no
extra space until the guest writes to it.

The guest does not run the image's own entrypoint. TUPAC's small kernel boots with
`tupac-agent` as PID 1, which mounts the image's file system as root and serves exec, files and
processes. The image's environment variables, working directory and user are the defaults for
every `exec`.

Images of other architectures are refused (`linux/amd64` included). To run x86_64 programs, use
an arm64 image with [Rosetta](sandboxes.md#rosetta-for-linux).

### The guest kernel

Linux sandboxes boot a TUPAC kernel (`guest/kernel/tupac.config`, Linux 6.12 LTS) and an
initramfs holding the agent. Install them once, and again when you upgrade TUPAC:

```sh
tupac guest install                            # the kernel a release ships in /usr/local/share/tupac/guest
tupac guest install --kernel path/to/Image     # any other kernel, for example in a source build
```

The agent is `tupac-agent-linux-arm64`, next to `tupac` or in `../libexec/tupac` (`--agent`
picks another). Without a release, take `Image` from a release's
`tupac-guest-kernel-<linux version>-arm64.tar.gz`, from the `guest-artifacts` CI workflow
(artifact `tupac-guest-kernel-<version>`), or build it as described in
[guest/kernel/README.md](../guest/kernel/README.md). Guest assets live in
`<storage>/tupac/images/guest`.

### Private registries

Pulls use the Docker credential helpers and `~/.docker/config.json` of the user tupacd runs as.
For the system service, log in as that user, or give tupacd a config with only the registries
it needs.

## macOS images

macOS sandboxes need an image prepared for unattended use. Start from a Tart-format image and
seal it:

```sh
tupac image pull ghcr.io/cirruslabs/macos-sequoia-base:latest
tupac image seal ghcr.io/cirruslabs/macos-sequoia-base:latest --as macos-15-tupac
```

`seal` boots the image once on its own sandbox network and logs in over SSH (`admin`/`admin`
on the Cirrus Labs base images; change with `--ssh-user` and `--ssh-password`). It then:

1. installs `tupac-agent` as a LaunchDaemon on vsock port 1024;
2. turns off what must not run inside sandboxes: Tart's own guest agent, which TUPAC's agent
   replaces, and automatic macOS updates, which would retry and restart the guest at every boot
   without internet. Their launchd files are kept in `/Library/TUPAC/disabled`;
3. turns on Screen Sharing for `tupac sandbox vnc`;
4. shuts macOS down cleanly;
5. boots the sealed disk a second time to prove the agent starts on its own and macOS stays up
   for two minutes. If it does not, the error says who restarted the guest according to
   launchd, with the agent log and `launchctl` state;
6. registers the result as a new image (`macos-15-tupac`).

Sealed sandboxes need neither SSH nor networking: exec, files and VNC go through the agent over
vsock.

Every sandbox cloned from an image boots with that image's machine identifier, as Tart's
clones do: the image's auxiliary storage (its NVRAM and boot policy) belongs to that
identifier, and macOS does not boot reliably with another one.

### Slow first boots

The first boot of a macOS clone does one-time work (Spotlight, caches). It takes minutes,
longer on an external hard disk or while another macOS VM boots. The limit is
`[compute.macos] boot_timeout` (10 minutes). When a first boot fails, the sandbox's error
(`tupac sandbox get`) lists the other macOS VMs running at the time and what the guest's logs
say: launchd restarts and shutdowns, the agent log, crash and shutdown reports. TUPAC reads
them from the sandbox's disk, attached read-only on the host. It never attaches the disk of a
sandbox that already ran, or was made from a snapshot.

### Licensing

The macOS software license agreement allows up to two additional instances of macOS in virtual
machines on each Mac, which is why TUPAC enforces two concurrent macOS VMs per Mac. Review the
license for your own use case.

## Toolchain disks

A toolchain disk is a read-mostly disk image attached to macOS sandboxes as an extra volume,
for example a disk with Xcode installed, so that it is not copied into every image.

Put the disk image in `<storage>/tupac/images/toolchains/<name>.img`, then:

```sh
tupac sandbox create --image macos-15-tupac --toolchain xcode-16.4
```

The sandbox gets an APFS clone of `xcode-16.4.img` as an additional disk, which macOS mounts
under `/Volumes`. TUPAC has no command yet to build toolchain disks: create the disk image
yourself, for example with `hdiutil` in a macOS sandbox, and copy it out.

## Storage and cleanup

Images live in `<storage>/tupac/images`:

- `linux/<digest>/` holds the flattened root file system and one ext4 disk per size;
- `macos/<digest>/` holds the macOS disks;
- `guest/` holds the kernel and initramfs;
- `toolchains/` holds toolchain disks.

`tupac image rm` removes an image reference, and the image's files once no other reference
points to them. It refuses (`409 image/in-use`) while a sandbox, a snapshot or a warm pool
uses the reference: starting a stopped or sleeping sandbox, or forking a snapshot, needs its
image. Disk clones share blocks with their image, so removing an image frees only the blocks
that no sandbox or snapshot still uses.

TUPAC also keeps the image cache in bounds on its own:

- **Size limit.** While the cache is larger than `images.max_cache_size` (80 GiB), images that
  no sandbox, snapshot or warm pool uses are removed, least recently used first. "Used" means
  pulled, or a sandbox created from it; images used in the last hour stay. The policy runs
  when tupacd starts, after each pull and every hour.
- **Archives.** A Linux image keeps its root file system as a compressed archive, from which
  TUPAC builds a disk of each size that sandboxes ask for. With `images.keep_blobs = false`
  (the default on volumes under 500 GB) the archive is dropped once the first disk is built,
  which saves about a third of the image's space. A sandbox that later asks for another disk
  size fetches the archive again from the registry, by digest.
- **Prune.** `tupac image prune` removes every unused image at once.

Images made on this Mac, such as sealed macOS images, cannot be pulled again: the policy and
`prune` never remove them, only `tupac image rm` does. Watch `tupac status` and
`tupac doctor` (`storage.free`).
