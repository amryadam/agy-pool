import SwiftUI

enum AppAppearance: String, CaseIterable, Sendable {
    case dark
    case light

    var displayName: String {
        switch self {
        case .dark: "Dark"
        case .light: "Light"
        }
    }

    var toggled: AppAppearance {
        switch self {
        case .dark: .light
        case .light: .dark
        }
    }

    var colorScheme: ColorScheme {
        switch self {
        case .dark: .dark
        case .light: .light
        }
    }
}

struct Theme: Sendable {
    let appearance: AppAppearance

    var isDark: Bool { appearance == .dark }

    // Surfaces (Juice v2 tokens)
    var ground: Color { isDark ? Color(hex: 0x000000) : Color(hex: 0xF5F5F7) }
    var surfaceCard: Color { isDark ? Color(hex: 0x111111) : Color(hex: 0xFFFFFF) }
    var surfaceHover: Color { isDark ? Color(hex: 0x181818) : Color(hex: 0xF0F0F2) }
    var pillBg: Color { isDark ? Color(hex: 0x1C1C1C) : Color(hex: 0xE5E5EA) }
    var tabActive: Color {
        isDark ? Color(hex: 0x444444, alpha: 0.33) : Color.black.opacity(0.08)
    }
    var trackBg: Color {
        isDark ? Color.white.opacity(0.12) : Color.black.opacity(0.08)
    }

    // Legacy aliases kept for DaemonTabView & shared callers
    var surfaceButton: Color { pillBg }
    var surfaceButtonHover: Color { surfaceHover }

    // Terminal Log Window (Juice v2 dark terminal aesthetic)
    var logBg: Color { Color(hex: 0x0B0B0C) }
    var logHeadTop: Color { Color(hex: 0x171717) }
    var logHeadBottom: Color { Color(hex: 0x0B0B0C) }
    var logBorder: Color { Color(hex: 0x2A2A2A) }
    var logTitle: Color { Color(hex: 0xE2E8F0) }
    var logText: Color { Color(hex: 0xB6B6B6) }
    var logTimestamp: Color { Color(hex: 0x6E6E73) }
    var logMeta: Color { Color(hex: 0x94A3B8) }

    // Active Hero Card (always inverted dark in both Dark and Light modes)
    var activeHeroBg: Color { Color(hex: 0x0D0D0D) }
    var activeHeroBorder: Color { Color(hex: 0x262626) }
    var activeCardBackground: Color { activeHeroBg }
    var activeCardInk: Color { Color(hex: 0xFFFFFF) }
    var activeCardText: Color { Color(hex: 0xF4F4F4) }
    var activeCardLabel: Color { Color(hex: 0xA3A3A3) }
    var activeCardMuted: Color { Color(hex: 0x888888) }
    var activeCardReset: Color { Color(hex: 0x737373) }
    var activeCardTrack: Color { Color.white.opacity(0.12) }

    // Borders
    var borderCard: Color { isDark ? Color(hex: 0x222222) : Color(hex: 0xE2E2E6) }
    var borderSubtle: Color { isDark ? Color(hex: 0x1A1A1A) : Color(hex: 0xE8E8EC) }
    var borderHover: Color { Color(hex: 0x888888, alpha: 0.35) }
    var borderRule: Color { isDark ? Color(hex: 0x2A2A2A) : Color(hex: 0xDCDCE0) }
    var borderLog: Color { logBorder }
    var borderActive: Color { activeHeroBorder }

    // Inks
    var inkStrong: Color { isDark ? Color(hex: 0xFFFFFF) : Color(hex: 0x000000) }
    var inkPrimary: Color { isDark ? Color(hex: 0xF4F4F4) : Color(hex: 0x111111) }
    var inkSecondary: Color { isDark ? Color(hex: 0x999999) : Color(hex: 0x66666B) }
    var inkMeta: Color { isDark ? Color(hex: 0x6E6E73) : Color(hex: 0x8E8E93) }
    var meterTrack: Color { trackBg }

    // Semantic status colors (both modes)
    var statusGreen: Color { Color(hex: 0x4ADE80) }
    var statusAmber: Color { Color(hex: 0xD9770F) }
    var statusRed: Color { Color(hex: 0xDC2626) }
}

extension Color {
    init(hex: UInt32, alpha: Double = 1.0) {
        let red = Double((hex >> 16) & 0xFF) / 255.0
        let green = Double((hex >> 8) & 0xFF) / 255.0
        let blue = Double(hex & 0xFF) / 255.0
        self.init(.sRGB, red: red, green: green, blue: blue, opacity: alpha)
    }
}

/// Custom vector brand mark matching the 24x24 TryJuice sunburst SVG:
/// rounded square frame + center circle + 8 radial rays.
struct SunburstMark: Shape {
    func path(in rect: CGRect) -> Path {
        let scaleX = rect.width / 24.0
        let scaleY = rect.height / 24.0
        let originX = rect.minX
        let originY = rect.minY

        func pt(_ x: CGFloat, _ y: CGFloat) -> CGPoint {
            CGPoint(x: originX + x * scaleX, y: originY + y * scaleY)
        }

        var path = Path()

        // Outer rounded rect: x=3, y=3, width=18, height=18, rx=6
        let outerRect = CGRect(
            x: originX + 3 * scaleX,
            y: originY + 3 * scaleY,
            width: 18 * scaleX,
            height: 18 * scaleY
        )
        path.addRoundedRect(
            in: outerRect,
            cornerSize: CGSize(width: 6 * scaleX, height: 6 * scaleY)
        )

        // Center circle: cx=12, cy=12, r=2
        let centerCircle = CGRect(
            x: originX + 10 * scaleX,
            y: originY + 10 * scaleY,
            width: 4 * scaleX,
            height: 4 * scaleY
        )
        path.addEllipse(in: centerCircle)

        // 8 radial rays
        let rays: [(CGPoint, CGPoint)] = [
            (pt(12, 6.5), pt(12, 8.5)),
            (pt(12, 15.5), pt(12, 17.5)),
            (pt(6.5, 12), pt(8.5, 12)),
            (pt(15.5, 12), pt(17.5, 12)),
            (pt(8.1, 8.1), pt(9.5, 9.5)),
            (pt(14.5, 14.5), pt(15.9, 15.9)),
            (pt(15.9, 8.1), pt(14.5, 9.5)),
            (pt(9.5, 14.5), pt(8.1, 15.9)),
        ]

        for (start, end) in rays {
            path.move(to: start)
            path.addLine(to: end)
        }

        return path
    }
}
