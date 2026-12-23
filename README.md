# Dromos VPN

Self-hosted personal VPN with **6-digit pairing codes**, **Automatic Wi-Fi DNS preservation**, **WSS-only Cloud Relay (`trycloudflare.com`)** for Windows/macOS/Android, and **native iOS IKEv2/ESP + MOBIKE + customizable Home Screen Web Clip** for iPhones (iOS 17–27, \$0, zero App Store apps, never expires).

## Repository Layout

- `DromosVPN.cs` — Unified single-file Windows app, installer (`Dromos_VPN_Setup.exe`), and uninstaller (`Dromos_VPN_Uninstall.exe`) with embedded Go engine and Neon Ultraviolet UI.
- `engine/` — Go VPN engine (`homevpn.exe`):
  - `main.go` — Outbound `cloudflared` WSS tunnel (`10.7.0.2`), persistent sleep/wake auto-reconnect loop, active WSS keepalive, multi-client Auto-DNS NAT (`10.7.0.1`), `/vless` companion endpoint, and `/ios` web app + `/ios/profile` mobileconfig endpoint.
  - `ikev2.go` — Pure-Go RFC 7296 IKEv2 + RFC 4106 ESP (`AES-256-GCM-16`, `ECP-256`, `MOBIKE`) responder (`10.7.0.3`) supporting both direct UDP 500/4500 and the stateless blind UDP-4500 relay.
  - `main_test.go` — Unit tests covering WSS framing, `HVPN5` crypto, VLESS-WSS echo, and full IKEv2/ESP handshake round-trip.
- `ios-web/index.html` — Dromos iOS Home Screen Web App with persistent 6-digit code storage, **App Icon Studio** (8 themes + custom color pickers + Photo Library upload + custom label), `.mobileconfig` generator (`DisconnectOnIdle=0`, `EnableMobility=1`, optional `OnDemand`), and 1-tap iOS Shortcut toggle.
- `relay/` — Stateless blind UDP-500/4500 IKEv2/ESP relay (`main.go`, `main_test.go`, `deploy_oracle_free.sh`) for behind-CGNAT iOS hosting on Oracle Cloud Always Free (or any Linux VPS).
- `ios/DromosVPN/` — Optional standalone native SwiftUI + `NEPacketTunnelProvider` `xtool` project (for paid Apple Developer accounts / NetworkExtension signing certs) plus WSL2 `xtool` setup scripts.

## Quick Start

1. **Windows Home PC & Remote Laptop:** Download `Dromos_VPN_Setup.exe` from the **Releases** page and run it on both machines.
2. **iPhone (iOS 17–27, Zero App Store Apps):**
   - Start Host mode on your Home PC and open `https://<your-trycloudflare-url>/ios` in Safari on your iPhone (or host `ios-web/index.html` on GitHub Pages).
   - Customize your Home Screen icon in the **App Icon** tab, enter your relay/host address in **iPhone Setup**, and tap **Install Dromos VPN Profile**.
   - Add a 1-action iOS Shortcut named **`Dromos VPN`** (`Set VPN → Toggle → Dromos VPN`), then connect/disconnect from your Dromos Home Screen icon or iPhone Action Button.
