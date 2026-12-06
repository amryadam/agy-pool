import AgyPoolBarCore
import AppKit
import SwiftUI

struct SwitchesTabView: View {
    let store: PoolStore
    let theme: Theme

    @State private var isHoveringOpenLogs = false

    private var events: [PoolEvent] {
        store.displayedStatus?.events ?? []
    }

    var body: some View {
        VStack(spacing: 12) {
            VStack(spacing: 0) {
                HStack {
                    Text("agy-pool.stdout.log")
                        .font(.system(size: 11, design: .monospaced))
                        .foregroundStyle(theme.inkMeta)
                    Spacer()
                    Text(store.endpointDisplay)
                        .font(.system(size: 11, design: .monospaced))
                        .foregroundStyle(theme.inkMeta)
                }
                .padding(.horizontal, 14)
                .frame(height: 36)
                .background(theme.surfaceLogBar)

                Rectangle()
                    .fill(theme.borderRule)
                    .frame(height: 1)

                if events.isEmpty {
                    VStack(spacing: 6) {
                        Text("No switch events recorded yet")
                            .font(.system(size: 11, design: .monospaced))
                            .foregroundStyle(theme.inkMeta)
                    }
                    .frame(maxWidth: .infinity, maxHeight: .infinity)
                    .padding(24)
                } else {
                    ScrollView(.vertical, showsIndicators: true) {
                        LazyVStack(spacing: 0) {
                            ForEach(Array(events.enumerated()), id: \.element.id) { index, event in
                                HStack(alignment: .firstTextBaseline, spacing: 10) {
                                    Text(event.formattedTime())
                                        .font(.system(size: 11, design: .monospaced))
                                        .foregroundStyle(theme.statusGreen)
                                        .fixedSize()

                                    Text(event.summary)
                                        .font(.system(size: 11, design: .monospaced))
                                        .foregroundStyle(theme.inkSecondary)
                                        .frame(maxWidth: .infinity, alignment: .leading)
                                        .fixedSize(horizontal: false, vertical: true)
                                }
                                .padding(.horizontal, 14)
                                .padding(.vertical, 8)

                                if index < events.count - 1 {
                                    Rectangle()
                                        .fill(theme.borderSubtle)
                                        .frame(height: 1)
                                }
                            }
                        }
                        .padding(.vertical, 4)
                    }
                }
            }
            .frame(maxWidth: .infinity, maxHeight: .infinity)
            .background(theme.surfaceLog)
            .clipShape(RoundedRectangle(cornerRadius: 14, style: .continuous))
            .overlay(
                RoundedRectangle(cornerRadius: 14, style: .continuous)
                    .strokeBorder(theme.borderLog, lineWidth: 1)
            )

            Button(action: openLogFile) {
                HStack(spacing: 6) {
                    Image(systemName: "doc.text")
                        .font(.system(size: 12, weight: .medium))
                    Text("Open Logs")
                        .font(.system(size: 13, weight: .medium))
                }
                .foregroundStyle(theme.inkPrimary)
                .frame(maxWidth: .infinity)
                .frame(height: 36)
                .background(isHoveringOpenLogs ? theme.surfaceButtonHover : theme.surfaceButton)
                .clipShape(RoundedRectangle(cornerRadius: 10, style: .continuous))
                .overlay(
                    RoundedRectangle(cornerRadius: 10, style: .continuous)
                        .strokeBorder(
                            isHoveringOpenLogs ? theme.borderActive : theme.borderRule,
                            lineWidth: 1
                        )
                )
            }
            .buttonStyle(.plain)
            .onHover { hovering in
                isHoveringOpenLogs = hovering
            }
        }
        .padding(.horizontal, 16)
        .padding(.top, 12)
        .padding(.bottom, 16)
    }

    private func openLogFile() {
        let logDir = FileManager.default.homeDirectoryForCurrentUser
            .appendingPathComponent("Library/Logs/agy-pool", isDirectory: true)
        let logFile = logDir.appendingPathComponent("agy-pool.stdout.log", isDirectory: false)

        if FileManager.default.fileExists(atPath: logFile.path) {
            NSWorkspace.shared.open(logFile)
        } else if FileManager.default.fileExists(atPath: logDir.path) {
            NSWorkspace.shared.open(logDir)
        } else {
            store.showToast("Log file not found")
        }
    }
}
