import AgyPoolBarCore
import SwiftUI

struct PopoverView: View {
    let store: PoolStore

    @AppStorage("agypoolbar.appearance") private var appearanceRaw: String = AppAppearance.dark.rawValue
    @State private var spinAngle: Double = 0

    private var appearance: AppAppearance {
        AppAppearance(rawValue: appearanceRaw) ?? .dark
    }

    private var theme: Theme {
        Theme(appearance: appearance)
    }

    private var headerDotColor: Color {
        switch store.summary.state {
        case .active: theme.statusGreen
        case .cooldown: theme.statusAmber
        case .alert: theme.statusRed
        case .offline: theme.inkMeta
        }
    }

    var body: some View {
        ZStack(alignment: .bottom) {
            VStack(spacing: 0) {
                topBar

                Group {
                    switch store.selectedTab {
                    case .pool:
                        PoolTabView(store: store, theme: theme)
                    case .switches:
                        SwitchesTabView(store: store, theme: theme)
                    case .daemon:
                        DaemonTabView(
                            store: store,
                            theme: theme,
                            appearance: appearance,
                            onToggleAppearance: toggleAppearance
                        )
                    }
                }
                .frame(maxWidth: .infinity, maxHeight: .infinity)

                bottomTabBar
            }
            .background(theme.ground)

            if let toast = store.toastMessage {
                Text(toast)
                    .font(.system(size: 11, design: .monospaced))
                    .foregroundStyle(theme.inkPrimary)
                    .padding(.horizontal, 14)
                    .padding(.vertical, 8)
                    .background(theme.surfaceCard)
                    .clipShape(Capsule())
                    .overlay(
                        Capsule()
                            .strokeBorder(theme.borderActive, lineWidth: 1)
                    )
                    .shadow(color: .black.opacity(0.25), radius: 8, y: 4)
                    .padding(.bottom, 70)
                    .transition(.opacity.combined(with: .move(edge: .bottom)))
                    .allowsHitTesting(false)
            }
        }
        .animation(.easeOut(duration: 0.18), value: store.toastMessage)
        .frame(width: 390, height: 540)
        .preferredColorScheme(appearance.colorScheme)
        .onAppear {
            store.onPopoverAppear()
        }
        .onChange(of: store.isRefreshing) { _, refreshing in
            if refreshing {
                withAnimation(.linear(duration: 0.65).repeatForever(autoreverses: false)) {
                    spinAngle = 360
                }
            } else {
                withAnimation(.easeOut(duration: 0.2)) {
                    spinAngle = 0
                }
            }
        }
    }

    private var topBar: some View {
        VStack(spacing: 0) {
            HStack(spacing: 8) {
                HStack(spacing: 8) {
                    SunburstMark()
                        .stroke(
                            theme.inkPrimary,
                            style: StrokeStyle(lineWidth: 1.5, lineCap: .round, lineJoin: .round)
                        )
                        .frame(width: 20, height: 20)

                    Text("AgyPoolBar")
                        .font(.system(size: 16, weight: .semibold))
                        .tracking(-0.3)
                        .foregroundStyle(theme.inkPrimary)

                    HStack(spacing: 6) {
                        Circle()
                            .fill(headerDotColor)
                            .frame(width: 8, height: 8)

                        Text(store.summary.headerPill)
                            .font(.system(size: 11, design: .monospaced))
                            .foregroundStyle(theme.inkSecondary)
                            .lineLimit(1)
                    }
                    .padding(.horizontal, 10)
                    .padding(.vertical, 4)
                    .background(theme.surfaceCard)
                    .clipShape(Capsule())
                    .overlay(
                        Capsule()
                            .strokeBorder(theme.borderRule, lineWidth: 1)
                    )
                }

                Spacer(minLength: 4)

                HStack(spacing: 2) {
                    TopBarIconButton(
                        systemImage: "arrow.clockwise",
                        accessibilityLabel: "Refresh quota",
                        rotationDegrees: spinAngle,
                        theme: theme
                    ) {
                        Task {
                            await store.refreshQuota(force: true, showFeedback: true)
                        }
                    }

                    TopBarIconButton(
                        systemImage: appearance == .dark ? "sun.max" : "moon",
                        accessibilityLabel: "Toggle Dark and Light appearance",
                        rotationDegrees: 0,
                        theme: theme,
                        action: toggleAppearance
                    )
                }
            }
            .padding(.horizontal, 16)
            .frame(height: 52)

            Rectangle()
                .fill(theme.borderSubtle)
                .frame(height: 1)
        }
    }

    private var bottomTabBar: some View {
        VStack(spacing: 0) {
            Rectangle()
                .fill(theme.borderSubtle)
                .frame(height: 1)

            HStack(spacing: 0) {
                ForEach(PopoverTab.allCases) { tab in
                    let isSelected = store.selectedTab == tab
                    Button {
                        store.selectedTab = tab
                    } label: {
                        VStack(spacing: 4) {
                            Image(systemName: tab.systemImage)
                                .font(.system(size: 16, weight: .medium))
                            Text(tab.title)
                                .font(.system(size: 11, weight: .medium))
                        }
                        .foregroundStyle(isSelected ? theme.inkPrimary : theme.inkMeta)
                        .frame(maxWidth: .infinity, maxHeight: .infinity)
                        .contentShape(Rectangle())
                    }
                    .buttonStyle(.plain)
                }
            }
            .frame(height: 58)
            .background(theme.ground)
        }
    }

    private func toggleAppearance() {
        let next = appearance.toggled
        appearanceRaw = next.rawValue
        store.showToast("\(next.displayName) appearance")
    }
}

private struct TopBarIconButton: View {
    let systemImage: String
    let accessibilityLabel: String
    let rotationDegrees: Double
    let theme: Theme
    let action: () -> Void

    @State private var isHovering = false

    var body: some View {
        Button(action: action) {
            Image(systemName: systemImage)
                .font(.system(size: 14, weight: .medium))
                .foregroundStyle(isHovering ? theme.inkPrimary : theme.inkSecondary)
                .rotationEffect(.degrees(rotationDegrees))
                .frame(width: 34, height: 34)
                .background(isHovering ? theme.surfaceCard : Color.clear)
                .clipShape(RoundedRectangle(cornerRadius: 10, style: .continuous))
                .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
        .accessibilityLabel(accessibilityLabel)
        .onHover { hovering in
            isHovering = hovering
        }
    }
}
