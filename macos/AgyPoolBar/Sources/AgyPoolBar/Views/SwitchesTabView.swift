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
                HStack(spacing: 8) {
                    HStack(spacing: 7) {
                        Circle()
                            .fill(store.isOnline ? theme.statusGreen : theme.inkMeta)
                            .frame(width: 7, height: 7)
                            .shadow(
                                color: (store.isOnline ? theme.statusGreen : Color.clear).opacity(0.5),
                                radius: 4
                            )

                        Text("agy-pool.stdout.log")
                            .font(.system(size: 11, design: .monospaced))
                            .foregroundStyle(theme.logTitle)
                    }

                    Spacer()

                    Text(store.endpointDisplay)
                        .font(.system(size: 11, design: .monospaced))
                        .foregroundStyle(theme.logMeta)
                }
                .padding(.horizontal, 12)
                .frame(height: 34)
                .background(
                    LinearGradient(
                        colors: [theme.logHeadTop, theme.logHeadBottom],
                        startPoint: .top,
                        endPoint: .bottom
                    )
                )

                Rectangle()
                    .fill(theme.logBorder)
                    .frame(height: 1)

                if events.isEmpty {
                    VStack(spacing: 6) {
                        Text("No switch events recorded yet")
                            .font(.system(size: 11, design: .monospaced))
                            .foregroundStyle(theme.logTimestamp)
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
                                        .foregroundStyle(theme.logTimestamp)
                                        .fixedSize()

                                    Text(event.summary)
                                        .font(.system(size: 11, design: .monospaced))
                                        .foregroundStyle(theme.logText)
                                        .frame(maxWidth: .infinity, alignment: .leading)
                                        .fixedSize(horizontal: false, vertical: true)
                                }
                                .padding(.horizontal, 12)
                                .padding(.vertical, 7)

                                if index < events.count - 1 {
                                    Rectangle()
                                        .fill(Color.white.opacity(0.06))
                                        .frame(height: 1)
                                }
                            }
                        }
                        .padding(.vertical, 4)
                    }
                }
            }
            .frame(maxWidth: .infinity, maxHeight: .infinity)
            .background(theme.logBg)
            .clipShape(RoundedRectangle(cornerRadius: 10, style: .continuous))
            .overlay(
                RoundedRectangle(cornerRadius: 10, style: .continuous)
                    .strokeBorder(theme.logBorder, lineWidth: 1)
            )

            Button(action: openLogFile) {
                HStack(spacing: 6) {
                    Image(systemName: "doc.text")
                        .font(.system(size: 12, weight: .medium))
                    Text("Open Logs")
                        .font(.system(size: 12, weight: .medium))
                }
                .foregroundStyle(theme.inkStrong)
                .frame(maxWidth: .infinity)
                .frame(height: 32)
                .background(isHoveringOpenLogs ? theme.surfaceHover : theme.pillBg)
                .clipShape(RoundedRectangle(cornerRadius: 8, style: .continuous))
                .overlay(
                    RoundedRectangle(cornerRadius: 8, style: .continuous)
                        .strokeBorder(
                            isHoveringOpenLogs ? theme.inkSecondary.opacity(0.5) : theme.borderCard,
                            lineWidth: 1
                        )
                )
            }
            .buttonStyle(.plain)
            .onHover { hovering in
                isHoveringOpenLogs = hovering
            }
        }
        .padding(.horizontal, 14)
        .padding(.vertical, 12)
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
