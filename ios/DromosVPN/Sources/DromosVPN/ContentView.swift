import NetworkExtension
import SwiftUI

struct ContentView: View {
    @StateObject private var vm = DromosTunnelController()

    var body: some View {
        ZStack {
            LinearGradient(
                colors: [DromosTheme.bgObsidian, Color(red: 0.06, green: 0.03, blue: 0.13), DromosTheme.bgObsidian],
                startPoint: .topLeading,
                endPoint: .bottomTrailing
            )
            .ignoresSafeArea()

            ScrollView {
                VStack(spacing: 16) {
                    headerView
                    heroCardView
                    statusPillView
                    toolsRowView
                    if vm.showLogs {
                        logsCardView
                    }
                }
                .padding(.horizontal, 18)
                .padding(.top, 20)
                .padding(.bottom, 32)
            }
        }
    }

    private var headerView: some View {
        HStack {
            VStack(alignment: .leading, spacing: 4) {
                Text("DROMOS VPN")
                    .font(.system(size: 24, weight: .bold, design: .rounded))
                    .tracking(2)
                    .foregroundStyle(
                        LinearGradient(
                            colors: [.white, DromosTheme.accentBright],
                            startPoint: .leading,
                            endPoint: .trailing
                        )
                    )
                Text("CLOUD WEBSOCKET RELAY • AUTO-DNS PRESERVED")
                    .font(.caption2.weight(.semibold))
                    .tracking(1.0)
                    .foregroundStyle(DromosTheme.textSecondary)
            }
            Spacer()
            if vm.status == .connected {
                telemetryBadge("10.7.0.2", highlight: false)
                telemetryBadge("WSS", highlight: true)
            }
        }
    }

    private var heroCardView: some View {
        NeonCard(active: vm.isBusyOrConnected) {
            VStack(alignment: .leading, spacing: 14) {
                Text("ENTER HOME PC 6-DIGIT CODE")
                    .font(.caption.weight(.bold))
                    .tracking(1.2)
                    .foregroundStyle(DromosTheme.accentBright)

                HStack(spacing: 10) {
                    TextField("000000", text: Binding(
                        get: { vm.accessCode },
                        set: { vm.updateCode($0) }
                    ))
                    .keyboardType(.numberPad)
                    .disabled(vm.isBusyOrConnected)
                    .font(.system(size: 28, weight: .bold, design: .monospaced))
                    .multilineTextAlignment(.center)
                    .foregroundStyle(DromosTheme.textPrimary)
                    .padding(.vertical, 12)
                    .background(
                        RoundedRectangle(cornerRadius: 12, style: .continuous)
                            .fill(DromosTheme.bgField)
                            .overlay(
                                RoundedRectangle(cornerRadius: 12, style: .continuous)
                                    .stroke(DromosTheme.accent.opacity(0.45), lineWidth: 1)
                            )
                    )

                    Button {
                        vm.pasteCode()
                    } label: {
                        Text("Paste")
                            .font(.subheadline.weight(.semibold))
                            .foregroundStyle(DromosTheme.textPrimary)
                            .padding(.horizontal, 14)
                            .padding(.vertical, 14)
                            .background(
                                RoundedRectangle(cornerRadius: 12, style: .continuous)
                                    .fill(DromosTheme.accent.opacity(0.22))
                                    .overlay(
                                        RoundedRectangle(cornerRadius: 12, style: .continuous)
                                            .stroke(DromosTheme.accentBright.opacity(0.5), lineWidth: 1)
                                    )
                            )
                    }
                    .disabled(vm.isBusyOrConnected)
                }

                Button {
                    vm.toggleConnection()
                } label: {
                    VStack(spacing: 4) {
                        HStack(spacing: 10) {
                            if vm.status == .connecting || vm.status == .reasserting {
                                ProgressView().tint(.white)
                            } else {
                                Image(systemName: vm.isBusyOrConnected ? "stop.circle.fill" : "power")
                                    .font(.title3.weight(.bold))
                            }
                            Text(vm.isBusyOrConnected ? "Disconnect" : "Connect")
                                .font(.title3.weight(.bold))
                        }
                        Text(buttonSubtext)
                            .font(.caption2.weight(.semibold))
                            .tracking(1.1)
                            .opacity(0.85)
                    }
                    .frame(maxWidth: .infinity)
                    .padding(.vertical, 18)
                    .foregroundStyle(.white)
                    .background(
                        RoundedRectangle(cornerRadius: 14, style: .continuous)
                            .fill(
                                LinearGradient(
                                    colors: vm.isBusyOrConnected
                                        ? [Color(red: 0.72, green: 0.14, blue: 0.30), Color(red: 0.45, green: 0.08, blue: 0.22)]
                                        : [DromosTheme.accent, DromosTheme.accentGlow],
                                    startPoint: .topLeading,
                                    endPoint: .bottomTrailing
                                )
                            )
                            .shadow(
                                color: (vm.isBusyOrConnected ? DromosTheme.danger : DromosTheme.accent).opacity(0.42),
                                radius: 14,
                                y: 5
                            )
                    )
                }

                if !vm.activeHost.isEmpty {
                    HStack {
                        Text("Relay:")
                            .font(.caption2.weight(.semibold))
                            .foregroundStyle(DromosTheme.textMuted)
                        Text(vm.activeHost)
                            .font(.caption2.monospaced())
                            .foregroundStyle(DromosTheme.textSecondary)
                            .lineLimit(1)
                            .truncationMode(.middle)
                    }
                }
            }
        }
    }

    private var buttonSubtext: String {
        switch vm.status {
        case .connected:
            return "TUNNEL ACTIVE • TAP TO STOP"
        case .connecting, .reasserting:
            return "ESTABLISHING WSS LINK..."
        default:
            return "START FULL TUNNEL"
        }
    }

    private var statusPillView: some View {
        HStack(spacing: 10) {
            Circle()
                .fill(statusDotColor)
                .frame(width: 9, height: 9)
                .shadow(color: statusDotColor.opacity(0.85), radius: 6)

            Text(vm.statusText)
                .font(.footnote.weight(.medium))
                .foregroundStyle(vm.isError ? DromosTheme.danger : DromosTheme.textPrimary)
                .lineLimit(2)

            Spacer()

            if let since = vm.connectedSince, vm.status == .connected {
                TimelineView(.periodic(from: since, by: 1)) { ctx in
                    let sec = max(0, Int(ctx.date.timeIntervalSince(since)))
                    let h = sec / 3600
                    let m = (sec % 3600) / 60
                    let s = sec % 60
                    telemetryBadge(String(format: "%02d:%02d:%02d", h, m, s), highlight: true)
                }
            } else if !vm.publicIP.isEmpty {
                telemetryBadge(vm.publicIP, highlight: false)
            }
        }
        .padding(.horizontal, 14)
        .padding(.vertical, 12)
        .background(
            RoundedRectangle(cornerRadius: 12, style: .continuous)
                .fill(DromosTheme.bgCard)
                .overlay(
                    RoundedRectangle(cornerRadius: 12, style: .continuous)
                        .stroke(vm.isError ? DromosTheme.danger.opacity(0.6) : DromosTheme.accent.opacity(0.35), lineWidth: 1)
                )
        )
    }

    private var statusDotColor: Color {
        if vm.isError { return DromosTheme.danger }
        switch vm.status {
        case .connected: return DromosTheme.success
        case .connecting, .reasserting: return DromosTheme.accentBright
        default: return DromosTheme.textMuted
        }
    }

    private func telemetryBadge(_ text: String, highlight: Bool) -> some View {
        Text(text)
            .font(.caption2.monospaced().bold())
            .foregroundStyle(highlight ? .white : DromosTheme.accentBright)
            .padding(.horizontal, 8)
            .padding(.vertical, 4)
            .background(
                RoundedRectangle(cornerRadius: 6, style: .continuous)
                    .fill(highlight ? DromosTheme.accentGlow.opacity(0.7) : DromosTheme.bgField)
                    .overlay(
                        RoundedRectangle(cornerRadius: 6, style: .continuous)
                            .stroke(DromosTheme.accentBright.opacity(highlight ? 0.8 : 0.28), lineWidth: 1)
                    )
            )
    }

    private var toolsRowView: some View {
        HStack(spacing: 10) {
            Button {
                vm.checkPublicIP()
            } label: {
                Label("Check Public IP", systemImage: "globe")
                    .font(.footnote.weight(.semibold))
                    .frame(maxWidth: .infinity)
                    .padding(.vertical, 12)
                    .foregroundStyle(DromosTheme.textPrimary)
                    .background(
                        RoundedRectangle(cornerRadius: 11, style: .continuous)
                            .fill(DromosTheme.bgCard)
                            .overlay(RoundedRectangle(cornerRadius: 11).stroke(DromosTheme.accent.opacity(0.3), lineWidth: 1))
                    )
            }

            Button {
                withAnimation(.easeInOut(duration: 0.2)) {
                    vm.showLogs.toggle()
                }
            } label: {
                Label(vm.showLogs ? "Live Tunnel ▴" : "Live Tunnel ▾", systemImage: "terminal")
                    .font(.footnote.weight(.semibold))
                    .frame(maxWidth: .infinity)
                    .padding(.vertical, 12)
                    .foregroundStyle(DromosTheme.textPrimary)
                    .background(
                        RoundedRectangle(cornerRadius: 11, style: .continuous)
                            .fill(DromosTheme.bgCard)
                            .overlay(RoundedRectangle(cornerRadius: 11).stroke(DromosTheme.accent.opacity(0.3), lineWidth: 1))
                    )
            }
        }
    }

    private var logsCardView: some View {
        NeonCard(active: false) {
            VStack(alignment: .leading, spacing: 8) {
                HStack {
                    Text("LIVE TUNNEL CONSOLE")
                        .font(.caption2.weight(.bold))
                        .tracking(1.1)
                        .foregroundStyle(DromosTheme.accentBright)
                    Spacer()
                    Button("Clear") { vm.clearLogs() }
                        .font(.caption2.weight(.semibold))
                        .foregroundStyle(DromosTheme.textSecondary)
                }
                VStack(alignment: .leading, spacing: 4) {
                    ForEach(Array(vm.logs.enumerated()), id: \.offset) { _, line in
                        Text(line)
                            .font(.system(size: 11, design: .monospaced))
                            .foregroundStyle(
                                line.contains("[Error]") ? DromosTheme.danger :
                                (line.contains("ESTABLISHED") ? DromosTheme.success : DromosTheme.textSecondary)
                            )
                            .frame(maxWidth: .infinity, alignment: .leading)
                    }
                }
            }
        }
    }
}
