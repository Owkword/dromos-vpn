import DromosCore
import Foundation
import NetworkExtension
import UIKit

@MainActor
final class DromosTunnelController: ObservableObject {
    @Published var accessCode: String = ""
    @Published var status: NEVPNStatus = .disconnected
    @Published var statusText: String = "Remote Client Ready (10.7.0.2) • Enter code and tap Connect"
    @Published var activeHost: String = ""
    @Published var connectedSince: Date?
    @Published var publicIP: String = ""
    @Published var showLogs: Bool = false
    @Published var isError: Bool = false
    @Published var logs: [String] = [
        "[Dromos VPN iOS Ready] Standalone Cloud WebSocket Relay + Full-Tunnel Auto-DNS"
    ]

    private var manager: NETunnelProviderManager?
    private var statusObserver: NSObjectProtocol?
    private var pollTask: Task<Void, Never>?

    private let codeKey = "dromos_saved_code"

    private var tunnelBundleID: String {
        let base = Bundle.main.bundleIdentifier ?? "com.dromos.vpn"
        return "\(base).DromosPacketTunnel"
    }

    init() {
        accessCode = UserDefaults.standard.string(forKey: codeKey) ?? ""
        Task { await loadExistingManager() }
    }

    deinit {
        if let obs = statusObserver {
            NotificationCenter.default.removeObserver(obs)
        }
        pollTask?.cancel()
    }

    var isBusyOrConnected: Bool {
        status == .connected || status == .connecting || status == .reasserting
    }

    func updateCode(_ raw: String) {
        let digits = String(raw.filter(\.isNumber).prefix(6))
        if digits != accessCode {
            accessCode = digits
        }
        if digits.count == 6 {
            UserDefaults.standard.set(digits, forKey: codeKey)
        }
    }

    func pasteCode() {
        if let text = UIPasteboard.general.string {
            let digits = String(text.filter(\.isNumber).prefix(6))
            if !digits.isEmpty {
                updateCode(digits)
            }
        }
    }

    func toggleConnection() {
        if isBusyOrConnected {
            disconnect()
        } else {
            connect()
        }
    }

    func connect() {
        let clean = accessCode.trimmingCharacters(in: .whitespacesAndNewlines)
        guard clean.count == 6, clean.allSatisfy(\.isNumber) else {
            isError = true
            statusText = "Please enter the 6-digit Home PC code"
            return
        }
        UserDefaults.standard.set(clean, forKey: codeKey)
        isError = false
        statusText = "Connecting to Home PC [\(clean)] via Cloud Relay..."
        appendLocalLog("[Starting] Activating standalone iOS Packet Tunnel for [\(clean)]...")

        Task {
            do {
                let mgr = try await ensureManagerConfigured(code: clean)
                try mgr.connection.startVPNTunnel(options: ["code": clean as NSString])
                syncStatus(from: mgr.connection)
                startExtensionLogPolling()
            } catch {
                self.isError = true
                self.statusText = "Failed to start VPN: \(error.localizedDescription)"
                self.appendLocalLog("[Error] \(error.localizedDescription)")
            }
        }
    }

    func disconnect() {
        appendLocalLog("[Stopped] Disconnecting tunnel...")
        manager?.connection.stopVPNTunnel()
        pollTask?.cancel()
        pollTask = nil
        connectedSince = nil
        activeHost = ""
        isError = false
        statusText = "Disconnected."
    }

    func checkPublicIP() {
        appendLocalLog("[IP Check] Querying external public IPv4...")
        Task {
            if let ip = await DromosRendezvous.fetchPublicIP() {
                self.publicIP = ip
                self.appendLocalLog("[IP Check] Public Internet IP: \(ip)")
            } else {
                self.appendLocalLog("[IP Check] Could not reach IP verification service.")
            }
        }
    }

    func clearLogs() {
        logs.removeAll()
    }

    private func loadExistingManager() async {
        do {
            let managers = try await NETunnelProviderManager.loadAllFromPreferences()
            if let existing = managers.first(where: {
                ($0.protocolConfiguration as? NETunnelProviderProtocol)?.providerBundleIdentifier == tunnelBundleID
            }) ?? managers.first {
                self.manager = existing
                observeStatus(for: existing.connection)
                syncStatus(from: existing.connection)
                if isBusyOrConnected {
                    startExtensionLogPolling()
                }
            }
        } catch {
            appendLocalLog("[Notice] Could not load VPN preferences yet: \(error.localizedDescription)")
        }
    }

    private func ensureManagerConfigured(code: String) async throws -> NETunnelProviderManager {
        let managers = try await NETunnelProviderManager.loadAllFromPreferences()
        let mgr = managers.first(where: {
            ($0.protocolConfiguration as? NETunnelProviderProtocol)?.providerBundleIdentifier == tunnelBundleID
        }) ?? NETunnelProviderManager()

        let proto = NETunnelProviderProtocol()
        proto.providerBundleIdentifier = tunnelBundleID
        proto.serverAddress = "Dromos Cloud WSS Relay"
        proto.providerConfiguration = ["code": code]

        mgr.localizedDescription = "Dromos VPN"
        mgr.protocolConfiguration = proto
        mgr.isEnabled = true

        try await mgr.saveToPreferences()
        try await mgr.loadFromPreferences()

        self.manager = mgr
        observeStatus(for: mgr.connection)
        return mgr
    }

    private func observeStatus(for connection: NEVPNConnection) {
        if let obs = statusObserver {
            NotificationCenter.default.removeObserver(obs)
        }
        statusObserver = NotificationCenter.default.addObserver(
            forName: .NEVPNStatusDidChange,
            object: connection,
            queue: .main
        ) { [weak self] note in
            guard let conn = note.object as? NEVPNConnection else { return }
            Task { @MainActor in
                self?.syncStatus(from: conn)
            }
        }
    }

    private func syncStatus(from connection: NEVPNConnection) {
        status = connection.status
        switch connection.status {
        case .connected:
            isError = false
            connectedSince = connection.connectedDate ?? Date()
            statusText = "Connected • Full Tunnel Active"
            startExtensionLogPolling()
        case .connecting:
            isError = false
            statusText = "Connecting to Home PC [\(accessCode)] via Cloud Relay..."
        case .reasserting:
            isError = false
            statusText = "Reconnecting via Cloud WebSocket Relay..."
        case .disconnecting:
            statusText = "Disconnecting..."
        case .disconnected, .invalid:
            connectedSince = nil
            activeHost = ""
            if !isError {
                statusText = "Remote Client Ready (10.7.0.2) • Enter code and tap Connect"
            }
        @unknown default:
            break
        }
    }

    private func startExtensionLogPolling() {
        pollTask?.cancel()
        pollTask = Task { [weak self] in
            while !Task.isCancelled {
                guard let self else { return }
                await self.fetchExtensionStatus()
                try? await Task.sleep(nanoseconds: 2_000_000_000)
            }
        }
    }

    private func fetchExtensionStatus() async {
        guard let session = manager?.connection as? NETunnelProviderSession, isBusyOrConnected else { return }
        let msg = Data("STATUS".utf8)
        let response: Data? = await withCheckedContinuation { cont in
            do {
                try session.sendProviderMessage(msg) { data in
                    cont.resume(returning: data)
                }
            } catch {
                cont.resume(returning: nil)
            }
        }
        guard let data = response,
              let snap = try? JSONDecoder().decode(TunnelStatusSnapshot.self, from: data) else {
            return
        }
        self.activeHost = snap.host
        if !snap.logs.isEmpty {
            self.logs = snap.logs
        }
    }

    private func appendLocalLog(_ line: String) {
        let df = DateFormatter()
        df.dateFormat = "HH:mm:ss"
        logs.append("\(df.string(from: Date())) \(line)")
        if logs.count > 120 {
            logs.removeFirst(logs.count - 120)
        }
    }
}
