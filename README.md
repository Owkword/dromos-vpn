# Dromos VPN

**Self-hosted personal VPN** that lets **Windows, macOS, Android phones, and Chromebooks** either **Host** (share their Wi-Fi / 5G internet) or **Connect** (route all traffic through any Host device) using a **static 6-digit pairing code**—while keeping your remote device's Wi-Fi DNS on **Automatic**.

- **100% Free & Self-Hosted** — No subscriptions, no credit card, no root, no \$99 Apple Developer cert, no third-party App Store VPN apps.
- **Any Device ↔ Any Device:** Host from Windows, macOS, an Android phone, or a Chromebook; connect from Windows, macOS, Android, Chromebook, or iPhone.
- **Persistent Auto-Reconnect & Automatic DNS:** Outbound HTTPS/443 Cloud WebSocket Relay (`cloudflared`) survives laptop sleep/wake and Wi-Fi ↔ 5G switches without ever editing Wi-Fi DNS settings.

## Downloads (`v1.1.0`)

| Platform | Capabilities | Direct Download |
| :--- | :--- | :--- |
| **Windows (64-bit)** | Host & Client | [**`Dromos_VPN_Setup.exe`**](https://github.com/Owkword/dromos-vpn/releases/latest/download/Dromos_VPN_Setup.exe) |
| **macOS (Apple Silicon & Intel)** | Host & Client | [**`Dromos_VPN_macOS.zip`**](https://github.com/Owkword/dromos-vpn/releases/latest/download/Dromos_VPN_macOS.zip) |
| **Android Phones & Tablets** | Host & Client *(no root)* | [**`DromosVPN-Android-Mobile.apk`**](https://github.com/Owkword/dromos-vpn/releases/latest/download/DromosVPN-Android-Mobile.apk) |
| **Chromebooks (Intel/AMD & ARM)** | Host & Client *(no root)* | [**`DromosVPN-Chromebook.apk`**](https://github.com/Owkword/dromos-vpn/releases/latest/download/DromosVPN-Chromebook.apk) |
| **iPhone (iOS)** | Client *(zero App Store apps)* | [**Open iPhone Web App**](https://owkword.github.io/dromos-vpn/) · [1-Tap iCloud Shortcut](https://www.icloud.com/shortcuts/eb916df94a3d411b957645f15f953af3) |

---

## Quick Start

### Windows (Host or Client)
1. Download and run [**`Dromos_VPN_Setup.exe`**](https://github.com/Owkword/dromos-vpn/releases/latest/download/Dromos_VPN_Setup.exe).
2. Open **Dromos VPN**:
   - **To Host:** Select **Host Device (Server)** → click **Connect** → share your **6-digit Host Code**.
   - **To Connect:** Select **Remote Device (Client)** → enter the Host's **6-digit code** → click **Connect**.
3. *(Clean Uninstall)* Run [**`Dromos_VPN_Uninstall.exe`**](https://github.com/Owkword/dromos-vpn/releases/latest/download/Dromos_VPN_Uninstall.exe).

---

### macOS (Apple Silicon & Intel Universal — Host or Client)
1. Download [**`Dromos_VPN_macOS.zip`**](https://github.com/Owkword/dromos-vpn/releases/latest/download/Dromos_VPN_macOS.zip) and double-click to extract **`Dromos VPN.app`** (drag it into **Applications**).
2. Open **`Dromos VPN.app`**.
   - *First-launch macOS Gatekeeper note:* Because this is a free open-source build without a paid Apple notarization cert, right-click **`Dromos VPN.app` → Open** (or go to **System Settings → Privacy & Security → Open Anyway**) once.
3. **To Host:** Select **Host Device (Server)** → click **Connect** *(runs completely rootless via pure-Go userspace NAT—no admin password needed!)*.
4. **To Connect:** Select **Remote Device (Client)** → enter the Host's **6-digit code** → click **Connect** → approve the native macOS Touch ID / Admin prompt to configure the virtual `utun` interface.

---

### Android Phones & Tablets (Host or Client — Zero Root)
1. Download [**`DromosVPN-Android-Mobile.apk`**](https://github.com/Owkword/dromos-vpn/releases/latest/download/DromosVPN-Android-Mobile.apk) on your Android device and tap to install *(allow "Install unknown apps" if prompted)*.
2. Open **Dromos VPN**:
   - **To Host (share your phone's Wi-Fi or 5G):** Switch to **Host Device** → tap **Connect** → share your **6-digit Host Code**. *(Zero root required—uses pure-Go userspace NAT + bundled `cloudflared`.)*
   - **To Connect:** Switch to **Remote Client** → enter the Host's **6-digit code** → tap **Connect** → tap **OK** on Android's one-time VPN connection prompt.
   - Runs as a persistent foreground service with a wake lock so it stays connected when your screen locks or switches Wi-Fi ↔ 5G.

---

### Chromebooks (Intel/AMD & ARM — Host or Client)
1. Enable Android apps (Google Play / ARC) on your Chromebook if not already enabled.
2. Download [**`DromosVPN-Chromebook.apk`**](https://github.com/Owkword/dromos-vpn/releases/latest/download/DromosVPN-Chromebook.apk) *(includes native `x86_64` + `arm64-v8a` binaries and a resizable desktop layout matching Windows)*.
3. Install the APK (via ChromeOS Linux/ADB `adb install DromosVPN-Chromebook.apk` or Developer Mode / Play Store sideloading), open **Dromos VPN**, choose **Host Device** or **Remote Client**, and click **Connect**.
   - ChromeOS automatically routes both Chrome browser tabs and Android apps through the active Dromos VPN tunnel while preserving Automatic Wi-Fi DNS.

---

### iPhone (iOS Client — Zero App Store Apps)
1. Open **[https://owkword.github.io/dromos-vpn/](https://owkword.github.io/dromos-vpn/)** in **Safari** on your iPhone.
2. Enter your Host's **6-digit code** and wait for the **Host Online & Ready** badge.
3. Tap **Install Dromos VPN** → tap **Allow** → open **Settings → General → VPN & Device Management → Dromos VPN → Install** *(iOS shows "Not Signed" for free self-hosted profiles—that's normal)*.
4. Tap **Add 1-Tap Toggle Shortcut** (Step 2 on the page, or [direct iCloud link](https://www.icloud.com/shortcuts/eb916df94a3d411b957645f15f953af3)).
5. Open the new **Dromos VPN** icon on your Home Screen and tap the **Connect** orb!
   - Uses native iOS **IKEv2/ESP + MOBIKE** and auto-returns straight into the standalone app (`webapp://`).
   - Cached offline via Service Worker so it still opens on restricted Wi-Fi where `github.io` is blocked.
   - **Customize anytime:** Switch to the **Setup & Icon** tab inside the app to pick **Default**, **Gold**, **Glass**, **Pick RGB** (live full-app recolor), or **Upload Photo**.

---

## How It Works

- **6-Digit Code Rendezvous (`HVPN5`):** Hosts encrypt their live WSS endpoint + identity fingerprint with AES-256-GCM derived from the 6-digit code and publish only ciphertext—never raw IPs or keys.
- **Cross-Platform Go Engine (`engine/`):**
  - **Windows / macOS / Android / Chromebook Client (`10.7.0.2`):** Pure-WSS tunnel over outbound `cloudflared` (port `443`) with persistent sleep/wake auto-reconnect and Automatic DHCP DNS preservation. Android/Chromebook clients bridge `VpnService` directly via a zero-root local packet bridge (`-tunbridge`).
  - **Windows / macOS / Android / Chromebook Host (`10.7.0.1`):** Full-cone UDP/TCP/ICMP NAT + transparent Port-53 DNS proxy. On macOS, Android, and Chromebooks, Host mode runs 100% rootless via an embedded pure-Go gVisor userspace TCP/IP NAT stack (`-notun`).
  - **iPhone Native IKEv2/ESP (`10.7.0.3`):** Pure-Go RFC 7296 IKEv2 + RFC 4106 `AES-256-GCM-16` / `ECP-256` / `MOBIKE` responder with embedded signed **WinDivert 2.2.2** WFP packet capture on Windows and automatic router **UPnP** UDP `500`/`4500` mapping.

---

## Repository Layout

| Path | Description |
| :--- | :--- |
| [`DromosVPN.cs`](DromosVPN.cs) | Single-file C# Windows desktop app, installer (`Dromos_VPN_Setup.exe`), and uninstaller (`Dromos_VPN_Uninstall.exe`). |
| [`engine/`](engine/) | Cross-platform Go VPN engine (`main.go`, `userspace_nat.go`, `tun_bridge.go`, `ikev2.go`, `ikev2_windivert_windows.go`, `upnp.go`, `main_test.go`). |
| [`macos/`](macos/) | Universal macOS app (`arm64` + `x86_64`): Go GUI controller (`macos/gui/`), optional Swift AppKit shell (`macos/Sources/`), and packager (`build_macos_universal.sh`). |
| [`android/`](android/) | Kotlin + `VpnService` Android project with two Gradle flavors: `mobile` (`DromosVPN-Android-Mobile.apk`) and `chromebook` (`DromosVPN-Chromebook.apk`). |
| [`docs/`](docs/) | Live GitHub Pages iPhone Home Screen Web App ([owkword.github.io/dromos-vpn](https://owkword.github.io/dromos-vpn/)), offline Service Worker (`sw.js`), and assets. |
| [`relay/`](relay/) | *(Optional)* Stateless blind UDP `500`/`4500` relay for behind-CGNAT iPhone hosting on a self-hosted Linux VPS. |
| [`.github/workflows/`](.github/workflows/build-releases.yml) | Automated GitHub Actions pipeline building macOS Universal, Android Mobile APK, and Chromebook APK releases. |
