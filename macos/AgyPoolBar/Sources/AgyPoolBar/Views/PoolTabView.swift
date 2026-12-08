import AgyPoolBarCore
import SwiftUI

struct PoolTabView: View {
    let store: PoolStore
    let theme: Theme

    private var activeAccount: AccountStatus? {
        store.displayedStatus?.effectiveActiveAccount(for: "gemini", now: store.now)
    }

    private var active3PAlias: String? {
        store.displayedStatus?.effectiveActiveAccount(for: "3p", now: store.now)?.alias
    }

    private var backupAccounts: [AccountStatus] {
        guard let status = store.displayedStatus else {
            return []
        }
        return status.backupAccounts(excluding: activeAccount?.alias)
    }

    private var firstReadyBackup: AccountStatus? {
        backupAccounts.first { isReady($0) }
    }

    private var readyBackupCount: Int {
        guard store.isOnline else { return 0 }
        return backupAccounts.filter { isReady($0) }.count
    }

    private var alertBanner: AlertBannerModel? {
        if !store.isOnline {
            return AlertBannerModel(
                tone: .offline,
                message: "Daemon unreachable · \(store.endpointDisplay)",
                actionTitle: "Retry",
                action: {
                    Task { await store.retryConnection() }
                }
            )
        }

        if let accounts = store.status?.accounts {
            if let suspended = accounts.first(where: { $0.suspended }) {
                return AlertBannerModel(
                    tone: .red,
                    message: "\(suspended.alias) quarantined · 403 TOS_VIOLATION",
                    actionTitle: "Clear",
                    action: {
                        Task { await store.unsuspendAccount(alias: suspended.alias) }
                    }
                )
            }

            if let authErr = accounts.first(where: { $0.authError }) {
                return AlertBannerModel(
                    tone: .red,
                    message: "\(authErr.alias) auth error · re-capture needed",
                    actionTitle: "Refresh",
                    action: {
                        Task { await store.refreshQuota(force: true, showFeedback: true) }
                    }
                )
            }

            if let active = store.status?.effectiveActiveAccount(for: "gemini", now: store.now),
               let cooldown = active.activeCooldown(now: store.now) {
                let remaining = CountdownFormatter.format(until: cooldown.until, now: store.now)
                let backup = firstReadyBackup
                return AlertBannerModel(
                    tone: .amber,
                    message: "\(active.alias) cooling down (\(cooldown.group)) · \(remaining)",
                    actionTitle: backup != nil ? "Switch" : nil,
                    action: backup.map { target in
                        { Task { await store.switchAccount(alias: target.alias) } }
                    }
                )
            }
        }

        return nil
    }

    var body: some View {
        ScrollView(.vertical, showsIndicators: false) {
            VStack(alignment: .leading, spacing: 14) {
                if let banner = alertBanner {
                    StateAlertBanner(banner: banner, theme: theme, isBusy: store.isBusy)
                }

                if let active = activeAccount {
                    ActiveAccountHeroCard(
                        account: active,
                        now: store.now,
                        isOnline: store.isOnline,
                        theme: theme,
                        onToggle: { enabled in
                            Task { await store.toggleAccount(alias: active.alias, enabled: enabled) }
                        },
                        onUnsuspend: {
                            Task { await store.unsuspendAccount(alias: active.alias) }
                        }
                    )
                } else {
                    EmptyPoolHeroCard(isOnline: store.isOnline, theme: theme)
                }

                HStack {
                    Text("BACKUP POOL")
                        .font(.system(size: 11, weight: .regular, design: .monospaced))
                        .tracking(0.8)
                        .foregroundStyle(theme.inkMeta)
                    Spacer()
                    Text("\(readyBackupCount) ready")
                        .font(.system(size: 11, weight: .regular, design: .monospaced))
                        .tracking(0.8)
                        .foregroundStyle(theme.inkMeta)
                }
                .padding(.top, 2)
                .padding(.horizontal, 2)

                if backupAccounts.isEmpty {
                    Text(store.isOnline ? "No backup accounts configured" : "No cached backup accounts")
                        .font(.system(size: 12, design: .monospaced))
                        .foregroundStyle(theme.inkMeta)
                        .frame(maxWidth: .infinity, alignment: .center)
                        .padding(.vertical, 18)
                        .background(theme.surfaceCard)
                        .clipShape(RoundedRectangle(cornerRadius: 12, style: .continuous))
                        .overlay(
                            RoundedRectangle(cornerRadius: 12, style: .continuous)
                                .strokeBorder(theme.borderCard, lineWidth: 1)
                        )
                } else {
                    VStack(spacing: 8) {
                        ForEach(backupAccounts) { account in
                            BackupAccountRow(
                                account: account,
                                isActive3P: active3PAlias == account.alias && activeAccount?.alias != account.alias,
                                now: store.now,
                                isOnline: store.isOnline,
                                isBusy: store.isBusy,
                                theme: theme,
                                onSwitch: {
                                    Task { await store.switchAccount(alias: account.alias) }
                                },
                                onToggle: { enabled in
                                    Task { await store.toggleAccount(alias: account.alias, enabled: enabled) }
                                },
                                onUnsuspend: {
                                    Task { await store.unsuspendAccount(alias: account.alias) }
                                }
                            )
                        }
                    }
                }
            }
            .padding(.horizontal, 16)
            .padding(.top, 12)
            .padding(.bottom, 18)
        }
    }

    private func isReady(_ account: AccountStatus) -> Bool {
        account.enabled
            && !account.suspended
            && !account.authError
            && account.activeCooldown(now: store.now) == nil
    }
}

private struct AlertBannerModel {
    enum Tone {
        case amber
        case red
        case offline
    }

    let tone: Tone
    let message: String
    let actionTitle: String?
    let action: (() -> Void)?
}

private struct StateAlertBanner: View {
    let banner: AlertBannerModel
    let theme: Theme
    let isBusy: Bool

    private var accentColor: Color {
        switch banner.tone {
        case .amber: theme.statusAmber
        case .red: theme.statusRed
        case .offline: theme.inkSecondary
        }
    }

    private var dotColor: Color {
        switch banner.tone {
        case .amber: theme.statusAmber
        case .red: theme.statusRed
        case .offline: theme.inkMeta
        }
    }

    private var borderColor: Color {
        switch banner.tone {
        case .amber: theme.statusAmber.opacity(0.5)
        case .red: theme.statusRed.opacity(0.5)
        case .offline: theme.borderRule
        }
    }

    var body: some View {
        HStack(spacing: 10) {
            HStack(spacing: 8) {
                Circle()
                    .fill(dotColor)
                    .frame(width: 8, height: 8)

                Text(banner.message)
                    .font(.system(size: 11.5, design: .monospaced))
                    .foregroundStyle(accentColor)
                    .lineLimit(1)
                    .truncationMode(.tail)
            }
            .frame(maxWidth: .infinity, alignment: .leading)

            if let title = banner.actionTitle, let action = banner.action {
                Button(action: action) {
                    Text(title)
                        .font(.system(size: 11, weight: .medium, design: .monospaced))
                        .foregroundStyle(accentColor)
                        .padding(.horizontal, 11)
                        .frame(height: 30)
                        .overlay(
                            RoundedRectangle(cornerRadius: 8, style: .continuous)
                                .strokeBorder(accentColor, lineWidth: 1)
                        )
                }
                .buttonStyle(.plain)
                .disabled(isBusy)
            }
        }
        .padding(.horizontal, 14)
        .padding(.vertical, 10)
        .background(theme.surfaceCard)
        .clipShape(RoundedRectangle(cornerRadius: 12, style: .continuous))
        .overlay(
            RoundedRectangle(cornerRadius: 12, style: .continuous)
                .strokeBorder(borderColor, lineWidth: 1)
        )
    }
}

private struct ActiveAccountHeroCard: View {
    let account: AccountStatus
    let now: Date
    let isOnline: Bool
    let theme: Theme
    let onToggle: (Bool) -> Void
    let onUnsuspend: () -> Void

    private static let meterDefinitions: [(label: String, bucketID: String, group: String)] = [
        ("Gemini 5h", "gemini-5h", "gemini"),
        ("Gemini weekly", "gemini-weekly", "gemini"),
        ("Claude/GPT 5h", "3p-5h", "3p"),
        ("Claude/GPT wk", "3p-weekly", "3p"),
    ]

    private var heroLimitingQuota: (percent: Int, label: String)? {
        account.limitingGeminiQuota()
    }

    private var heroPercentText: String {
        if let quota = heroLimitingQuota {
            return "\(quota.percent)%"
        }
        return "—"
    }

    private var heroPercentLabel: String {
        heroLimitingQuota?.label ?? "gemini 5h"
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 16) {
            HStack(alignment: .top, spacing: 12) {
                HStack(spacing: 10) {
                    ZStack {
                        Circle()
                            .fill(theme.activeDiscBackground)
                            .frame(width: 20, height: 20)
                        Image(systemName: "checkmark")
                            .font(.system(size: 10, weight: .bold))
                            .foregroundStyle(theme.activeDiscInk)
                    }

                    VStack(alignment: .leading, spacing: 2) {
                        Text(account.alias)
                            .font(.system(size: 20, weight: .semibold))
                            .tracking(-0.5)
                            .foregroundStyle(theme.activeCardInk)
                            .lineLimit(1)

                        Text(account.email)
                            .font(.system(size: 12, design: .monospaced))
                            .foregroundStyle(theme.activeCardMuted)
                            .lineLimit(1)
                            .truncationMode(.middle)
                    }
                }

                Spacer(minLength: 8)

                VStack(alignment: .trailing, spacing: 3) {
                    Text(heroPercentText)
                        .font(.system(size: 28, weight: .medium))
                        .monospacedDigit()
                        .tracking(-1.0)
                        .foregroundStyle(theme.activeCardInk)
                        .lineLimit(1)

                    Text(heroPercentLabel)
                        .font(.system(size: 10, design: .monospaced))
                        .foregroundStyle(theme.activeCardMuted)
                }
            }

            VStack(spacing: 10) {
                ForEach(Self.meterDefinitions, id: \.bucketID) { def in
                    QuotaMeterRow(
                        label: def.label,
                        bucket: account.bucket(for: def.bucketID),
                        isCooling: isGroupCooling(def.group),
                        now: now,
                        theme: theme
                    )
                }
            }
        }
        .padding(16)
        .background(theme.activeCardBackground)
        .clipShape(RoundedRectangle(cornerRadius: 16, style: .continuous))
        .overlay(
            RoundedRectangle(cornerRadius: 16, style: .continuous)
                .strokeBorder(theme.borderActive, lineWidth: 1.5)
        )
        .opacity(isOnline ? 1.0 : 0.45)
        .contextMenu {
            Button(account.enabled ? "Disable Account" : "Enable Account") {
                onToggle(!account.enabled)
            }
            if account.suspended {
                Button("Clear Suspension") {
                    onUnsuspend()
                }
            }
        }
    }

    private func isGroupCooling(_ group: String) -> Bool {
        guard let until = account.cooldowns?[group] else { return false }
        return until > now
    }
}

private struct QuotaMeterRow: View {
    let label: String
    let bucket: BucketSnapshot?
    let isCooling: Bool
    let now: Date
    let theme: Theme
    var usesCardPalette = false

    private var labelColor: Color {
        usesCardPalette ? theme.inkSecondary : theme.activeCardMuted
    }

    private var trackColor: Color {
        usesCardPalette ? theme.meterTrack : theme.activeCardTrack
    }

    private var valueColor: Color {
        usesCardPalette ? theme.inkPrimary : theme.activeCardInk
    }

    private var fillFraction: CGFloat {
        guard let bucket else { return 0 }
        return CGFloat(max(bucket.percent, 2)) / 100.0
    }

    private var fillColor: Color {
        guard let bucket else { return trackColor }
        if bucket.percent <= 15 {
            return theme.statusRed
        }
        if isCooling || bucket.percent <= 40 {
            return theme.statusAmber
        }
        return theme.statusGreen
    }

    private var valueText: String {
        guard let bucket else { return "—" }
        let reset = CountdownFormatter.format(until: bucket.resetTime, now: now)
        return "\(bucket.percent)% · \(reset)"
    }

    var body: some View {
        HStack(spacing: 10) {
            Text(label)
                .font(.system(size: 12))
                .foregroundStyle(labelColor)
                .frame(width: 96, alignment: .leading)
                .lineLimit(1)

            GeometryReader { proxy in
                ZStack(alignment: .leading) {
                    RoundedRectangle(cornerRadius: 4, style: .continuous)
                        .fill(trackColor)

                    RoundedRectangle(cornerRadius: 4, style: .continuous)
                        .fill(fillColor)
                        .frame(width: max(0, proxy.size.width * fillFraction))
                        .animation(.easeOut(duration: 0.35), value: fillFraction)
                }
            }
            .frame(height: 6)

            Text(valueText)
                .font(.system(size: 11, design: .monospaced))
                .monospacedDigit()
                .foregroundStyle(valueColor)
                .frame(width: 84, alignment: .trailing)
                .lineLimit(1)
        }
    }
}

private struct EmptyPoolHeroCard: View {
    let isOnline: Bool
    let theme: Theme

    var body: some View {
        VStack(alignment: .leading, spacing: 6) {
            Text(isOnline ? "No Active Account" : "Daemon Offline")
                .font(.system(size: 18, weight: .semibold))
                .foregroundStyle(theme.activeCardInk)

            Text(
                isOnline
                    ? "Run agy-pool accounts capture <alias> to add an account."
                    : "Start the agy-pool daemon to view live quota and switch accounts."
            )
            .font(.system(size: 12, design: .monospaced))
            .foregroundStyle(theme.activeCardMuted)
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .padding(16)
        .background(theme.activeCardBackground)
        .clipShape(RoundedRectangle(cornerRadius: 16, style: .continuous))
        .overlay(
            RoundedRectangle(cornerRadius: 16, style: .continuous)
                .strokeBorder(theme.borderActive, lineWidth: 1.5)
        )
        .opacity(isOnline ? 1.0 : 0.45)
    }
}

private struct BackupAccountRow: View {
    let account: AccountStatus
    var isActive3P = false
    let now: Date
    let isOnline: Bool
    let isBusy: Bool
    let theme: Theme
    let onSwitch: () -> Void
    let onToggle: (Bool) -> Void
    let onUnsuspend: () -> Void

    @State private var isHoveringSwitch = false
    @State private var isExpanded = false

    private var canSwitch: Bool {
        isOnline && account.enabled && !account.suspended && !account.authError && !isBusy
    }

    private var statusDotColor: Color {
        if !isOnline || !account.enabled {
            return theme.inkMeta
        }
        if account.suspended || account.authError {
            return theme.statusRed
        }
        if account.activeCooldown(now: now) != nil {
            return theme.statusAmber
        }
        return theme.statusGreen
    }

    private var statusOverrideText: String? {
        if account.suspended {
            return "403 TOS_VIOLATION"
        }
        if account.authError {
            return "Auth error"
        }
        if !account.enabled {
            return "Disabled"
        }
        if let cooldown = account.activeCooldown(now: now) {
            return "Cooling down (\(cooldown.group)) · \(CountdownFormatter.format(until: cooldown.until, now: now))"
        }
        return nil
    }

    private var metaColor: Color {
        if account.suspended || account.authError {
            return theme.statusRed
        }
        if account.enabled, account.activeCooldown(now: now) != nil {
            return theme.statusAmber
        }
        return theme.inkSecondary
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 10) {
            HStack(spacing: 10) {
                Button {
                    withAnimation(.easeOut(duration: 0.18)) {
                        isExpanded.toggle()
                    }
                } label: {
                    HStack(spacing: 10) {
                        Circle()
                            .fill(statusDotColor)
                            .frame(width: 8, height: 8)

                        VStack(alignment: .leading, spacing: 4) {
                            HStack(spacing: 5) {
                                Text(account.alias)
                                    .font(.system(size: 15, weight: .medium))
                                    .foregroundStyle(theme.inkPrimary)
                                    .lineLimit(1)

                                if isActive3P {
                                    Text("3p")
                                        .font(.system(size: 9.5, weight: .medium, design: .monospaced))
                                        .foregroundStyle(theme.statusGreen)
                                        .padding(.horizontal, 5)
                                        .padding(.vertical, 1.5)
                                        .background(theme.statusGreen.opacity(0.12))
                                        .clipShape(Capsule())
                                }

                                Image(systemName: "chevron.right")
                                    .font(.system(size: 9, weight: .semibold))
                                    .foregroundStyle(theme.inkMeta)
                                    .rotationEffect(.degrees(isExpanded ? 90 : 0))
                            }

                            if let overrideText = statusOverrideText {
                                Text(overrideText)
                                    .font(.system(size: 11, design: .monospaced))
                                    .monospacedDigit()
                                    .foregroundStyle(metaColor)
                                    .lineLimit(1)
                                    .truncationMode(.tail)
                            } else if !isExpanded {
                                HStack(spacing: 10) {
                                    GeminiMiniBar(
                                        label: "5h",
                                        bucket: account.bucket(for: "gemini-5h"),
                                        theme: theme
                                    )
                                    GeminiMiniBar(
                                        label: "wk",
                                        bucket: account.bucket(for: "gemini-weekly"),
                                        theme: theme
                                    )
                                }
                            }
                        }
                    }
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .contentShape(Rectangle())
                }
                .buttonStyle(.plain)

                HStack(spacing: 6) {
                    Menu {
                        Button(account.enabled ? "Disable Account" : "Enable Account") {
                            onToggle(!account.enabled)
                        }
                        if account.suspended {
                            Button("Clear Suspension") {
                                onUnsuspend()
                            }
                        }
                    } label: {
                        Image(systemName: "ellipsis")
                            .font(.system(size: 12, weight: .medium))
                            .foregroundStyle(theme.inkMeta)
                            .frame(width: 24, height: 32)
                            .contentShape(Rectangle())
                    }
                    .menuStyle(.borderlessButton)
                    .menuIndicator(.hidden)
                    .fixedSize()
                    .disabled(!isOnline || isBusy)

                    Button(action: onSwitch) {
                        Text("Switch")
                            .font(.system(size: 13, weight: .medium))
                            .foregroundStyle(theme.inkPrimary)
                            .padding(.horizontal, 13)
                            .frame(height: 34)
                            .background(
                                isHoveringSwitch && canSwitch
                                    ? theme.surfaceButtonHover
                                    : theme.surfaceButton
                            )
                            .clipShape(RoundedRectangle(cornerRadius: 10, style: .continuous))
                            .overlay(
                                RoundedRectangle(cornerRadius: 10, style: .continuous)
                                    .strokeBorder(
                                        isHoveringSwitch && canSwitch
                                            ? theme.borderActive
                                            : theme.borderRule,
                                        lineWidth: 1
                                    )
                            )
                    }
                    .buttonStyle(.plain)
                    .disabled(!canSwitch)
                    .opacity(canSwitch ? 1.0 : 0.35)
                    .onHover { hovering in
                        isHoveringSwitch = hovering
                    }
                }
            }

            if isExpanded {
                Divider()
                    .overlay(theme.borderSubtle)

                VStack(spacing: 8) {
                    QuotaMeterRow(
                        label: "Gemini 5h",
                        bucket: account.bucket(for: "gemini-5h"),
                        isCooling: account.cooldowns?["gemini"].map { $0 > now } ?? false,
                        now: now,
                        theme: theme,
                        usesCardPalette: true
                    )
                    QuotaMeterRow(
                        label: "Gemini weekly",
                        bucket: account.bucket(for: "gemini-weekly"),
                        isCooling: false,
                        now: now,
                        theme: theme,
                        usesCardPalette: true
                    )
                    QuotaMeterRow(
                        label: "Claude/GPT 5h",
                        bucket: account.bucket(for: "3p-5h"),
                        isCooling: account.cooldowns?["3p"].map { $0 > now } ?? false,
                        now: now,
                        theme: theme,
                        usesCardPalette: true
                    )
                    QuotaMeterRow(
                        label: "Claude/GPT wk",
                        bucket: account.bucket(for: "3p-weekly"),
                        isCooling: false,
                        now: now,
                        theme: theme,
                        usesCardPalette: true
                    )
                }
                .padding(.top, 2)
            }
        }
        .padding(.horizontal, 14)
        .padding(.vertical, 11)
        .background(theme.surfaceCard)
        .clipShape(RoundedRectangle(cornerRadius: 12, style: .continuous))
        .overlay(
            RoundedRectangle(cornerRadius: 12, style: .continuous)
                .strokeBorder(isExpanded ? theme.borderRule : theme.borderCard, lineWidth: 1)
        )
        .opacity(isOnline ? 1.0 : 0.45)
        .contextMenu {
            Button(account.enabled ? "Disable Account" : "Enable Account") {
                onToggle(!account.enabled)
            }
            if account.suspended {
                Button("Clear Suspension") {
                    onUnsuspend()
                }
            }
        }
    }
}

private struct GeminiMiniBar: View {
    let label: String
    let bucket: BucketSnapshot?
    let theme: Theme

    private var fillFraction: CGFloat {
        guard let bucket else { return 0 }
        return CGFloat(max(bucket.percent, 2)) / 100.0
    }

    private var fillColor: Color {
        guard let bucket else { return theme.meterTrack }
        if bucket.percent <= 15 {
            return theme.statusRed
        }
        if bucket.percent <= 40 {
            return theme.statusAmber
        }
        return theme.statusGreen
    }

    var body: some View {
        HStack(spacing: 4) {
            Text(label)
                .font(.system(size: 10, design: .monospaced))
                .foregroundStyle(theme.inkMeta)

            ZStack(alignment: .leading) {
                RoundedRectangle(cornerRadius: 2.5, style: .continuous)
                    .fill(theme.meterTrack)
                    .frame(width: 34, height: 4)

                RoundedRectangle(cornerRadius: 2.5, style: .continuous)
                    .fill(fillColor)
                    .frame(width: 34 * fillFraction, height: 4)
            }

            Text(bucket.map { "\($0.percent)%" } ?? "—")
                .font(.system(size: 10.5, weight: .medium, design: .monospaced))
                .monospacedDigit()
                .foregroundStyle(theme.inkSecondary)
        }
    }
}
