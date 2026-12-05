# TUPAC microVM kernel

Linux microVMs boot with `VZLinuxBootLoader`, which needs an **uncompressed arm64 `Image`**.
`tupac.config` is a fragment applied on top of `allnoconfig`: everything the guest needs is
built in (virtio-pci/blk/net/console/vsock/balloon/rng, virtio-fs, ext4, overlayfs, cgroup v2,
namespaces, seccomp, PSCI power-off), nothing else.

## Getting a kernel

**From a release (recommended):** every [release](https://github.com/swissmarley/tupac/releases)
ships the kernel, built and booted in QEMU by the `release` workflow: inside the main archive
(installed to `share/tupac/guest/Image`), alone as `tupac-guest-kernel-<linux version>-arm64.tar.gz`,
and with the Linux source it was built from (`linux-<version>.tar.xz`).

**From CI:** the `guest-artifacts` workflow builds the kernel on an arm64 runner, boots the
whole guest stack in QEMU and uploads `tupac-guest-kernel-<version>` (download it from the
workflow run's artifacts).

**On a Linux machine (native arm64 or cross-compiling on x86_64):**

```sh
curl -fsSL https://cdn.kernel.org/pub/linux/kernel/v6.x/linux-6.12.10.tar.xz | tar xJ
# x86_64 hosts: sudo apt-get install gcc-aarch64-linux-gnu
guest/kernel/build.sh linux-6.12.10 dist/guest     # -> dist/guest/Image
```

**On the Mac:** build inside any arm64 Linux container (e.g. `container run` on macOS 26 or a
Docker/OrbStack Linux VM) with the same two commands.

## Installing

```sh
tupac guest install                                # a release: its shipped kernel
tupac guest install --kernel dist/guest/Image      # a kernel you built or downloaded
```

Both build the initramfs around `tupac-agent`.

The initramfs contains only `tupac-agent` as `/init`. At boot it mounts `/dev/vda` (the
image's ext4 root filesystem), grows it online to the disk size, copies itself to a tmpfs at
`/.tupac`, `switch_root`s while staying PID 1, configures networking from `tupac.net=`
(`none`, `dhcp`, or `static:<ip/cidr>,<gw>,<dns>`) and supervises `tupac-agent serve` on
vsock port 1024. OCI images are used unmodified.

## Testing without a Mac

```sh
TUPAC_KERNEL=dist/guest/Image make test-qemu
```

boots Alpine in QEMU (TCG) with the real initramfs and an ext4 rootfs built by TUPAC's
pure-Go writer, then exercises exec (incl. PTY), file transfer, DHCP, online resize and a clean
PSCI power-off followed by `e2fsck`.
