import DromosCore
import Foundation
import Network
import NetworkExtension

public final class DromosPacketTunnelProvider: NEPacketTunnelProvider, @unchecked Sendable {
    private let stateQueue = DispatchQueue(label: "com.dromos.vpn.tunnel.state")
    private var webSocketTask: URLSessionWebSocketTask?
    private var urlSession: URLSession?
    private var pathMonitor: NWPathMonitor?

    private var accessCode: String = ""
    private var lastResolved: ResolvedHomePC?
    private var activeHost: String = ""
    private var statusLabel: String = "Disconnected"
    private var logRing: [String] = []

    private var isStopping = false
    private var isReconnecting = false
    private var tunReaderStarted = false
    private var sessionGen: UInt64 = 0

    public override func startTunnel(options: [String: NSObject]?, completionHandler: @escaping (Error?) -> Void) {
        let cfgCode = (protocolConfiguration as? NETunnelProviderProtocol)?
            .providerConfiguration?["code"] as? String
            ?? (options?["code"] as? String)
            ?? ""
        let cleanCode = cfgCode.trimmingCharacters(in: .whitespacesAndNewlines)
        guard cleanCode.count == 6, cleanCode.allSatisfy(\.isNumber) else {
            completionHandler(DromosRendezvousError.invalidCode)
            return
        }

        stateQueue.sync {
            self.isStopping = false
            self.isReconnecting = false
            self.accessCode = cleanCode
            self.statusLabel = "Connecting"
            self.logRing.removeAll()
        }
        appendLog("[Dromos iOS] Starting standalone WSS Packet Tunnel for [\(cleanCode)]...")

        Task {
            do {
                let resolved = try await DromosRendezvous.resolve(code: cleanCode) { [weak self] msg in
                    self?.appendLog(msg)
                }
                try await applyTunnelSettings(for: resolved)
                try openWebSocket(resolved: resolved)
                startPathMonitor()
                startTUNReadLoopIfNeeded()
                appendLog("TUNNEL ESTABLISHED via Cloud WebSocket Relay (\(resolved.host))! Virtual IP 10.7.0.2 active.")
                completionHandler(nil)
            } catch {
                appendLog("[Error] Start failed: \(error.localizedDescription)")
                completionHandler(error)
            }
        }
    }

    public override func stopTunnel(with reason: NEProviderStopReason, completionHandler: @escaping () -> Void) {
        appendLog("[Stopped] Tunnel closing (reason \(reason.rawValue)).")
        stateQueue.sync {
            self.isStopping = true
            self.sessionGen &+= 1
            self.statusLabel = "Disconnected"
            self.activeHost = ""
            self.pathMonitor?.cancel()
            self.pathMonitor = nil
            self.webSocketTask?.cancel(with: .normalClosure, reason: nil)
            self.webSocketTask = nil
            self.urlSession?.invalidateAndCancel()
            self.urlSession = nil
        }
        completionHandler()
    }

    public override func handleAppMessage(_ messageData: Data, completionHandler: ((Data?) -> Void)?) {
        let snapshot: TunnelStatusSnapshot = stateQueue.sync {
            TunnelStatusSnapshot(
                state: self.statusLabel,
                host: self.activeHost,
                transport: self.activeHost.isEmpty ? "" : "WSS",
                logs: self.logRing
            )
        }
        let encoded = try? JSONEncoder().encode(snapshot)
        completionHandler?(encoded)
    }

    public override func sleep(completionHandler: @escaping () -> Void) {
        appendLog("[Power] Device entering sleep...")
        completionHandler()
    }

    public override func wake() {
        appendLog("[Power] Device woke from sleep - verifying WSS tunnel...")
        triggerReconnect(reason: "Device woke from sleep")
    }

    private func applyTunnelSettings(for resolved: ResolvedHomePC) async throws {
        let remoteIP = DromosRendezvous.resolveIPv4Address(host: resolved.host) ?? "104.16.0.1"
        let settings = NEPacketTunnelNetworkSettings(tunnelRemoteAddress: remoteIP)
        settings.mtu = 1280

        let ipv4 = NEIPv4Settings(addresses: ["10.7.0.2"], subnetMasks: ["255.255.255.0"])
        ipv4.includedRoutes = [NEIPv4Route.default()]
        settings.ipv4Settings = ipv4

        // Tunnel-scoped DNS: leaves iOS Wi-Fi & 5G Automatic DNS untouched everywhere.
        // All DNS lookups inside the tunnel go to 10.7.0.1:53 and are transparently
        // resolved upstream by your Home PC's NAT/DNS engine.
        let dns = NEDNSSettings(servers: ["10.7.0.1"])
        dns.matchDomains = [""]
        settings.dnsSettings = dns

        try await setTunnelNetworkSettings(settings)
        appendLog("[Routing] Full-Tunnel active (10.7.0.2/24, MTU 1280, Auto-DNS preserved via 10.7.0.1).")
    }

    private func openWebSocket(resolved: ResolvedHomePC) throws {
        guard let url = resolved.wssURL else {
            throw DromosRendezvousError.invalidEndpoint
        }

        var req = URLRequest(url: url, timeoutInterval: 10)
        req.setValue(resolved.fingerprint, forHTTPHeaderField: "X-HomeVPN-Token")
        req.setValue("Mozilla/5.0 (iPhone; CPU iPhone OS 18_0 like Mac OS X)", forHTTPHeaderField: "User-Agent")

        let cfg = URLSessionConfiguration.ephemeral
        cfg.waitsForConnectivity = true
        cfg.timeoutIntervalForRequest = 15
        let sess = URLSession(configuration: cfg)
        let task = sess.webSocketTask(with: req)
        task.maximumMessageSize = 128 * 1024

        let myGen: UInt64 = stateQueue.sync {
            self.sessionGen &+= 1
            self.webSocketTask?.cancel(with: .goingAway, reason: nil)
            self.urlSession?.invalidateAndCancel()
            self.urlSession = sess
            self.webSocketTask = task
            self.lastResolved = resolved
            self.activeHost = resolved.host
            self.statusLabel = "Connected"
            self.isReconnecting = false
            return self.sessionGen
        }

        task.resume()
        receiveLoop(task: task, gen: myGen)
        pingLoop(task: task, gen: myGen)
    }

    private func startTUNReadLoopIfNeeded() {
        let shouldStart: Bool = stateQueue.sync {
            if self.tunReaderStarted { return false }
            self.tunReaderStarted = true
            return true
        }
        if shouldStart {
            readNextPackets()
        }
    }

    private func readNextPackets() {
        packetFlow.readPackets { [weak self] packets, protocols in
            guard let self else { return }
            let (stopping, task): (Bool, URLSessionWebSocketTask?) = self.stateQueue.sync {
                (self.isStopping, self.webSocketTask)
            }
            if stopping { return }

            if let task {
                for (pkt, proto) in zip(packets, protocols) where proto.int32Value == AF_INET && pkt.count >= 20 {
                    task.send(.data(pkt)) { [weak self] err in
                        if let err {
                            self?.triggerReconnect(reason: "WSS send error: \(err.localizedDescription)")
                        }
                    }
                }
            }
            self.readNextPackets()
        }
    }

    private func receiveLoop(task: URLSessionWebSocketTask, gen: UInt64) {
        task.receive { [weak self] result in
            guard let self else { return }
            let active: Bool = self.stateQueue.sync { !self.isStopping && self.sessionGen == gen }
            guard active else { return }

            switch result {
            case .success(.data(let data)):
                if data.count >= 20, (data[0] >> 4) == 4 {
                    self.packetFlow.writePackets([data], withProtocols: [NSNumber(value: AF_INET)])
                }
                self.receiveLoop(task: task, gen: gen)
            case .success:
                self.receiveLoop(task: task, gen: gen)
            case .failure(let err):
                self.triggerReconnect(reason: "WSS receive ended: \(err.localizedDescription)")
            }
        }
    }

    private func pingLoop(task: URLSessionWebSocketTask, gen: UInt64) {
        DispatchQueue.global(qos: .utility).asyncAfter(deadline: .now() + 10) { [weak self] in
            guard let self else { return }
            let active: Bool = self.stateQueue.sync { !self.isStopping && self.sessionGen == gen }
            guard active else { return }

            task.sendPing { [weak self] err in
                if let err {
                    self?.triggerReconnect(reason: "WSS keepalive ping failed: \(err.localizedDescription)")
                } else {
                    self?.pingLoop(task: task, gen: gen)
                }
            }
        }
    }

    private func startPathMonitor() {
        let monitor = NWPathMonitor()
        monitor.pathUpdateHandler = { [weak self] path in
            guard let self else { return }
            let (stopping, connected) = self.stateQueue.sync {
                (self.isStopping, self.webSocketTask?.state == .running)
            }
            if stopping { return }
            if path.status == .satisfied && !connected {
                self.triggerReconnect(reason: "Network path changed / restored")
            }
        }
        stateQueue.sync {
            self.pathMonitor?.cancel()
            self.pathMonitor = monitor
        }
        monitor.start(queue: DispatchQueue(label: "com.dromos.vpn.netpath"))
    }

    private func triggerReconnect(reason: String) {
        let shouldLaunch: Bool = stateQueue.sync {
            if self.isStopping || self.isReconnecting { return false }
            self.isReconnecting = true
            self.statusLabel = "Reconnecting"
            self.reasserting = true
            self.sessionGen &+= 1
            self.webSocketTask?.cancel(with: .goingAway, reason: nil)
            self.webSocketTask = nil
            return true
        }
        guard shouldLaunch else { return }

        appendLog("[Reconnect] \(reason) - reconnecting automatically...")

        Task {
            var delayNs: UInt64 = 1_000_000_000
            let maxDelayNs: UInt64 = 6_000_000_000

            while true {
                let (stopping, code, cached) = stateQueue.sync { (self.isStopping, self.accessCode, self.lastResolved) }
                if stopping { return }

                // Fast path: try last known good WSS host first
                if let cached {
                    do {
                        try await applyTunnelSettings(for: cached)
                        try openWebSocket(resolved: cached)
                        self.reasserting = false
                        appendLog("TUNNEL ESTABLISHED via Cloud WebSocket Relay (\(cached.host))!")
                        return
                    } catch {
                        appendLog("[Reconnect] Cached relay unavailable; refreshing from Code Relay...")
                    }
                }

                // Refresh live WSS host from 6-digit code rendezvous
                do {
                    let fresh = try await DromosRendezvous.resolve(code: code, sendWakeFirst: true) { [weak self] msg in
                        self?.appendLog(msg)
                    }
                    try await applyTunnelSettings(for: fresh)
                    try openWebSocket(resolved: fresh)
                    self.reasserting = false
                    appendLog("TUNNEL ESTABLISHED via Cloud WebSocket Relay (\(fresh.host))!")
                    return
                } catch {
                    appendLog("[Reconnect] \(error.localizedDescription) Retrying...")
                }

                try? await Task.sleep(nanoseconds: delayNs)
                delayNs = min(delayNs + 1_500_000_000, maxDelayNs)
            }
        }
    }

    private func appendLog(_ line: String) {
        let df = DateFormatter()
        df.dateFormat = "HH:mm:ss"
        let stamped = "\(df.string(from: Date())) \(line)"
        stateQueue.async {
            self.logRing.append(stamped)
            if self.logRing.count > 120 {
                self.logRing.removeFirst(self.logRing.count - 120)
            }
        }
    }
}
