#!/usr/bin/env bash
# Installs a TUPAC release on this Mac. It ships in each release archive as install.sh:
#
#   curl -fLO https://github.com/swissmarley/tupac/releases/latest/download/tupac-darwin-arm64.tar.gz
#   tar xzf tupac-darwin-arm64.tar.gz
#   cd tupac-darwin-arm64 && sudo ./install.sh
#
# Copies tupac, tupacd and tupac-vmm to $PREFIX/bin, the guest agents to
# $PREFIX/libexec/tupac and the Linux guest kernel to $PREFIX/share/tupac/guest
# (PREFIX: /usr/local), and TupacBar.app to /Applications (NO_BAR=1 skips it).
# Running it again upgrades in place.
set -euo pipefail

prefix=${PREFIX:-/usr/local}
apps=${APPS_DIR:-/Applications}
here=$(cd "$(dirname "$0")" && pwd)

fail() { echo "install.sh: $*" >&2; exit 1; }

[[ $(uname -s) == Darwin && $(uname -m) == arm64 ]] || fail "TUPAC needs a Mac with Apple Silicon"
macos=$(sw_vers -productVersion)
((${macos%%.*} >= 15)) || fail "TUPAC needs macOS 15 or later, this Mac runs $macos"
for f in bin/tupac bin/tupacd bin/tupac-vmm libexec/tupac/tupac-agent-linux-arm64 \
  libexec/tupac/tupac-agent-darwin-arm64 share/tupac/guest/Image; do
  [[ -f $here/$f ]] || fail "$f is missing: run install.sh from the unpacked release"
done
if [[ $EUID -ne 0 && ! -w $prefix ]]; then
  fail "cannot write to $prefix: run it with sudo (sudo ./install.sh)"
fi

# A browser marks downloads as quarantined, and macOS then refuses to run the ad-hoc signed
# binaries: the release is taken as downloaded from GitHub.
xattr -dr com.apple.quarantine "$here" 2>/dev/null || true

install -d -m 0755 "$prefix/bin" "$prefix/libexec/tupac" "$prefix/share/tupac/guest"
# install(1) replaces each file (new inode), so macOS never runs a stale code signature.
install -m 0755 "$here"/bin/{tupac,tupacd,tupac-vmm} "$prefix/bin/"
install -m 0755 "$here"/libexec/tupac/tupac-agent-{linux,darwin}-arm64 "$prefix/libexec/tupac/"
install -m 0644 "$here/share/tupac/guest/Image" "$prefix/share/tupac/guest/"
[[ -f $here/share/tupac/guest/config ]] && install -m 0644 "$here/share/tupac/guest/config" "$prefix/share/tupac/guest/"

[[ $(codesign -d --entitlements - "$prefix/bin/tupac-vmm" 2>&1) == *com.apple.security.virtualization* ]] ||
  fail "$prefix/bin/tupac-vmm lost its com.apple.security.virtualization entitlement"
version=$("$prefix/bin/tupac" version) || fail "$prefix/bin/tupac does not run"
echo "installed $version in $prefix"

if [[ -z ${NO_BAR:-} && -d $here/TupacBar.app ]]; then
  if ! codesign --verify --deep --strict "$here/TupacBar.app" 2>/dev/null; then
    # For example files left over from an older release unpacked in the same place.
    echo "skipped TupacBar.app: its signature does not verify; unpack the release into an empty directory"
  elif [[ -w $apps || $EUID -eq 0 ]]; then
    rm -rf "$apps/TupacBar.app"
    ditto "$here/TupacBar.app" "$apps/TupacBar.app"
    xattr -dr com.apple.quarantine "$apps/TupacBar.app" 2>/dev/null || true
    echo "installed TupacBar.app in $apps"
  else
    echo "skipped TupacBar.app: cannot write to $apps"
  fi
fi

echo
if pgrep -xq tupacd; then
  echo "tupacd is running the previous version. Restart it:"
  echo "  tupac down && tupac up                                # per-user setup"
  echo "  sudo launchctl kickstart -k system/dev.tupac.tupacd   # system service"
  echo "and give new Linux sandboxes the new guest agent:"
  echo "  tupac guest install                                   # system service: sudo tupac guest install"
  if pgrep -xq TupacBar; then
    echo "Quit TupacBar and open it again to use the new version."
  fi
else
  echo "next steps (as your user, see docs/getting-started.md):"
  echo "  tupac init --storage-root /Volumes/TupacData"
  echo "  tupac doctor --fix"
  echo "  tupac up"
  echo "  tupac guest install"
fi
