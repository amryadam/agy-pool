import AgyPoolBarCore
import AppKit
import SwiftUI

@main
struct AgyPoolBarApp: App {
    @State private var store = PoolStore()

    var body: some Scene {
        MenuBarExtra {
            PopoverView(store: store)
        } label: {
            MenuBarLabelView(summary: store.summary)
        }
        .menuBarExtraStyle(.window)
    }
}

private struct MenuBarLabelView: View {
    let summary: MenuBarSummary

    var body: some View {
        HStack(spacing: 5) {
            statusIcon
            Text(summary.label)
                .monospacedDigit()
                .opacity(summary.state == .offline ? 0.55 : 1.0)
        }
    }

    @ViewBuilder
    private var statusIcon: some View {
        switch summary.state {
        case .active:
            Image(nsImage: StatusDotImage.make(hex: 0x4ADE80))
        case .cooldown:
            Image(nsImage: StatusDotImage.make(hex: 0xD9770F))
        case .alert:
            Image(nsImage: StatusDotImage.makeAlertSymbol(hex: 0xDC2626))
        case .offline:
            Image(systemName: "circle.dotted")
                .opacity(0.55)
        }
    }
}

private enum StatusDotImage {
    static func make(hex: UInt32) -> NSImage {
        let size = NSSize(width: 9, height: 9)
        let image = NSImage(size: size, flipped: false) { rect in
            let color = nsColor(hex: hex)
            color.setFill()
            NSBezierPath(ovalIn: rect.insetBy(dx: 0.5, dy: 0.5)).fill()
            return true
        }
        image.isTemplate = false
        return image
    }

    static func makeAlertSymbol(hex: UInt32) -> NSImage {
        let config = NSImage.SymbolConfiguration(pointSize: 12, weight: .semibold)
            .applying(NSImage.SymbolConfiguration(paletteColors: [nsColor(hex: hex)]))
        if let symbol = NSImage(
            systemSymbolName: "exclamationmark.circle.fill",
            accessibilityDescription: "Alert"
        )?.withSymbolConfiguration(config) {
            symbol.isTemplate = false
            return symbol
        }
        return make(hex: hex)
    }

    private static func nsColor(hex: UInt32) -> NSColor {
        let red = CGFloat((hex >> 16) & 0xFF) / 255.0
        let green = CGFloat((hex >> 8) & 0xFF) / 255.0
        let blue = CGFloat(hex & 0xFF) / 255.0
        return NSColor(srgbRed: red, green: green, blue: blue, alpha: 1.0)
    }
}
