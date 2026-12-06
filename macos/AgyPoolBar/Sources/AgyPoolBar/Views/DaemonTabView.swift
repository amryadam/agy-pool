import AppKit
import ServiceManagement
import SwiftUI

struct DaemonTabView: View {
    let store: PoolStore
    let theme: Theme
    let appearance: AppAppearance
    let onToggleAppearance: () -> Void

    @State private var launchAtLogin = SMAppService.mainApp.status == .enabled

    var body: some View {
        ScrollView(.vertical, showsIndicators: false) {
            VStack(spacing: 14) {
                // Group 1: Daemon status
                VStack(spacing: 0) {
                    DaemonInfoRow(
                        label: "Daemon",
                        value: store.isOnline ? "Online" : "Offline",
                        valueColor: store.isOnline ? theme.statusGreen : theme.inkSecondary,
                        theme: theme
                    )
                    divider
                    DaemonInfoRow(
                        label: "Endpoint",
                        value: store.endpointDisplay,
                        valueColor: theme.inkSecondary,
                        theme: theme
                    )
                    divider
                    DaemonInfoRow(
                        label: "Appearance",
                        value: appearance.displayName,
                        valueColor: theme.inkSecondary,
                        theme: theme
                    )
                }
                .background(theme.surfaceCard)
                .clipShape(RoundedRectangle(cornerRadius: 14, style: .continuous))
                .overlay(
                    RoundedRectangle(cornerRadius: 14, style: .continuous)
                        .strokeBorder(theme.borderCard, lineWidth: 1)
                )

                // Group 2: Actions
                VStack(spacing: 0) {
                    DaemonActionRow(
                        title: "Reload Config",
                        theme: theme,
                        isDisabled: !store.isOnline || store.isBusy
                    ) {
                        Task { await store.reloadConfig() }
                    }
                    divider
                    DaemonActionRow(
                        title: "Open Config Folder",
                        theme: theme,
                        isDisabled: false,
                        action: openConfigFolder
                    )
                    divider
                    HStack {
                        Text("Launch at Login")
                            .font(.system(size: 14))
                            .foregroundStyle(theme.inkPrimary)
                        Spacer()
                        Toggle("", isOn: Binding(
                            get: { launchAtLogin },
                            set: { updateLaunchAtLogin($0) }
                        ))
                        .labelsHidden()
                        .toggleStyle(.switch)
                        .controlSize(.small)
                    }
                    .padding(.horizontal, 14)
                    .frame(minHeight: 48)
                    divider
                    DaemonActionRow(
                        title: "Switch Appearance",
                        theme: theme,
                        isDisabled: false,
                        action: onToggleAppearance
                    )
                    divider
                    DaemonActionRow(
                        title: "Quit Bar",
                        titleColor: theme.statusRed,
                        theme: theme,
                        isDisabled: false
                    ) {
                        NSApplication.shared.terminate(nil)
                    }
                }
                .background(theme.surfaceCard)
                .clipShape(RoundedRectangle(cornerRadius: 14, style: .continuous))
                .overlay(
                    RoundedRectangle(cornerRadius: 14, style: .continuous)
                        .strokeBorder(theme.borderCard, lineWidth: 1)
                )
            }
            .padding(.horizontal, 16)
            .padding(.top, 12)
            .padding(.bottom, 18)
        }
        .onAppear {
            launchAtLogin = SMAppService.mainApp.status == .enabled
        }
    }

    private var divider: some View {
        Rectangle()
            .fill(theme.borderSubtle)
            .frame(height: 1)
    }

    private func openConfigFolder() {
        let configDir = FileManager.default.homeDirectoryForCurrentUser
            .appendingPathComponent(".config/agy-pool", isDirectory: true)
        if FileManager.default.fileExists(atPath: configDir.path) {
            NSWorkspace.shared.open(configDir)
        } else {
            store.showToast("Config folder not found")
        }
    }

    private func updateLaunchAtLogin(_ enabled: Bool) {
        do {
            if enabled {
                try SMAppService.mainApp.register()
                launchAtLogin = true
                store.showToast("Launch at login enabled")
            } else {
                try SMAppService.mainApp.unregister()
                launchAtLogin = false
                store.showToast("Launch at login disabled")
            }
        } catch {
            launchAtLogin = SMAppService.mainApp.status == .enabled
            store.showToast("Launch at login unavailable")
        }
    }
}

private struct DaemonInfoRow: View {
    let label: String
    let value: String
    let valueColor: Color
    let theme: Theme

    var body: some View {
        HStack {
            Text(label)
                .font(.system(size: 14))
                .foregroundStyle(theme.inkPrimary)
            Spacer()
            Text(value)
                .font(.system(size: 12, design: .monospaced))
                .foregroundStyle(valueColor)
        }
        .padding(.horizontal, 14)
        .frame(minHeight: 48)
    }
}

private struct DaemonActionRow: View {
    let title: String
    var titleColor: Color?
    let theme: Theme
    let isDisabled: Bool
    let action: () -> Void

    @State private var isHovering = false

    var body: some View {
        Button(action: action) {
            HStack {
                Text(title)
                    .font(.system(size: 14))
                    .foregroundStyle(titleColor ?? theme.inkPrimary)
                Spacer()
                Image(systemName: "chevron.right")
                    .font(.system(size: 11, weight: .semibold))
                    .foregroundStyle(theme.inkMeta)
            }
            .padding(.horizontal, 14)
            .frame(maxWidth: .infinity, minHeight: 48, alignment: .leading)
            .background(isHovering && !isDisabled ? theme.surfaceButton : Color.clear)
            .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
        .disabled(isDisabled)
        .opacity(isDisabled ? 0.4 : 1.0)
        .onHover { hovering in
            isHovering = hovering
        }
    }
}
