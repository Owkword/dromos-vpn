import Cocoa
import WebKit

// ============================================================================
// Dromos VPN — Native macOS AppKit + WKWebView Shell (1:1 Windows Desktop UX)
// ============================================================================

class AppDelegate: NSObject, NSApplicationDelegate, NSWindowDelegate, WKScriptMessageHandler {
    var window: NSWindow!
    var webView: WKWebView!
    var statusItem: NSStatusItem!

    let appSupportDir: URL = {
        let base = FileManager.default.urls(for: .applicationSupportDirectory, in: .userDomainMask).first!
        let dir = base.appendingPathComponent("DromosVPN", isDirectory: true)
        try? FileManager.default.createDirectory(at: dir, withIntermediateDirectories: true)
        return dir
    }()

    var hostProcess: Process?
    var clientTailProcess: Process?
    var clientRunning = false
    var activeRole = "server" // "server" | "client"
    var activeCode = ""
    var isConnected = false
    var isConnecting = false
    var isLogOpen = false
    var connectedSince: TimeInterval = 0
    var uptimeTimer: Timer?

    let collapsedHeight: CGFloat = 452
    let expandedHeight: CGFloat = 682
    let windowWidth: CGFloat = 532

    func applicationDidFinishLaunching(_ notification: Notification) {
        NSApp.setActivationPolicy(.regular)
        setupMainMenu()
        setupStatusBar()
        setupWindow()
        loadInitialConfig()
    }

    func applicationShouldHandleReopen(_ sender: NSApplication, hasVisibleWindows flag: Bool) -> Bool {
        showMainWindow()
        return true
    }

    func applicationWillTerminate(_ notification: Notification) {
        stopTunnelSync()
    }

    func windowShouldClose(_ sender: NSWindow) -> Bool {
        // Minimize to Menu Bar when tunnel is active (exact Windows "Hide to Tray" UX)
        if hostProcess != nil || clientRunning {
            window.orderOut(nil)
            return false
        }
        NSApp.terminate(nil)
        return true
    }

    // MARK: - Window & WebView Setup

    func setupMainMenu() {
        let mainMenu = NSMenu()
        let appItem = NSMenuItem()
        let appMenu = NSMenu()
        appMenu.addItem(withTitle: "Show Dromos VPN", action: #selector(showMainWindow), keyEquivalent: "")
        appMenu.addItem(NSMenuItem.separator())
        appMenu.addItem(withTitle: "Quit Dromos VPN", action: #selector(quitApp), keyEquivalent: "q")
        appItem.submenu = appMenu
        mainMenu.addItem(appItem)

        let editItem = NSMenuItem()
        let editMenu = NSMenu(title: "Edit")
        editMenu.addItem(withTitle: "Cut", action: #selector(NSText.cut(_:)), keyEquivalent: "x")
        editMenu.addItem(withTitle: "Copy", action: #selector(NSText.copy(_:)), keyEquivalent: "c")
        editMenu.addItem(withTitle: "Paste", action: #selector(NSText.paste(_:)), keyEquivalent: "v")
        editMenu.addItem(withTitle: "Select All", action: #selector(NSText.selectAll(_:)), keyEquivalent: "a")
        editItem.submenu = editMenu
        mainMenu.addItem(editItem)

        NSApp.mainMenu = mainMenu
    }

    func setupStatusBar() {
        statusItem = NSStatusBar.system.statusItem(withLength: NSStatusItem.squareLength)
        if let btn = statusItem.button {
            if let resImg = Bundle.main.image(forResource: "logo") {
                resImg.size = NSSize(width: 18, height: 18)
                btn.image = resImg
            } else {
                btn.title = "▲"
            }
            btn.toolTip = "Dromos VPN"
        }
        let menu = NSMenu()
        menu.addItem(withTitle: "Open Dromos VPN", action: #selector(showMainWindow), keyEquivalent: "")
        menu.addItem(NSMenuItem.separator())
        menu.addItem(withTitle: "Disconnect & Quit", action: #selector(quitApp), keyEquivalent: "q")
        statusItem.menu = menu
    }

    func setupWindow() {
        let rect = NSRect(x: 0, y: 0, width: windowWidth, height: collapsedHeight)
        window = NSWindow(
            contentRect: rect,
            styleMask: [.titled, .closable, .miniaturizable, .fullSizeContentView],
            backing: .buffered,
            defer: false
        )
        window.title = "Dromos VPN"
        window.titleVisibility = .hidden
        window.titlebarAppearsTransparent = true
        window.isMovableByWindowBackground = true
        window.backgroundColor = NSColor(red: 0.024, green: 0.024, blue: 0.043, alpha: 1.0)
        window.appearance = NSAppearance(named: .darkAqua)
        window.delegate = self
        window.center()

        let cfg = WKWebViewConfiguration()
        cfg.userContentController.add(self, name: "dromos")
        cfg.preferences.setValue(true, forKey: "allowFileAccessFromFileURLs")

        webView = WKWebView(frame: window.contentView!.bounds, configuration: cfg)
        webView.autoresizingMask = [.width, .height]
        webView.setValue(false, forKey: "drawsBackground")
        window.contentView?.addSubview(webView)

        if let uiURL = Bundle.main.url(forResource: "ui", withExtension: "html") {
            webView.loadFileURL(uiURL, allowingReadAccessTo: uiURL.deletingLastPathComponent())
        }
        window.makeKeyAndOrderFront(nil)
        NSApp.activate(ignoringOtherApps: true)
    }

    @objc func showMainWindow() {
        window.makeKeyAndOrderFront(nil)
        NSApp.activate(ignoringOtherApps: true)
    }

    @objc func quitApp() {
        stopTunnelSync()
        NSApp.terminate(nil)
    }

    // MARK: - Config Persistence

    var configFile: URL { appSupportDir.appendingPathComponent("config.json") }
    var hostCodeFile: URL { appSupportDir.appendingPathComponent("host_code.txt") }
    var clientLogFile: URL { appSupportDir.appendingPathComponent("client_tunnel.log") }
    var clientPidFile: URL { appSupportDir.appendingPathComponent("client_tunnel.pid") }
    var launchAgentFile: URL {
        FileManager.default.homeDirectoryForCurrentUser
            .appendingPathComponent("Library/LaunchAgents/com.dromos.vpn.plist")
    }

    func getOrCreateHostCode() -> String {
        if let raw = try? String(contentsOf: hostCodeFile, encoding: .utf8) {
            let trimmed = raw.trimmingCharacters(in: .whitespacesAndNewlines)
            if trimmed.count == 6 && trimmed.allSatisfy({ $0.isNumber }) {
                return trimmed
            }
        }
        let code = String(format: "%06d", Int.random(in: 100000...999999))
        try? code.write(to: hostCodeFile, atomically: true, encoding: .utf8)
        return code
    }

    func loadInitialConfig() {
        activeCode = getOrCreateHostCode()
    }

    func readSavedPrefs() -> [String: Any] {
        if let data = try? Data(contentsOf: configFile),
           let obj = try? JSONSerialization.jsonObject(with: data) as? [String: Any] {
            return obj
        }
        return [:]
    }

    func savePrefs(_ updates: [String: Any]) {
        var cur = readSavedPrefs()
        for (k, v) in updates { cur[k] = v }
        if let data = try? JSONSerialization.data(withJSONObject: cur, options: .prettyPrinted) {
            try? data.write(to: configFile)
        }
    }

    // MARK: - JS Bridge (WKScriptMessageHandler)

    func userContentController(_ userContentController: WKUserContentController, didReceive message: WKScriptMessage) {
        guard let body = message.body as? [String: Any],
              let action = body["action"] as? String else { return }

        switch action {
        case "ready":
            let prefs = readSavedPrefs()
            let role = (prefs["role"] as? String) ?? "server"
            let clientCode = (prefs["clientCode"] as? String) ?? ""
            let hostCode = getOrCreateHostCode()
            let startAtLogin = FileManager.default.fileExists(atPath: launchAgentFile.path)
            sendToUI([
                "type": "init",
                "role": role,
                "hostCode": hostCode,
                "clientCode": clientCode,
                "startAtLogin": startAtLogin
            ])
            logUI("[Dromos VPN Ready] Static 6-Digit Pairing Code + Outbound Cloud WebSocket Relay active.")

        case "setRole":
            if let r = body["role"] as? String {
                activeRole = r
                savePrefs(["role": r])
            }

        case "saveClientCode":
            if let c = body["code"] as? String {
                savePrefs(["clientCode": c])
            }

        case "toggleConnect":
            let role = (body["role"] as? String) ?? activeRole
            let code = (body["code"] as? String) ?? ""
            if hostProcess != nil || clientRunning {
                stopTunnelAsync()
            } else {
                startTunnel(role: role, code: code)
            }

        case "toggleLog":
            let open = (body["open"] as? Bool) ?? !isLogOpen
            isLogOpen = open
            animateWindowHeight(open ? expandedHeight : collapsedHeight)

        case "copyText":
            if let txt = body["text"] as? String {
                NSPasteboard.general.clearContents()
                NSPasteboard.general.setString(txt, forType: .string)
            }

        case "pasteText":
            let txt = NSPasteboard.general.string(forType: .string) ?? ""
            sendToUI(["type": "clipboard", "text": txt])

        case "pingTunnel":
            runPingTunnel()

        case "checkPublicIP":
            runCheckPublicIP()

        case "setStartAtLogin":
            let enabled = (body["enabled"] as? Bool) ?? false
            setStartAtLogin(enabled)

        case "hideToTray":
            window.orderOut(nil)

        default:
            break
        }
    }

    func animateWindowHeight(_ targetHeight: CGFloat) {
        var frame = window.frame
        let delta = targetHeight - frame.size.height
        frame.origin.y -= delta
        frame.size.height = targetHeight
        window.setFrame(frame, display: true, animate: true)
    }

    func sendToUI(_ payload: [String: Any]) {
        guard let data = try? JSONSerialization.data(withJSONObject: payload),
              let json = String(data: data, encoding: .utf8) else { return }
        DispatchQueue.main.async {
            self.webView.evaluateJavaScript("window.onNativeMessage && window.onNativeMessage(\(json));", completionHandler: nil)
        }
    }

    func logUI(_ line: String, kind: String = "") {
        sendToUI(["type": "log", "line": line, "kind": kind])
    }

    func updateStateUI(status: String, connected: Bool, connecting: Bool, vip: String, isErr: Bool = false) {
        isConnected = connected
        isConnecting = connecting
        if connected && connectedSince == 0 {
            connectedSince = Date().timeIntervalSince1970
            startUptimeTimer()
        } else if !connected {
            connectedSince = 0
            stopUptimeTimer()
        }
        sendToUI([
            "type": "state",
            "status": status,
            "connected": connected,
            "connecting": connecting,
            "vip": vip,
            "isErr": isErr,
            "connectedSince": Int(connectedSince)
        ])
    }

    func startUptimeTimer() {
        DispatchQueue.main.async {
            self.uptimeTimer?.invalidate()
            self.uptimeTimer = Timer.scheduledTimer(withTimeInterval: 1.0, repeats: true) { [weak self] _ in
                guard let self = self, self.isConnected, self.connectedSince > 0 else { return }
                let secs = max(0, Int(Date().timeIntervalSince1970 - self.connectedSince))
                self.sendToUI(["type": "uptime", "seconds": secs])
            }
        }
    }

    func stopUptimeTimer() {
        DispatchQueue.main.async {
            self.uptimeTimer?.invalidate()
            self.uptimeTimer = nil
        }
    }

    // MARK: - Binary Paths

    func bundledBinary(_ name: String) -> String {
        let macOSDir = Bundle.main.bundleURL.appendingPathComponent("Contents/MacOS")
        return macOSDir.appendingPathComponent(name).path
    }

    func bundledCloudflared() -> String {
        #if arch(arm64)
        let archName = "cloudflared-arm64"
        #else
        let archName = "cloudflared-amd64"
        #endif
        let archPath = bundledBinary(archName)
        if FileManager.default.isExecutableFile(atPath: archPath) { return archPath }
        return bundledBinary("cloudflared")
    }

    // MARK: - Tunnel Lifecycle (Zero-Prompt Host Mode + Native Admin Prompt Client Mode)

    func startTunnel(role: String, code: String) {
        activeRole = role
        let homevpn = bundledBinary("homevpn")
        guard FileManager.default.isExecutableFile(atPath: homevpn) else {
            logUI("[Error] Bundled homevpn engine binary missing.", kind: "err")
            updateStateUI(status: "Engine binary missing", connected: false, connecting: false, vip: role == "server" ? "10.7.0.1" : "10.7.0.2", isErr: true)
            return
        }

        if role == "server" {
            let hostCode = getOrCreateHostCode()
            activeCode = hostCode
            let cfPath = bundledCloudflared()
            updateStateUI(status: "Starting Host [\(hostCode)]...", connected: false, connecting: true, vip: "10.7.0.1")
            logUI("[Starting] homevpn -mode server -notun -code \"\(hostCode)\" -cloudbridge=true")

            let proc = Process()
            proc.executableURL = URL(fileURLWithPath: homevpn)
            proc.arguments = [
                "-mode", "server",
                "-notun",
                "-code", hostCode,
                "-cloudbridge=true",
                "-datadir", appSupportDir.path,
                "-cloudflared", cfPath
            ]
            let pipe = Pipe()
            proc.standardOutput = pipe
            proc.standardError = pipe
            let stdinPipe = Pipe()
            proc.standardInput = stdinPipe

            pipe.fileHandleForReading.readabilityHandler = { [weak self] handle in
                let data = handle.availableData
                guard !data.isEmpty, let chunk = String(data: data, encoding: .utf8) else { return }
                for rawLine in chunk.components(separatedBy: .newlines) {
                    let line = rawLine.trimmingCharacters(in: .whitespacesAndNewlines)
                    if !line.isEmpty { self?.handleEngineLine(line, role: "server") }
                }
            }

            proc.terminationHandler = { [weak self] _ in
                pipe.fileHandleForReading.readabilityHandler = nil
                DispatchQueue.main.async {
                    self?.hostProcess = nil
                    self?.logUI("[Stopped] Host tunnel closed.")
                    self?.updateStateUI(status: "Ready to host • [\(hostCode)]", connected: false, connecting: false, vip: "10.7.0.1")
                }
            }

            do {
                try proc.run()
                hostProcess = proc
            } catch {
                logUI("[Error] Failed to launch host engine: \(error.localizedDescription)", kind: "err")
                updateStateUI(status: "Failed to start host", connected: false, connecting: false, vip: "10.7.0.1", isErr: true)
            }
        } else {
            let cleanCode = code.filter { $0.isNumber }
            guard cleanCode.count == 6 else {
                updateStateUI(status: "Enter your host device's 6-digit code.", connected: false, connecting: false, vip: "10.7.0.2", isErr: true)
                return
            }
            activeCode = cleanCode
            savePrefs(["clientCode": cleanCode])
            updateStateUI(status: "Authorizing macOS tunnel...", connected: false, connecting: true, vip: "10.7.0.2")
            logUI("[Starting] homevpn -mode client -code \"\(cleanCode)\" -ifname utun -fullroute=true")

            // Prepare clean log & pid files for privileged client session
            try? "".write(to: clientLogFile, atomically: true, encoding: .utf8)
            try? FileManager.default.removeItem(at: clientPidFile)

            let qHome = shellQuote(homevpn)
            let qData = shellQuote(appSupportDir.path)
            let qLog  = shellQuote(clientLogFile.path)
            let qPid  = shellQuote(clientPidFile.path)

            // Launch privileged homevpn client via macOS Touch ID / Admin prompt, streaming logs to clientLogFile
            let shellCmd = "nohup \(qHome) -mode client -code \(cleanCode) -ifname utun -fullroute=true -datadir \(qData) > \(qLog) 2>&1 & echo $! > \(qPid)"
            let appleScript = "do shell script \"\(escapeAppleScript(shellCmd))\" with administrator privileges with prompt \"Dromos VPN needs administrator access to create the virtual macOS VPN interface.\""

            DispatchQueue.global(qos: .userInitiated).async { [weak self] in
                let osa = Process()
                osa.executableURL = URL(fileURLWithPath: "/usr/bin/osascript")
                osa.arguments = ["-e", appleScript]
                let errPipe = Pipe()
                osa.standardError = errPipe
                do {
                    try osa.run()
                    osa.waitUntilExit()
                    if osa.terminationStatus != 0 {
                        let errMsg = String(data: errPipe.fileHandleForReading.readDataToEndOfFile(), encoding: .utf8) ?? "Cancelled"
                        DispatchQueue.main.async {
                            self?.logUI("[Cancelled] \(errMsg.trimmingCharacters(in: .whitespacesAndNewlines))", kind: "err")
                            self?.updateStateUI(status: "Authorization cancelled", connected: false, connecting: false, vip: "10.7.0.2", isErr: true)
                        }
                        return
                    }
                    DispatchQueue.main.async {
                        self?.clientRunning = true
                        self?.updateStateUI(status: "Connecting to host [\(cleanCode)]...", connected: false, connecting: true, vip: "10.7.0.2")
                        self?.startClientLogTail()
                    }
                } catch {
                    DispatchQueue.main.async {
                        self?.logUI("[Error] Could not invoke macOS authorization: \(error.localizedDescription)", kind: "err")
                        self?.updateStateUI(status: "Launch failed", connected: false, connecting: false, vip: "10.7.0.2", isErr: true)
                    }
                }
            }
        }
    }

    func startClientLogTail() {
        let tail = Process()
        tail.executableURL = URL(fileURLWithPath: "/usr/bin/tail")
        tail.arguments = ["-n", "+1", "-f", clientLogFile.path]
        let pipe = Pipe()
        tail.standardOutput = pipe
        pipe.fileHandleForReading.readabilityHandler = { [weak self] handle in
            let data = handle.availableData
            guard !data.isEmpty, let chunk = String(data: data, encoding: .utf8) else { return }
            for rawLine in chunk.components(separatedBy: .newlines) {
                let line = rawLine.trimmingCharacters(in: .whitespacesAndNewlines)
                if !line.isEmpty { self?.handleEngineLine(line, role: "client") }
            }
        }
        try? tail.run()
        clientTailProcess = tail
    }

    func handleEngineLine(_ line: String, role: String) {
        if line.hasPrefix("PAIRING_CODE=") {
            let code = String(line.dropFirst("PAIRING_CODE=".count)).trimmingCharacters(in: .whitespacesAndNewlines)
            if code.count == 6 {
                activeCode = code
                sendToUI(["type": "hostCode", "code": code])
            }
            return
        }
        if line.hasPrefix("CLOUD_PAIRING_TOKEN=") || line.hasPrefix("VLESS_UUID=") {
            return
        }
        if line.hasPrefix("TUNNEL_RECONNECTING=") {
            let msg = String(line.dropFirst("TUNNEL_RECONNECTING=".count))
            updateStateUI(status: msg, connected: false, connecting: true, vip: "10.7.0.2")
            return
        }

        let isOk = line.contains("READY!") || line.contains("ESTABLISHED") || line.contains("Client connected") || line.contains("iPhone connected")
        let isErr = line.contains("ERROR") || line.contains("failed") || line.contains("Failed")
        logUI(line, kind: isErr ? "err" : (isOk ? "ok" : ""))

        if role == "server" {
            if line.contains("6-Digit Access Code") && line.contains("active") {
                updateStateUI(status: "Host Online • Waiting for client [\(activeCode)]", connected: true, connecting: false, vip: "10.7.0.1")
            } else if line.contains("Client connected") || line.contains("iPhone connected") {
                updateStateUI(status: "Host Active • Client Connected [\(activeCode)]", connected: true, connecting: false, vip: "10.7.0.1")
            } else if line.contains("session ended") || line.contains("disconnected") {
                updateStateUI(status: "Host Online • Waiting for client [\(activeCode)]", connected: true, connecting: false, vip: "10.7.0.1")
            }
        } else {
            if line.contains("TUNNEL ESTABLISHED") {
                updateStateUI(status: "Connected • [\(activeCode)]", connected: true, connecting: false, vip: "10.7.0.2")
            } else if line.contains("Original macOS network routes restored") {
                updateStateUI(status: "Client Ready • [\(activeCode)]", connected: false, connecting: false, vip: "10.7.0.2")
            }
        }
    }

    func stopTunnelAsync() {
        if let proc = hostProcess {
            proc.terminate()
            hostProcess = nil
            updateStateUI(status: "Ready to host • [\(activeCode)]", connected: false, connecting: false, vip: "10.7.0.1")
            return
        }
        if clientRunning {
            clientTailProcess?.terminate()
            clientTailProcess = nil
            clientRunning = false
            updateStateUI(status: "Disconnecting...", connected: false, connecting: true, vip: "10.7.0.2")
            DispatchQueue.global(qos: .userInitiated).async { [weak self] in
                self?.killPrivilegedClient()
                DispatchQueue.main.async {
                    self?.logUI("[Stopped] Client tunnel closed & macOS routes restored.")
                    self?.updateStateUI(status: "Client Ready • [\(self?.activeCode ?? "")]", connected: false, connecting: false, vip: "10.7.0.2")
                }
            }
        }
    }

    func stopTunnelSync() {
        if let proc = hostProcess {
            proc.terminate()
            proc.waitUntilExit()
            hostProcess = nil
        }
        if clientRunning {
            clientTailProcess?.terminate()
            clientTailProcess = nil
            clientRunning = false
            killPrivilegedClient()
        }
    }

    func killPrivilegedClient() {
        let pidStr = (try? String(contentsOf: clientPidFile, encoding: .utf8))?.trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
        var cmd = "route -n delete -net 0.0.0.0/1 10.7.0.1 >/dev/null 2>&1; route -n delete -net 128.0.0.0/1 10.7.0.1 >/dev/null 2>&1; dscacheutil -flushcache >/dev/null 2>&1; killall -HUP mDNSResponder >/dev/null 2>&1"
        if !pidStr.isEmpty && pidStr.allSatisfy({ $0.isNumber }) {
            cmd = "kill -TERM \(pidStr) >/dev/null 2>&1; sleep 0.6; kill -KILL \(pidStr) >/dev/null 2>&1; " + cmd
        } else {
            cmd = "pkill -TERM -f 'homevpn -mode client' >/dev/null 2>&1; sleep 0.6; " + cmd
        }
        let osa = Process()
        osa.executableURL = URL(fileURLWithPath: "/usr/bin/osascript")
        osa.arguments = ["-e", "do shell script \"\(escapeAppleScript(cmd))\" with administrator privileges"]
        try? osa.run()
        osa.waitUntilExit()
        try? FileManager.default.removeItem(at: clientPidFile)
    }

    // MARK: - Utilities (Ping, Public IP, Launch at Login)

    func runPingTunnel() {
        let target = (activeRole == "server") ? "10.7.0.2" : "10.7.0.1"
        logUI("[Ping] Testing tunnel peer \(target)...")
        DispatchQueue.global(qos: .userInitiated).async { [weak self] in
            let p = Process()
            p.executableURL = URL(fileURLWithPath: "/sbin/ping")
            p.arguments = ["-c", "2", "-W", "1500", target]
            let pipe = Pipe()
            p.standardOutput = pipe
            p.standardError = pipe
            try? p.run()
            p.waitUntilExit()
            let out = String(data: pipe.fileHandleForReading.readDataToEndOfFile(), encoding: .utf8) ?? ""
            if p.terminationStatus == 0 {
                let summary = out.components(separatedBy: .newlines).first(where: { $0.contains("time=") }) ?? "Reply received"
                self?.logUI("[Ping] OK (\(target)): \(summary.trimmingCharacters(in: .whitespaces))", kind: "ok")
            } else {
                self?.logUI("[Ping] No reply from \(target) (make sure both devices are connected).", kind: "err")
            }
        }
    }

    func runCheckPublicIP() {
        logUI("[IP Check] Querying external public IPv4...")
        DispatchQueue.global(qos: .userInitiated).async { [weak self] in
            for urlStr in ["https://api.ipify.org", "https://icanhazip.com"] {
                guard let url = URL(string: urlStr) else { continue }
                var req = URLRequest(url: url, timeoutInterval: 5)
                req.cachePolicy = .reloadIgnoringLocalAndRemoteCacheData
                let sem = DispatchSemaphore(value: 0)
                var ipFound = ""
                URLSession.shared.dataTask(with: req) { data, resp, _ in
                    if let d = data, let s = String(data: d, encoding: .utf8)?.trimmingCharacters(in: .whitespacesAndNewlines), !s.isEmpty {
                        ipFound = s
                    }
                    sem.signal()
                }.resume()
                sem.wait()
                if !ipFound.isEmpty {
                    self?.logUI("[IP Check] Current Public Internet IP: \(ipFound)", kind: "ok")
                    return
                }
            }
            self?.logUI("[IP Check] Could not reach IP verification service.", kind: "err")
        }
    }

    func setStartAtLogin(_ enabled: Bool) {
        let dir = launchAgentFile.deletingLastPathComponent()
        try? FileManager.default.createDirectory(at: dir, withIntermediateDirectories: true)
        if enabled {
            let appPath = Bundle.main.executablePath ?? "/Applications/Dromos VPN.app/Contents/MacOS/DromosVPN"
            let plist = """
            <?xml version="1.0" encoding="UTF-8"?>
            <!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
            <plist version="1.0">
            <dict>
                <key>Label</key><string>com.dromos.vpn</string>
                <key>ProgramArguments</key><array><string>\(appPath)</string></array>
                <key>RunAtLoad</key><true/>
            </dict>
            </plist>
            """
            try? plist.write(to: launchAgentFile, atomically: true, encoding: .utf8)
            logUI("[Startup] Start at Login enabled.")
        } else {
            try? FileManager.default.removeItem(at: launchAgentFile)
            logUI("[Startup] Start at Login disabled.")
        }
    }

    func shellQuote(_ s: String) -> String {
        return "'" + s.replacingOccurrences(of: "'", with: "'\\''") + "'"
    }

    func escapeAppleScript(_ s: String) -> String {
        return s.replacingOccurrences(of: "\\", with: "\\\\").replacingOccurrences(of: "\"", with: "\\\"")
    }
}

let app = NSApplication.shared
let delegate = AppDelegate()
app.delegate = delegate
app.run()
