import CryptoKit
import Darwin
import Foundation

public struct ResolvedHomePC: Sendable, Equatable {
    public let code: String
    public let host: String
    public let port: Int
    public let fingerprint: String
    public let timestamp: Int64

    public init(code: String, host: String, port: Int, fingerprint: String, timestamp: Int64) {
        self.code = code
        self.host = host
        self.port = port
        self.fingerprint = fingerprint
        self.timestamp = timestamp
    }

    public var wssURL: URL? {
        let str = port == 443 ? "wss://\(host)/tunnel" : "wss://\(host):\(port)/tunnel"
        return URL(string: str)
    }
}

public struct TunnelStatusSnapshot: Codable, Sendable {
    public let state: String
    public let host: String
    public let transport: String
    public let logs: [String]

    public init(state: String, host: String, transport: String, logs: [String]) {
        self.state = state
        self.host = host
        self.transport = transport
        self.logs = logs
    }
}

public enum DromosRendezvousError: LocalizedError, Sendable {
    case invalidCode
    case notFound(String)
    case invalidEndpoint

    public var errorDescription: String? {
        switch self {
        case .invalidCode:
            return "Enter the 6-digit Home PC code."
        case .notFound(let code):
            return "Could not find an active Home PC WSS Relay for code [\(code)]. Make sure Home PC Host is connected."
        case .invalidEndpoint:
            return "Resolved endpoint was missing a valid wss:// relay address."
        }
    }
}

public enum DromosRendezvous {
    private static let ntfyRelays = [
        "https://ntfy.sh",
        "https://ntfy.envs.net",
        "https://ntfy.tedomum.net",
        "https://ntfy.hostux.net"
    ]

    private static let pipingRelays = [
        "https://ppng.io",
        "https://piping.nwtgck.org"
    ]

    private struct Candidate: Sendable {
        let token: String
        let ts: Int64
    }

    public static func deriveTopic(code: String) -> String {
        let clean = code.trimmingCharacters(in: .whitespacesAndNewlines)
        let digest = SHA256.hash(data: Data("HomeVPN-Phase5-Rendezvous-Topic-v1:\(clean)".utf8))
        let prefix = digest.prefix(12).map { String(format: "%02x", $0) }.joined()
        return "hvpn5_\(prefix)"
    }

    public static func deriveKey(code: String) -> SymmetricKey {
        let clean = code.trimmingCharacters(in: .whitespacesAndNewlines)
        let digest = SHA256.hash(data: Data("HomeVPN-Phase5-Rendezvous-Key-v1:\(clean)".utf8))
        return SymmetricKey(data: digest)
    }

    /// Extracts the best wss:// token (preferring .trycloudflare.com) and ignores legacy direct IP:port tokens.
    public static func extractWSSToken(from tokenList: String) -> String? {
        var fallback: String?
        for rawPart in tokenList.split(separator: ";") {
            let cand = rawPart.trimmingCharacters(in: .whitespacesAndNewlines)
            guard !cand.isEmpty, cand.contains("#") else { continue }
            let lower = cand.lowercased()
            guard lower.hasPrefix("wss://") || lower.hasPrefix("ws://") else { continue }
            if lower.contains(".trycloudflare.com") {
                return cand
            }
            if fallback == nil {
                fallback = cand
            }
        }
        return fallback
    }

    public static func decryptPayload(code: String, line: String) -> (String, Int64)? {
        guard let range = line.range(of: "HVPN5:") else { return nil }
        var token = String(line[range.upperBound...]).trimmingCharacters(in: .whitespacesAndNewlines)
        if let cut = token.firstIndex(where: { $0 == " " || $0 == "\t" || $0 == "\r" || $0 == "\n" || $0 == "\"" || $0 == "'" }) {
            token = String(token[..<cut])
        }
        guard let raw = decodeBase64URL(token), raw.count > 28 else { return nil }

        let key = deriveKey(code: code)
        let nonceData = raw.prefix(12)
        let tagData = raw.suffix(16)
        let cipherData = raw.dropFirst(12).dropLast(16)

        guard let nonce = try? AES.GCM.Nonce(data: nonceData),
              let box = try? AES.GCM.SealedBox(nonce: nonce, ciphertext: cipherData, tag: tagData),
              let plainData = try? AES.GCM.open(box, using: key),
              let plain = String(data: plainData, encoding: .utf8) else {
            return nil
        }

        let parts = plain.split(separator: "|", maxSplits: 1, omittingEmptySubsequences: false)
        guard parts.count == 2 else { return nil }
        let ts = Int64(parts[0].trimmingCharacters(in: .whitespacesAndNewlines)) ?? 0
        let payload = parts[1].trimmingCharacters(in: .whitespacesAndNewlines)
        guard let wss = extractWSSToken(from: payload) else { return nil }
        return (wss, ts)
    }

    private static func decodeBase64URL(_ input: String) -> Data? {
        var s = input
            .replacingOccurrences(of: "-", with: "+")
            .replacingOccurrences(of: "_", with: "/")
        let rem = s.count % 4
        if rem > 0 {
            s += String(repeating: "=", count: 4 - rem)
        }
        return Data(base64Encoded: s)
    }

    public static func resolve(
        code: String,
        sendWakeFirst: Bool = false,
        log: @escaping @Sendable (String) -> Void
    ) async throws -> ResolvedHomePC {
        let clean = code.trimmingCharacters(in: .whitespacesAndNewlines)
        guard clean.count == 6, clean.allSatisfy(\.isNumber) else {
            throw DromosRendezvousError.invalidCode
        }

        let topic = deriveTopic(code: clean)
        log("[CodeRelay] Looking up Home PC WSS Relay for [\(clean)]...")

        if sendWakeFirst {
            await sendWakePing(topic: topic)
            try? await Task.sleep(nanoseconds: 800_000_000)
        }

        if let best = await pollNtfyRelays(code: clean, topic: topic) {
            log("[CodeRelay] Resolved Home PC WSS Relay!")
            return try parseResolved(code: clean, candidate: best)
        }

        log("[CodeRelay] Sending wake ping to Home PC [\(clean)]...")
        await sendWakePing(topic: topic)

        for attempt in 1...4 {
            try await Task.sleep(nanoseconds: 1_500_000_000)
            if let best = await pollNtfyRelays(code: clean, topic: topic) {
                log("[CodeRelay] Resolved Home PC on attempt \(attempt)!")
                return try parseResolved(code: clean, candidate: best)
            }
            if let pip = await pollPipingOnce(code: clean, topic: topic) {
                log("[CodeRelay] Resolved Home PC via backup relay!")
                return try parseResolved(code: clean, candidate: pip)
            }
        }

        throw DromosRendezvousError.notFound(clean)
    }

    private static func parseResolved(code: String, candidate: Candidate) throws -> ResolvedHomePC {
        let parts = candidate.token.split(separator: "#", maxSplits: 1)
        guard parts.count == 2 else { throw DromosRendezvousError.invalidEndpoint }
        var endpoint = String(parts[0]).trimmingCharacters(in: .whitespacesAndNewlines)
        let fp = String(parts[1]).trimmingCharacters(in: .whitespacesAndNewlines).lowercased()

        if let idx = endpoint.range(of: "://") {
            endpoint = String(endpoint[idx.upperBound...])
        }
        while endpoint.hasSuffix("/") { endpoint.removeLast() }

        let host: String
        let port: Int
        if let colon = endpoint.lastIndex(of: ":"), let p = Int(endpoint[endpoint.index(after: colon)...]) {
            host = String(endpoint[..<colon])
            port = p
        } else {
            host = endpoint
            port = 443
        }
        guard !host.isEmpty, !fp.isEmpty else { throw DromosRendezvousError.invalidEndpoint }

        return ResolvedHomePC(
            code: code,
            host: host,
            port: port,
            fingerprint: fp,
            timestamp: candidate.ts
        )
    }

    public static func resolveIPv4Address(host: String) -> String? {
        var hints = addrinfo()
        hints.ai_family = AF_INET
        hints.ai_socktype = SOCK_STREAM
        var res: UnsafeMutablePointer<addrinfo>?
        guard getaddrinfo(host, nil, &hints, &res) == 0, let first = res else {
            return nil
        }
        defer { freeaddrinfo(res) }
        var cur: UnsafeMutablePointer<addrinfo>? = first
        while let info = cur {
            if info.pointee.ai_family == AF_INET, let sa = info.pointee.ai_addr {
                var addr = sa.withMemoryRebound(to: sockaddr_in.self, capacity: 1) { $0.pointee.sin_addr }
                var buf = [CChar](repeating: 0, count: Int(INET_ADDRSTRLEN))
                if inet_ntop(AF_INET, &addr, &buf, socklen_t(INET_ADDRSTRLEN)) != nil {
                    let ip = String(cString: buf)
                    if !ip.isEmpty { return ip }
                }
            }
            cur = info.pointee.ai_next
        }
        return nil
    }

    private static func sendWakePing(topic: String) async {
        await withTaskGroup(of: Void.self) { group in
            for base in ntfyRelays {
                group.addTask {
                    guard let url = URL(string: "\(base)/\(topic)_req") else { return }
                    var req = URLRequest(url: url, timeoutInterval: 4)
                    req.httpMethod = "POST"
                    req.httpBody = Data("REQ".utf8)
                    req.setValue("HomeVPN/5.0", forHTTPHeaderField: "User-Agent")
                    _ = try? await URLSession.shared.data(for: req)
                }
            }
        }
    }

    private static func pollNtfyRelays(code: String, topic: String) async -> Candidate? {
        let paths = [
            "/\(topic)/raw?poll=1&since=12h",
            "/\(topic)/json?poll=1&since=12h"
        ]
        return await withTaskGroup(of: Candidate?.self) { group in
            for base in ntfyRelays {
                for path in paths {
                    group.addTask {
                        guard let url = URL(string: base + path) else { return nil }
                        var req = URLRequest(url: url, timeoutInterval: 4.5)
                        req.setValue("HomeVPN/5.0", forHTTPHeaderField: "User-Agent")
                        guard let (data, _) = try? await URLSession.shared.data(for: req),
                              let text = String(data: data, encoding: .utf8) else {
                            return nil
                        }
                        var best: Candidate?
                        for line in text.split(whereSeparator: \.isNewline) {
                            if let (tok, ts) = decryptPayload(code: code, line: String(line)) {
                                if best == nil || ts >= (best?.ts ?? 0) {
                                    best = Candidate(token: tok, ts: ts)
                                }
                            }
                        }
                        return best
                    }
                }
            }

            var winner: Candidate?
            for await cand in group {
                guard let c = cand else { continue }
                if winner == nil || c.ts >= (winner?.ts ?? 0) {
                    winner = c
                }
            }
            return winner
        }
    }

    private static func pollPipingOnce(code: String, topic: String) async -> Candidate? {
        await withTaskGroup(of: Candidate?.self) { group in
            for base in pipingRelays {
                group.addTask {
                    guard let url = URL(string: "\(base)/\(topic)") else { return nil }
                    var req = URLRequest(url: url, timeoutInterval: 3.0)
                    req.setValue("HomeVPN/5.0", forHTTPHeaderField: "User-Agent")
                    guard let (data, _) = try? await URLSession.shared.data(for: req),
                          let text = String(data: data, encoding: .utf8),
                          let (tok, ts) = decryptPayload(code: code, line: text) else {
                        return nil
                    }
                    return Candidate(token: tok, ts: ts)
                }
            }
            for await cand in group {
                if let c = cand { return c }
            }
            return nil
        }
    }

    public static func fetchPublicIP() async -> String? {
        for u in ["https://api.ipify.org", "https://icanhazip.com", "https://checkip.amazonaws.com"] {
            guard let url = URL(string: u) else { continue }
            let req = URLRequest(url: url, timeoutInterval: 5)
            if let (data, _) = try? await URLSession.shared.data(for: req),
               let ip = String(data: data, encoding: .utf8)?.trimmingCharacters(in: .whitespacesAndNewlines),
               !ip.isEmpty {
                return ip
            }
        }
        return nil
    }
}
