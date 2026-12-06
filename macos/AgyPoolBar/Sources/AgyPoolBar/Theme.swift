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

    // Surfaces
    var ground: Color { isDark ? Color(hex: 0x000000) : Color(hex: 0xF1F1F1) }
    var surfaceCard: Color { isDark ? Color(hex: 0x111111) : Color(hex: 0xFFFFFF) }
    var surfaceLog: Color { isDark ? Color(hex: 0x080808) : Color(hex: 0xFFFFFF) }
    var surfaceLogBar: Color { isDark ? Color(hex: 0x090909) : Color(hex: 0xF5F5F5) }
    var surfaceButton: Color { isDark ? Color(hex: 0x151515) : Color(hex: 0xF5F5F5) }
    var surfaceButtonHover: Color { isDark ? Color(hex: 0x1D1D1D) : Color(hex: 0xEBEBEB) }

    // Active Hero Card (pure white in Light mode, dark in Dark mode)
    var activeCardBackground: Color { isDark ? Color(hex: 0x101010) : Color(hex: 0xFFFFFF) }
    var activeCardInk: Color { isDark ? Color(hex: 0xFFFFFF) : Color(hex: 0x111111) }
    var activeCardMuted: Color { isDark ? Color(hex: 0x888888) : Color(hex: 0x666666) }
    var activeCardTrack: Color { isDark ? Color(hex: 0x252525) : Color(hex: 0xE2E2E2) }
    var activeDiscBackground: Color { isDark ? Color(hex: 0xFFFFFF) : Color(hex: 0x111111) }
    var activeDiscInk: Color { isDark ? Color(hex: 0x111111) : Color(hex: 0xFFFFFF) }

    // Borders
    var borderSubtle: Color { isDark ? Color(hex: 0x222222) : Color(hex: 0xE6E6E6) }
    var borderCard: Color { isDark ? Color(hex: 0x242424) : Color(hex: 0xE2E2E2) }
    var borderRule: Color { isDark ? Color(hex: 0x333333) : Color(hex: 0xDDDDDD) }
    var borderLog: Color { isDark ? Color(hex: 0x444444) : Color(hex: 0xD4D4D4) }
    var borderActive: Color { isDark ? Color(hex: 0x555555) : Color(hex: 0xCCCCCC) }

    // Inks
    var inkPrimary: Color { isDark ? Color(hex: 0xF5F5F5) : Color(hex: 0x111111) }
    var inkSecondary: Color { isDark ? Color(hex: 0x888888) : Color(hex: 0x777777) }
    var inkMeta: Color { isDark ? Color(hex: 0x777777) : Color(hex: 0x888888) }
    var meterTrack: Color { isDark ? Color(hex: 0x252525) : Color(hex: 0xE2E2E2) }

    // Semantic status colors (crisp contrast on both Dark and Light surfaces)
    var statusGreen: Color { isDark ? Color(hex: 0x4ADE80) : Color(hex: 0x16A34A) }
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
