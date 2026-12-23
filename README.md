# Dromos VPN

**Self-hosted personal VPN** that routes your remote laptop or iPhone through your own home Windows PC using a **static 6-digit pairing code**—while keeping your remote device's Wi-Fi DNS on **Automatic**.

- **100% Free & Self-Hosted** — No subscriptions, no credit card, no \$99 Apple Developer cert, no third-party App Store VPN apps, and no 7-day sideloading expiration.
- **Windows ↔ Windows** — Outbound HTTPS/443 Cloud WebSocket Relay (`cloudflared`) with persistent sleep/wake auto-reconnect and transparent Automatic-DNS NAT.
- **iPhone ↔ Windows** — Built-in native iOS **IKEv2/ESP + MOBIKE** responder with automatic router **UPnP**, signed **WinDivert** WFP packet capture, an offline-first **Home Screen Web App**, 1-tap **Shortcuts** auto-return, and full live **RGB theme & icon customization**.

| Quick Links | URL |
| :--- | :--- |
| **Windows Installer & Releases** | [Download Latest Release (`v1.0.8`)](https://github.com/Owkword/dromos-vpn/releases/latest) |
| **iPhone Setup & Web App** | [https://owkword.github.io/dromos-vpn/](https://owkword.github.io/dromos-vpn/) |
| **1-Tap iOS Toggle Shortcut** | [Add `Dromos VPN` Shortcut (iCloud)](https://www.icloud.com/shortcuts/eb916df94a3d411b957645f15f953af3) |

---

## Quick Start

### 1. Set Up Your Host Device (Windows Home PC)
1. Download **`Dromos_VPN_Setup.exe`** from the [Releases page](https://github.com/Owkword/dromos-vpn/releases/latest) and run it on the Windows PC you want to route traffic through.
2. Open **Dromos VPN**, select **Host Device (Server)**, and click **Connect**.
3. Copy your permanent **6-digit Host Code** and leave the Host PC online.
   - Windows clients connect over outbound HTTPS (port `443`)—no router setup needed.
   - For iPhone 5G / away-from-home connections, Dromos automatically maps UDP `500` & `4500` on your home router via **UPnP**.

---

### 2. Connect from a Remote Windows PC / Laptop
1. Download and run **`Dromos_VPN_Setup.exe`** from the [Releases page](https://github.com/Owkword/dromos-vpn/releases/latest).
2. Switch to **Remote Device (Client)**, enter your Host's **6-digit code**, and click **Connect**.
3. Your traffic now exits through your Home PC while keeping Wi-Fi DNS on **Automatic**, and the tunnel automatically recovers after laptop sleep/wake.

---

### 3. Connect from an iPhone (Zero App Store Apps)
1. Open **[https://owkword.github.io/dromos-vpn/](https://owkword.github.io/dromos-vpn/)** in **Safari** on your iPhone.
2. Enter your Host's **6-digit code** and wait for the **Host Online & Ready** badge.
3. Tap **Install Dromos VPN** → tap **Allow** → open **Settings → General → VPN & Device Management → Dromos VPN → Install**.
   - *Note: iOS displays "Not Signed" for free self-hosted profiles—this is normal.*
4. Tap **Add 1-Tap Toggle Shortcut** (Step 2 on the setup page, or use the [direct iCloud Shortcut link](https://www.icloud.com/shortcuts/eb916df94a3d411b957645f15f953af3)) to add the 1-action **`Dromos VPN`** toggle shortcut.
5. Open the new **Dromos VPN** app on your Home Screen and tap the **Connect** orb.
   - Toggles native iOS IKEv2/ESP (`MOBIKE`) VPN and automatically returns straight into the Dromos Home Screen app (`webapp://`).
   - Cached offline via Service Worker so the app opens and toggles even on restricted school/work Wi-Fi where `github.io` is blocked.
   - Live **Connect / Disconnect** state and session uptime timer sync directly from your Host PC.

#### Customizing Colors & Home Screen Icon (Anytime)
Once set up, switch to the **Setup & Icon** tab inside the iPhone app:
- Choose **Default**, **Gold**, **Glass**, or **Pick RGB** (color wheel + live R/G/B sliders) to recolor the entire app UI in real time—no reinstall required.
- Tap **Upload Photo** to use a custom image for your icon.
- *(Optional)* Tap **Install Updated Home Screen Icon Profile (Optional)** if you also want to install an updated iPhone Home Screen icon without touching your existing VPN profile.

---

## How It Works

- **6-Digit Code Rendezvous (`HVPN5`):** The Host encrypts its live endpoint & identity fingerprint using AES-256-GCM derived from your 6-digit code and publishes only ciphertext to public relay topics—never plain IP addresses or keys.
- **Windows Tunnel (`10.7.0.2` → `10.7.0.1`):** Pure-WSS tunnel over outbound `cloudflared` (port `443`) using WinTUN + a full-cone UDP/TCP/ICMP NAT and transparent Port-53 DNS proxy so remote Wi-Fi stays on Automatic DHCP DNS.
- **iPhone Native IKEv2/ESP (`10.7.0.3` → `10.7.0.1`):** Pure-Go RFC 7296 IKEv2 + RFC 4106 `AES-256-GCM-16` / `ECP-256` / `MOBIKE` responder inside `homevpn.exe`, paired with embedded Microsoft-signed **WinDivert 2.2.2** WFP interception so inbound UDP `500`/`4500` ESP packets are handled before Windows' built-in IPsec stack swallows them.
- **iOS Zero-Cert App Shell:** A full-screen iOS Web Clip (`docs/`) installed alongside the IKEv2 profile via `.mobileconfig`, triggering the native iOS VPN toggle via Apple Shortcuts `x-callback-url` with `webapp://` auto-return.

---

## Repository Layout

| Path | Description |
| :--- | :--- |
| [`DromosVPN.cs`](DromosVPN.cs) | Unified single-file C# Windows desktop app, installer (`Dromos_VPN_Setup.exe`), and full-wipe uninstaller (`Dromos_VPN_Uninstall.exe`). |
| [`engine/`](engine/) | Go VPN engine (`homevpn.exe`): `main.go` (WSS relay, Auto-DNS NAT, `/ios/info`, `/ios/profile`), `ikev2.go` (native iOS IKEv2/ESP/MOBIKE responder), `ikev2_windivert_windows.go` (signed WinDivert WFP capture), `upnp.go` (auto router UDP 500/4500 forwarding), `ios_app.html`, and `main_test.go`. |
| [`docs/`](docs/) | Live GitHub Pages iPhone Web App ([owkword.github.io/dromos-vpn](https://owkword.github.io/dromos-vpn/)): `index.html`, offline-first Service Worker (`sw.js`), `manifest.json`, and `assets/logo.png`. |
| [`relay/`](relay/) | *(Optional)* Stateless blind UDP `500`/`4500` relay (`main.go`, `main_test.go`, `deploy_oracle_free.sh`) for self-hosting on a VPS if your home ISP uses CGNAT and blocks UPnP/port forwarding. |

---

## Troubleshooting & Advanced Notes

- **iPhone connects on Home Wi-Fi, but not on 5G / away from home:**
  - Make sure **UPnP** is enabled on your home router, OR manually forward **UDP `500` and UDP `4500`** on your router to your Home PC's local IP.
  - If your ISP uses **CGNAT** (no public IPv4 on your router), you can optionally run [`relay/`](relay/) on any Linux VPS and enter its hostname under **Advanced → Server / Relay Address**.
- **Clean Uninstall (Windows):** Run **`Dromos_VPN_Uninstall.exe`** from [Releases](https://github.com/Owkword/dromos-vpn/releases/latest) to cleanly remove the app, virtual adapters, and saved config.
