import SwiftUI

enum DromosTheme {
    static let bgObsidian = Color(red: 0.035, green: 0.035, blue: 0.067)
    static let bgCard = Color(red: 0.067, green: 0.067, blue: 0.125)
    static let bgField = Color(red: 0.047, green: 0.047, blue: 0.094)

    static let accent = Color(red: 0.569, green: 0.278, blue: 0.996)
    static let accentBright = Color(red: 0.761, green: 0.545, blue: 1.000)
    static let accentGlow = Color(red: 0.435, green: 0.173, blue: 0.910)

    static let textPrimary = Color(red: 0.953, green: 0.933, blue: 1.000)
    static let textSecondary = Color(red: 0.675, green: 0.651, blue: 0.780)
    static let textMuted = Color(red: 0.467, green: 0.447, blue: 0.580)

    static let success = Color(red: 0.290, green: 0.910, blue: 0.620)
    static let danger = Color(red: 0.980, green: 0.340, blue: 0.460)
}

struct NeonCard<Content: View>: View {
    let active: Bool
    @ViewBuilder let content: Content

    var body: some View {
        content
            .padding(16)
            .background(
                RoundedRectangle(cornerRadius: 16, style: .continuous)
                    .fill(DromosTheme.bgCard)
                    .overlay(
                        RoundedRectangle(cornerRadius: 16, style: .continuous)
                            .stroke(
                                active ? DromosTheme.accentBright.opacity(0.75) : DromosTheme.accent.opacity(0.28),
                                lineWidth: active ? 1.4 : 1.0
                            )
                    )
                    .shadow(
                        color: active ? DromosTheme.accentGlow.opacity(0.35) : Color.black.opacity(0.35),
                        radius: active ? 16 : 8,
                        y: 4
                    )
            )
    }
}
