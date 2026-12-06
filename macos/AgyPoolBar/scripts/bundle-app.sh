#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
PKG_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"

OUT_APP="${1:-./dist/AgyPoolBar.app}"
RAW_VERSION="${2:-${AGY_POOL_VERSION:-0.1.0}}"
VERSION="${RAW_VERSION#v}"

(
  cd "${PKG_DIR}"
  swift build -c release
)

BIN_DIR="$(cd "${PKG_DIR}" && swift build -c release --show-bin-path)"
BIN_PATH="${BIN_DIR}/AgyPoolBar"

if [[ ! -x "${BIN_PATH}" ]]; then
  echo "error: built binary not found at ${BIN_PATH}" >&2
  exit 1
fi

rm -rf "${OUT_APP}"
mkdir -p "${OUT_APP}/Contents/MacOS"
cp "${BIN_PATH}" "${OUT_APP}/Contents/MacOS/AgyPoolBar"
chmod +x "${OUT_APP}/Contents/MacOS/AgyPoolBar"

cat > "${OUT_APP}/Contents/Info.plist" <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>CFBundleDevelopmentRegion</key>
	<string>en</string>
	<key>CFBundleDisplayName</key>
	<string>AgyPoolBar</string>
	<key>CFBundleExecutable</key>
	<string>AgyPoolBar</string>
	<key>CFBundleIdentifier</key>
	<string>com.agypool.menubar</string>
	<key>CFBundleInfoDictionaryVersion</key>
	<string>6.0</string>
	<key>CFBundleName</key>
	<string>AgyPoolBar</string>
	<key>CFBundlePackageType</key>
	<string>APPL</string>
	<key>CFBundleShortVersionString</key>
	<string>${VERSION}</string>
	<key>CFBundleVersion</key>
	<string>${VERSION}</string>
	<key>LSMinimumSystemVersion</key>
	<string>14.0</string>
	<key>LSUIElement</key>
	<true/>
	<key>NSAppTransportSecurity</key>
	<dict>
		<key>NSAllowsLocalNetworking</key>
		<true/>
	</dict>
	<key>NSPrincipalClass</key>
	<string>NSApplication</string>
</dict>
</plist>
EOF

codesign --force --deep --sign - "${OUT_APP}"
echo "Bundled and ad-hoc signed ${OUT_APP} (version ${VERSION})"
