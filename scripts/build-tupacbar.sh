#!/usr/bin/env bash
# Builds TupacBar.app (menu bar app) from the Swift package and ad-hoc signs it.
#   scripts/build-tupacbar.sh [output-dir]      (default: bin/; version: $VERSION or git describe)
set -euo pipefail
out="${1:-bin}"
root="$(cd "$(dirname "$0")/.." && pwd)"
version="${VERSION:-$(git -C "$root" describe --tags --always 2>/dev/null || echo dev)}"
cd "$root/swift"
swift build -c release --product TupacBar
app="$root/$out/TupacBar.app"
rm -rf "$app"
mkdir -p "$app/Contents/MacOS" "$app/Contents/Resources"
cp .build/release/TupacBar "$app/Contents/MacOS/TupacBar"
cat > "$app/Contents/Info.plist" <<PLIST
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>CFBundleIdentifier</key><string>dev.tupac.bar</string>
  <key>CFBundleName</key><string>TupacBar</string>
  <key>CFBundleDisplayName</key><string>TUPAC</string>
  <key>CFBundleExecutable</key><string>TupacBar</string>
  <key>CFBundlePackageType</key><string>APPL</string>
  <key>CFBundleShortVersionString</key><string>${version#v}</string>
  <key>CFBundleVersion</key><string>${version#v}</string>
  <key>LSMinimumSystemVersion</key><string>15.0</string>
  <key>LSUIElement</key><true/>
  <key>NSHumanReadableCopyright</key><string>TUPAC — MIT License</string>
</dict>
</plist>
PLIST
codesign --sign - --force --options runtime "$app"
echo "built $app"
