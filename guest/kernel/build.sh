#!/usr/bin/env bash
# Builds the TUPAC microVM kernel (uncompressed arm64 Image, as Virtualization.framework's
# VZLinuxBootLoader requires).
#
#   guest/kernel/build.sh <linux-source-dir> [out-dir]
#
# Works natively on arm64 Linux (CI: ubuntu-24.04-arm) or cross-compiling on x86_64 with
# gcc-aarch64-linux-gnu installed. Output: <out-dir>/Image and <out-dir>/config.
set -euo pipefail

SRC=${1:?usage: build.sh <linux-source-dir> [out-dir]}
OUT=${2:-$(pwd)/dist/guest}
HERE=$(cd "$(dirname "$0")" && pwd)
JOBS=${JOBS:-$(nproc)}

export ARCH=arm64
if [[ $(uname -m) != aarch64 && $(uname -m) != arm64 ]]; then
  export CROSS_COMPILE=${CROSS_COMPILE:-aarch64-linux-gnu-}
fi

mkdir -p "$OUT"
OUT=$(cd "$OUT" && pwd) # absolute: the build runs inside the source tree
cd "$SRC"
make allnoconfig >/dev/null
./scripts/kconfig/merge_config.sh -m .config "$HERE/tupac.config" >/dev/null
make olddefconfig >/dev/null

# Fail loudly if kconfig dropped a required option (unmet dependency).
missing=0
while IFS= read -r line; do
  [[ $line =~ ^CONFIG_([A-Z0-9_]+)=y$ ]] || continue
  opt=${BASH_REMATCH[1]}
  if ! grep -q "^CONFIG_${opt}=y" .config; then
    echo "missing required option CONFIG_${opt}" >&2
    missing=1
  fi
done < "$HERE/tupac.config"
if [[ $missing != 0 && ${ALLOW_MISSING:-0} != 1 ]]; then
  echo "kernel config incomplete (set ALLOW_MISSING=1 to continue)" >&2
  exit 1
fi

make -j"$JOBS" Image >/dev/null
cp arch/arm64/boot/Image "$OUT/Image"
cp .config "$OUT/config"
echo "built $(make -s kernelrelease) -> $OUT/Image ($(du -h "$OUT/Image" | cut -f1))"
