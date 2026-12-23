#!/usr/bin/env bash
set -euo pipefail

export PATH="$HOME/.local/share/swiftly/bin:$PATH"

SRC_DIR="/mnt/c/Users/owkwo/.gemini/antigravity/scratch/dromos-vpn/ios/DromosVPN"
WORK_DIR="$HOME/dromos-vpn-ios-build"
OUT_WIN_DIR="/mnt/c/Users/owkwo/.gemini/antigravity/scratch/dromos-vpn/ios/dist"

echo "[1/3] Copying project into WSL native filesystem for fast SwiftPM compilation..."
rm -rf "$WORK_DIR"
mkdir -p "$WORK_DIR" "$OUT_WIN_DIR"
cp -R "$SRC_DIR/." "$WORK_DIR/"

cd "$WORK_DIR"

echo "[2/3] Building DromosVPN.ipa with xtool..."
# Builds and packages the .ipa (signed with your xtool Apple ID or ready for SideStore)
xtool dev build --ipa

echo "[3/3] Copying built .ipa back to Windows folder..."
IPA_PATH="$(find "$WORK_DIR" -maxdepth 4 -name '*.ipa' | head -n 1 || true)"
if [ -n "$IPA_PATH" ] && [ -f "$IPA_PATH" ]; then
  cp -f "$IPA_PATH" "$OUT_WIN_DIR/DromosVPN.ipa"
  echo ""
  echo "SUCCESS! Exported IPA to Windows:"
  echo "  C:\\Users\\owkwo\\.gemini\\antigravity\\scratch\\dromos-vpn\\ios\\dist\\DromosVPN.ipa"
  echo ""
  echo "Install options:"
  echo "  1) Transfer DromosVPN.ipa to iPhone (iCloud Drive / Files) and open in SideStore!"
  echo "  2) Or plug iPhone in via USB (usbipd) and run 'cd $WORK_DIR && xtool dev'"
else
  echo "Build finished, checking .app bundle to pack Payload/DromosVPN.ipa..."
  APP_PATH="$(find "$WORK_DIR" -maxdepth 5 -name '*.app' -type d | head -n 1 || true)"
  if [ -n "$APP_PATH" ]; then
    STAGE="$WORK_DIR/_ipa_stage"
    rm -rf "$STAGE"
    mkdir -p "$STAGE/Payload"
    cp -R "$APP_PATH" "$STAGE/Payload/"
    (cd "$STAGE" && zip -qr "$OUT_WIN_DIR/DromosVPN.ipa" Payload)
    echo "SUCCESS! Packed IPA at:"
    echo "  C:\\Users\\owkwo\\.gemini\\antigravity\\scratch\\dromos-vpn\\ios\\dist\\DromosVPN.ipa"
  else
    echo "Could not locate generated .ipa or .app bundle. Inspect output above."
    exit 1
  fi
fi
