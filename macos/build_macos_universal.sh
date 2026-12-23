#!/usr/bin/env bash
set -euo pipefail

# Builds a 100% Universal (Apple Silicon arm64 + Intel x86_64) Dromos VPN.app
# packaged cleanly into dist/Dromos_VPN_macOS.zip on Linux (zero macOS runner queue!).
ROOT_DIR="$(cd "$(dirname "$0")/.." && pwd)"
DIST_DIR="$ROOT_DIR/dist"
BUILD_TMP="$(mktemp -d)"
trap 'rm -rf "$BUILD_TMP"' EXIT

mkdir -p "$DIST_DIR"
APP_DIR="$BUILD_TMP/Dromos VPN.app"
mkdir -p "$APP_DIR/Contents/MacOS" "$APP_DIR/Contents/Resources"

echo "[1/5] Cross-compiling Universal Go engine (darwin/arm64 + darwin/amd64)..."
pushd "$ROOT_DIR/engine" >/dev/null
CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -ldflags="-s -w" -o "$APP_DIR/Contents/MacOS/homevpn-arm64" .
CGO_ENABLED=0 GOOS=darwin GOARCH=amd64 go build -ldflags="-s -w" -o "$APP_DIR/Contents/MacOS/homevpn-amd64" .
popd >/dev/null

echo "[2/5] Cross-compiling Universal macOS GUI controller (darwin/arm64 + darwin/amd64)..."
cp "$ROOT_DIR/docs/assets/logo.png" "$ROOT_DIR/macos/gui/logo.png"
pushd "$ROOT_DIR/macos/gui" >/dev/null
CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -ldflags="-s -w" -o "$APP_DIR/Contents/MacOS/dromos-gui-arm64" .
CGO_ENABLED=0 GOOS=darwin GOARCH=amd64 go build -ldflags="-s -w" -o "$APP_DIR/Contents/MacOS/dromos-gui-amd64" .
popd >/dev/null

echo "[3/5] Bundling official macOS cloudflared (arm64 + amd64)..."
curl -fsSL "https://github.com/cloudflare/cloudflared/releases/latest/download/cloudflared-darwin-arm64.tgz" -o "$BUILD_TMP/cf-arm64.tgz"
curl -fsSL "https://github.com/cloudflare/cloudflared/releases/latest/download/cloudflared-darwin-amd64.tgz" -o "$BUILD_TMP/cf-amd64.tgz"
mkdir -p "$BUILD_TMP/cf_arm" "$BUILD_TMP/cf_x64"
tar -xzf "$BUILD_TMP/cf-arm64.tgz" -C "$BUILD_TMP/cf_arm"
tar -xzf "$BUILD_TMP/cf-amd64.tgz" -C "$BUILD_TMP/cf_x64"
cp "$BUILD_TMP/cf_arm/cloudflared" "$APP_DIR/Contents/MacOS/cloudflared-arm64"
cp "$BUILD_TMP/cf_x64/cloudflared" "$APP_DIR/Contents/MacOS/cloudflared-amd64"

echo "[4/5] Writing Universal arch dispatcher, Info.plist & genuine Apple AppIcon.icns..."
cat > "$APP_DIR/Contents/MacOS/DromosVPN" <<'EOF'
#!/bin/sh
DIR="$(cd "$(dirname "$0")" && pwd)"
ARCH="$(uname -m)"
if [ "$ARCH" = "arm64" ]; then
  exec "$DIR/dromos-gui-arm64" "$@"
else
  exec "$DIR/dromos-gui-amd64" "$@"
fi
EOF
chmod +x "$APP_DIR/Contents/MacOS/DromosVPN" \
         "$APP_DIR/Contents/MacOS/dromos-gui-arm64" \
         "$APP_DIR/Contents/MacOS/dromos-gui-amd64" \
         "$APP_DIR/Contents/MacOS/homevpn-arm64" \
         "$APP_DIR/Contents/MacOS/homevpn-amd64" \
         "$APP_DIR/Contents/MacOS/cloudflared-arm64" \
         "$APP_DIR/Contents/MacOS/cloudflared-amd64"

cp "$ROOT_DIR/macos/Info.plist" "$APP_DIR/Contents/Info.plist"
cp "$ROOT_DIR/docs/assets/logo.png" "$APP_DIR/Contents/Resources/logo.png"

# Build spec-compliant Apple .icns file (ic08 = 256x256 PNG) cleanly in Python
python3 - "$ROOT_DIR/docs/assets/logo.png" "$APP_DIR/Contents/Resources/AppIcon.icns" <<'PY'
import struct, sys
png_data = open(sys.argv[1], "rb").read()
chunk = b"ic08" + struct.pack(">I", len(png_data) + 8) + png_data
icns = b"icns" + struct.pack(">I", len(chunk) + 8) + chunk
open(sys.argv[2], "wb").write(icns)
PY

echo "[5/5] Packaging Dromos_VPN_macOS.zip (preserving macOS +x permissions)..."
OUT_ZIP="$DIST_DIR/Dromos_VPN_macOS.zip"
rm -f "$OUT_ZIP"
pushd "$BUILD_TMP" >/dev/null
zip -r -y -q "$OUT_ZIP" "Dromos VPN.app"
popd >/dev/null
echo "Built Universal macOS App: $OUT_ZIP ($(du -h "$OUT_ZIP" | awk '{print $1}'))"
