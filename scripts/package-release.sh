#!/usr/bin/env bash
# Packages a TUPAC release from a finished macOS build.
#
#   make build bar VERSION=v0.1.0
#   scripts/package-release.sh v0.1.0 path/to/kernel-dir [out-dir]
#
# kernel-dir holds the guest kernel built by guest/kernel/build.sh (Image and config); its Linux
# version is $LINUX_VERSION, or read from the Image.
# Writes to out-dir (default: dist/):
#   tupac-darwin-arm64.tar.gz                 binaries, agents, guest kernel, TupacBar.app, install.sh
#                                             (no version in the name: releases/latest/download/ finds it)
#   tupac-guest-kernel-<linux>-arm64.tar.gz   the guest kernel alone (Image and config)
#   SHA256SUMS                                checksums of every archive in out-dir
set -euo pipefail

version=${1:?usage: package-release.sh <version> <kernel-dir> [out-dir]}
kernel=${2:?usage: package-release.sh <version> <kernel-dir> [out-dir]}
out=${3:-dist}
root=$(cd "$(dirname "$0")/.." && pwd)
bin="$root/bin"
export COPYFILE_DISABLE=1 # no AppleDouble (._*) files in the archives

for f in tupac tupacd tupac-vmm tupac-agent-linux-arm64 tupac-agent-darwin-arm64; do
  [[ -x $bin/$f ]] || { echo "missing $bin/$f: run 'make build bar VERSION=$version' first" >&2; exit 1; }
done
[[ -d $bin/TupacBar.app ]] || { echo "missing $bin/TupacBar.app: run 'make bar VERSION=$version' first" >&2; exit 1; }
[[ -f $kernel/Image ]] || { echo "missing $kernel/Image" >&2; exit 1; }

# The release must run as built: tupac-vmm needs its virtualization entitlement. (Outputs are
# captured before matching: grep -q could close a pipe early and fail it under pipefail.)
entitled() { [[ $(codesign -d --entitlements - "$1" 2>&1) == *com.apple.security.virtualization* ]]; }
entitled "$bin/tupac-vmm" || { echo "tupac-vmm lacks the com.apple.security.virtualization entitlement" >&2; exit 1; }
codesign --verify --deep --strict "$bin/TupacBar.app"
[[ $("$bin/tupac" version) == *"${version#v}"* ]] ||
  { echo "bin/tupac does not report version $version: build with VERSION=$version" >&2; exit 1; }

name="tupac-darwin-arm64"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
stage="$work/$name"
mkdir -p "$stage/bin" "$stage/libexec/tupac" "$stage/share/tupac/guest"
for f in tupac tupacd tupac-vmm; do
  cp -p "$bin/$f" "$stage/bin/$f"
done
for f in tupac-agent-linux-arm64 tupac-agent-darwin-arm64; do
  cp -p "$bin/$f" "$stage/libexec/tupac/$f"
done
cp "$kernel/Image" "$stage/share/tupac/guest/Image"
[[ -f $kernel/config ]] && cp "$kernel/config" "$stage/share/tupac/guest/config"
ditto "$bin/TupacBar.app" "$stage/TupacBar.app"
cp "$root/scripts/install-release.sh" "$stage/install.sh"
chmod 0755 "$stage/install.sh"
cp "$root/README.md" "$root/LICENSE" "$stage/"

# Check the staged copies, not only the build.
entitled "$stage/bin/tupac-vmm" || { echo "the staged tupac-vmm lost its entitlement" >&2; exit 1; }
codesign --verify --deep --strict "$stage/TupacBar.app"

mkdir -p "$out"
out=$(cd "$out" && pwd)
tar -C "$work" -czf "$out/$name.tar.gz" "$name"

linux=${LINUX_VERSION:-$(strings "$kernel/Image" | awk 'v == "" && match($0, /Linux version [0-9]+\.[0-9]+(\.[0-9]+)?/) {
  v = substr($0, RSTART + 14, RLENGTH - 14) } END { print v }')}
kname="tupac-guest-kernel-${linux:-unknown}-arm64"
mkdir -p "$work/$kname"
cp "$kernel/Image" "$work/$kname/Image"
[[ -f $kernel/config ]] && cp "$kernel/config" "$work/$kname/config"
tar -C "$work" -czf "$out/$kname.tar.gz" "$kname"

# Every archive in out-dir (the release workflow adds the kernel's source tarball first).
(
  cd "$out"
  shopt -s nullglob
  archives=(*.tar.gz *.tar.xz)
  shasum -a 256 -- "${archives[@]}" > SHA256SUMS
  echo "packaged $version in $out:"
  cat SHA256SUMS
)
