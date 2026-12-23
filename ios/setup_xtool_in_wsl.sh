#!/usr/bin/env bash
set -euo pipefail

echo "============================================================"
echo "  Dromos VPN iOS - xtool Setup inside WSL2 (Ubuntu)"
echo "============================================================"

echo "[1/4] Installing system prerequisites (usbmuxd, fuse, curl, unzip)..."
sudo apt-get update
sudo apt-get install -y \
  curl git unzip xz-utils \
  usbmuxd libimobiledevice-utils \
  libfuse2 || sudo apt-get install -y libfuse2t64 || true

echo "[2/4] Installing Swift toolchain via swiftly (official Swift installer)..."
if ! command -v swift >/dev/null 2>&1; then
  curl -L https://download.swift.org/swiftly/linux/swiftly-$(uname -m).tar.gz | tar -xzf - -C /tmp
  /tmp/swiftly init --assume-yes --skip-install
  export PATH="$HOME/.local/share/swiftly/bin:$PATH"
  swiftly install latest
  if ! grep -q 'swiftly/bin' "$HOME/.bashrc"; then
    echo 'export PATH="$HOME/.local/share/swiftly/bin:$PATH"' >> "$HOME/.bashrc"
  fi
fi
swift --version

echo "[3/4] Downloading latest xtool..."
ARCH="$(uname -m)"
curl -fL "https://github.com/xtool-org/xtool/releases/latest/download/xtool-${ARCH}.AppImage" -o /tmp/xtool
chmod +x /tmp/xtool
# Extract AppImage if FUSE isn't available in WSL kernel, otherwise install directly
if /tmp/xtool --version >/dev/null 2>&1; then
  sudo mv /tmp/xtool /usr/local/bin/xtool
else
  echo "FUSE unavailable in WSL; extracting AppImage to /opt/xtool..."
  rm -rf /tmp/squashfs-root
  (cd /tmp && /tmp/xtool --appimage-extract >/dev/null)
  sudo rm -rf /opt/xtool
  sudo mv /tmp/squashfs-root /opt/xtool
  sudo ln -sf /opt/xtool/AppRun /usr/local/bin/xtool
  rm -f /tmp/xtool
fi
xtool --version

echo ""
echo "[4/4] Running 'xtool setup'..."
echo "Before continuing, download an official Xcode .xip from:"
echo "  https://developer.apple.com/download/all/?q=Xcode"
echo "(Place it in your Windows Downloads folder, e.g. /mnt/c/Users/owkwo/Downloads/Xcode_*.xip)"
echo ""
xtool setup

echo ""
echo "Setup complete! Now build DromosVPN.ipa by running:"
echo "  bash /mnt/c/Users/owkwo/.gemini/antigravity/scratch/dromos-vpn/ios/build_ipa_in_wsl.sh"
