#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "$0")/.." && pwd)"
MAC_DIR="$ROOT_DIR/macos"
DIST_DIR="$ROOT_DIR/dist"
BUILD_TMP="$(mktemp -d)"
trap 'rm -rf "$BUILD_TMP"' EXIT

mkdir -p "$DIST_DIR"
APP_DIR="$BUILD_TMP/Dromos VPN.app"
mkdir -p "$APP_DIR/Contents/MacOS" "$APP_DIR/Contents/Resources"

echo "[1/6] Building Universal2 Go engine (homevpn: arm64 + amd64)..."
pushd "$ROOT_DIR/engine" >/dev/null
CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -ldflags="-s -w" -o "$BUILD_TMP/homevpn-arm64" .
CGO_ENABLED=0 GOOS=darwin GOARCH=amd64 go build -ldflags="-s -w" -o "$BUILD_TMP/homevpn-amd64" .
popd >/dev/null
lipo -create -output "$APP_DIR/Contents/MacOS/homevpn" "$BUILD_TMP/homevpn-arm64" "$BUILD_TMP/homevpn-amd64"
chmod +x "$APP_DIR/Contents/MacOS/homevpn"

echo "[2/6] Bundling official macOS cloudflared (arm64 + amd64)..."
curl -fsSL "https://github.com/cloudflare/cloudflared/releases/latest/download/cloudflared-darwin-arm64.tgz" -o "$BUILD_TMP/cf-arm64.tgz"
curl -fsSL "https://github.com/cloudflare/cloudflared/releases/latest/download/cloudflared-darwin-amd64.tgz" -o "$BUILD_TMP/cf-amd64.tgz"
mkdir -p "$BUILD_TMP/cf_arm" "$BUILD_TMP/cf_x64"
tar -xzf "$BUILD_TMP/cf-arm64.tgz" -C "$BUILD_TMP/cf_arm"
tar -xzf "$BUILD_TMP/cf-amd64.tgz" -C "$BUILD_TMP/cf_x64"
lipo -create -output "$APP_DIR/Contents/MacOS/cloudflared" "$BUILD_TMP/cf_arm/cloudflared" "$BUILD_TMP/cf_x64/cloudflared"
chmod +x "$APP_DIR/Contents/MacOS/cloudflared"

echo "[3/6] Compiling Universal2 Native Swift AppKit + WKWebView shell..."
swiftc -O -target arm64-apple-macosx12.0 -framework Cocoa -framework WebKit \
  "$MAC_DIR/Sources/main.swift" -o "$BUILD_TMP/DromosVPN-arm64"
swiftc -O -target x86_64-apple-macosx12.0 -framework Cocoa -framework WebKit \
  "$MAC_DIR/Sources/main.swift" -o "$BUILD_TMP/DromosVPN-x86_64"
lipo -create -output "$APP_DIR/Contents/MacOS/DromosVPN" "$BUILD_TMP/DromosVPN-arm64" "$BUILD_TMP/DromosVPN-x86_64"
chmod +x "$APP_DIR/Contents/MacOS/DromosVPN"

echo "[4/6] Generating AppIcon.icns and copying UI resources..."
ICONSET="$BUILD_TMP/AppIcon.iconset"
mkdir -p "$ICONSET"
SRC_LOGO="$ROOT_DIR/docs/assets/logo.png"
for sz in 16 32 64 128 256 512; do
  sips -z $sz $sz "$SRC_LOGO" --out "$ICONSET/icon_${sz}x${sz}.png" >/dev/null
  dbl=$((sz * 2))
  sips -z $dbl $dbl "$SRC_LOGO" --out "$ICONSET/icon_${sz}x${sz}@2x.png" >/dev/null
done
iconutil -c icns "$ICONSET" -o "$APP_DIR/Contents/Resources/AppIcon.icns"

cp "$MAC_DIR/Info.plist" "$APP_DIR/Contents/Info.plist"
cp "$MAC_DIR/Resources/ui.html" "$APP_DIR/Contents/Resources/ui.html"
cp "$SRC_LOGO" "$APP_DIR/Contents/Resources/logo.png"

echo "[5/6] Ad-hoc signing Dromos VPN.app..."
codesign --force --deep --sign - "$APP_DIR"

echo "[6/6] Packaging Dromos_VPN_macOS.dmg (Drag-to-Applications)..."
DMG_STAGE="$BUILD_TMP/dmg_stage"
mkdir -p "$DMG_STAGE"
cp -R "$APP_DIR" "$DMG_STAGE/"
ln -s /Applications "$DMG_STAGE/Applications"
OUT_DMG="$DIST_DIR/Dromos_VPN_macOS.dmg"
rm -f "$OUT_DMG"
hdiutil create -volname "Dromos VPN" -srcfolder "$DMG_STAGE" -ov -format UDZO "$OUT_DMG" >/dev/null
echo "Built macOS Universal DMG: $OUT_DMG ($(du -h "$OUT_DMG" | awk '{print $1}'))"
