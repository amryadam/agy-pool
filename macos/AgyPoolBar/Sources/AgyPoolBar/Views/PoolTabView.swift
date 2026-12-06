import AgyPoolBarCore
import SwiftUI

struct PoolTabView: View {
    let store: PoolStore
    let theme: Theme

    private var activeAccount: AccountStatus? {
        store.displayedStatus?.accounts.first
    }

    private var backupAccounts: [AccountStatus] {
        guard let accounts = store.displayedStatus?.accounts, accounts.count > 1 else {
            return []
        }
        return Array(accounts.dropFirst())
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

            if let active = accounts.first,
               let cooldown = active.activeCooldown(now: store.now) {
                let remaining = CountdownFormatter.format(until: cooldown.until, now: store.now)
                let backup = firstReadyBackup
                return AlertBannerModel(
                    tone: .amber,
                    message: "\(active.alias) cooling down · \(remaining)",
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
            VStack(alignment: .leading, spacing: 12) {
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
                        .font(.system(size: 10, weight: .semibold))
                        .tracking(0.7)
                        .foregroundStyle(theme.inkSecondary)
                    Spacer()
                    Text("\(readyBackupCount) ready")
                        .font(.system(size: 10, weight: .medium, design: .monospaced))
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
                        .clipShape(RoundedRectangle(cornerRadius: 10, style: .continuous))
                        .overlay(
                            RoundedRectangle(cornerRadius: 10, style: .continuous)
                                .strokeBorder(theme.borderCard, lineWidth: 1)
                        )
                } else {
                    VStack(spacing: 8) {
                        ForEach(backupAccounts) { account in
                            BackupAccountRow(
                                account: account,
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
            .padding(.horizontal, 14)
            .padding(.vertical, 12)
        }
    }

    private func isReady(_ account: AccountStatus) -> Bool {
        account.enabled
            && !account.suspended
            && !account.authError
            && account.activeCooldown(now: store.now) == nil
    }
}

private struct GlowingStatusDot: View {
    let color: Color
    var glows = true

    var body: some View {
        Circle()
            .fill(color)
            .frame(width: 7, height: 7)
            .shadow(color: glows ? color.opacity(0.5) : .clear, radius: 4)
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
        case .offline: theme.borderCard
        }
    }

    var body: some View {
        HStack(spacing: 10) {
            HStack(spacing: 8) {
                GlowingStatusDot(color: dotColor, glows: banner.tone != .offline)

                Text(banner.message)
                    .font(.system(size: 11, design: .monospaced))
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
                        .padding(.horizontal, 10)
                        .frame(height: 26)
                        .overlay(
                            RoundedRectangle(cornerRadius: 6, style: .continuous)
                                .strokeBorder(accentColor, lineWidth: 1)
                        )
                }
                .buttonStyle(.plain)
                .disabled(isBusy)
            }
        }
        .padding(.horizontal, 12)
        .padding(.vertical, 9)
        .background(theme.surfaceCard)
        .clipShape(RoundedRectangle(cornerRadius: 10, style: .continuous))
        .overlay(
            RoundedRectangle(cornerRadius: 10, style: .continuous)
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

    var body: some View {
        VStack(alignment: .leading, spacing: 12) {
            HStack(alignment: .center, spacing: 8) {
                HStack(spacing: 8) {
                    GlowingStatusDot(
                        color: statusDotColor,
                        glows: isOnline && account.enabled
                    )

                    Text(account.alias)
                        .font(.system(size: 15, weight: .semibold))
                        .tracking(-0.15)
                        .foregroundStyle(theme.activeCardInk)
                        .lineLimit(1)

                    Text("ACTIVE")
                        .font(.system(size: 10, weight: .medium))
                        .tracking(0.5)
                        .foregroundStyle(theme.statusGreen)
                        .padding(.horizontal, 6)
                        .padding(.vertical, 2)
                        .background(theme.statusGreen.opacity(0.12))
                        .clipShape(RoundedRectangle(cornerRadius: 4, style: .continuous))
                }
                .layoutPriority(1)

                Spacer(minLength: 6)

                Text(account.email)
                    .font(.system(size: 11, design: .monospaced))
                    .foregroundStyle(theme.activeCardMuted)
                    .lineLimit(1)
                    .truncationMode(.middle)
            }

            QuotaMetersGrid(
                account: account,
                now: now,
                theme: theme,
                usesCardPalette: !theme.isDark
            )
        }
        .padding(.vertical, 13)
        .padding(.horizontal, 14)
        .background(theme.activeHeroBg)
        .clipShape(RoundedRectangle(cornerRadius: 10, style: .continuous))
        .overlay(
            RoundedRectangle(cornerRadius: 10, style: .continuous)
                .strokeBorder(theme.activeHeroBorder, lineWidth: 1)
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

private struct QuotaMetersGrid: View {
    let account: AccountStatus
    let now: Date
    let theme: Theme
    let usesCardPalette: Bool

    var body: some View {
        VStack(spacing: 8) {
            GeminiQuotaGroup(
                account: account,
                now: now,
                theme: theme,
                usesCardPalette: usesCardPalette
            )

            SecondaryThirdPartyStrip(
                account: account,
                now: now,
                theme: theme,
                usesCardPalette: usesCardPalette
            )
        }
    }
}

private struct GeminiQuotaGroup: View {
    let account: AccountStatus
    let now: Date
    let theme: Theme
    let usesCardPalette: Bool

    private var groupBackground: Color {
        usesCardPalette
            ? (theme.isDark ? Color.white.opacity(0.035) : Color.black.opacity(0.025))
            : Color.white.opacity(0.035)
    }

    private var groupBorder: Color {
        usesCardPalette ? theme.borderSubtle : Color(red: 0x24 / 255.0, green: 0x24 / 255.0, blue: 0x24 / 255.0)
    }

    private var titleColor: Color {
        usesCardPalette ? theme.inkStrong : .white
    }

    private var subColor: Color {
        usesCardPalette ? theme.inkMeta : theme.activeCardReset
    }

    private var isGeminiCooling: Bool {
        guard let until = account.cooldowns?["gemini"] else { return false }
        return until > now
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 9) {
            HStack {
                Text("GEMINI")
                    .font(.system(size: 11, weight: .semibold))
                    .tracking(0.5)
                    .foregroundStyle(titleColor)

                Spacer(minLength: 6)

                Text("5h + Weekly")
                    .font(.system(size: 10, weight: .medium))
                    .foregroundStyle(subColor)
            }

            VStack(spacing: 8) {
                GeminiPairedRow(
                    windowTag: "5h",
                    isPrimaryWindow: true,
                    bucket: account.bucket(for: "gemini-5h"),
                    isCooling: isGeminiCooling,
                    now: now,
                    theme: theme,
                    usesCardPalette: usesCardPalette
                )

                GeminiPairedRow(
                    windowTag: "WK",
                    isPrimaryWindow: false,
                    bucket: account.bucket(for: "gemini-weekly"),
                    isCooling: false,
                    now: now,
                    theme: theme,
                    usesCardPalette: usesCardPalette
                )
            }
        }
        .padding(.vertical, 10)
        .padding(.horizontal, 11)
        .background(groupBackground)
        .clipShape(RoundedRectangle(cornerRadius: 8, style: .continuous))
        .overlay(
            RoundedRectangle(cornerRadius: 8, style: .continuous)
                .strokeBorder(groupBorder, lineWidth: 1)
        )
    }
}

private struct GeminiPairedRow: View {
    let windowTag: String
    let isPrimaryWindow: Bool
    let bucket: BucketSnapshot?
    let isCooling: Bool
    let now: Date
    let theme: Theme
    let usesCardPalette: Bool

    private var tagForeground: Color {
        if usesCardPalette {
            return isPrimaryWindow ? theme.inkStrong : theme.inkSecondary
        }
        return isPrimaryWindow ? .white : Color(red: 0xB5 / 255.0, green: 0xB5 / 255.0, blue: 0xB5 / 255.0)
    }

    private var tagBackground: Color {
        if usesCardPalette {
            if theme.isDark {
                return Color.white.opacity(isPrimaryWindow ? 0.12 : 0.04)
            }
            return Color.black.opacity(isPrimaryWindow ? 0.09 : 0.04)
        }
        return Color.white.opacity(isPrimaryWindow ? 0.12 : 0.04)
    }

    private var tagBorder: Color {
        if usesCardPalette && !theme.isDark {
            return Color.black.opacity(isPrimaryWindow ? 0.12 : 0.08)
        }
        return Color.white.opacity(isPrimaryWindow ? 0.10 : 0.08)
    }

    private var pctColor: Color {
        usesCardPalette ? theme.inkStrong : .white
    }

    private var resetColor: Color {
        usesCardPalette ? theme.inkMeta : Color(red: 0x7A / 255.0, green: 0x7A / 255.0, blue: 0x7A / 255.0)
    }

    private var trackColor: Color {
        usesCardPalette ? theme.trackBg : Color.white.opacity(0.11)
    }

    private var fillFraction: CGFloat {
        guard let bucket else { return 0 }
        return CGFloat(min(max(bucket.percent, 2), 100)) / 100.0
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

    private var resetText: String {
        guard let bucket else { return "—" }
        let formatted = CountdownFormatter.format(until: bucket.resetTime, now: now)
        return formatted == "—" ? "full window" : "resets in \(formatted)"
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 5) {
            HStack(spacing: 7) {
                Text(windowTag)
                    .font(.system(size: 10, weight: .semibold, design: .monospaced))
                    .foregroundStyle(tagForeground)
                    .padding(.horizontal, 5)
                    .padding(.vertical, 2.5)
                    .background(tagBackground)
                    .clipShape(RoundedRectangle(cornerRadius: 4, style: .continuous))
                    .overlay(
                        RoundedRectangle(cornerRadius: 4, style: .continuous)
                            .strokeBorder(tagBorder, lineWidth: 0.75)
                    )

                Text(resetText)
                    .font(.system(size: 11))
                    .monospacedDigit()
                    .foregroundStyle(resetColor)
                    .lineLimit(1)

                Spacer(minLength: 6)

                Text(bucket.map { "\($0.percent)%" } ?? "—")
                    .font(.system(size: 12, weight: .semibold, design: .monospaced))
                    .monospacedDigit()
                    .foregroundStyle(pctColor)
            }

            GeometryReader { proxy in
                ZStack(alignment: .leading) {
                    Capsule()
                        .fill(trackColor)

                    Capsule()
                        .fill(fillColor)
                        .frame(width: max(0, proxy.size.width * fillFraction))
                        .animation(.easeOut(duration: 0.35), value: fillFraction)
                }
            }
            .frame(height: 6)
        }
    }
}

private struct SecondaryThirdPartyStrip: View {
    let account: AccountStatus
    let now: Date
    let theme: Theme
    let usesCardPalette: Bool

    private var stripBackground: Color {
        usesCardPalette
            ? (theme.isDark ? Color.white.opacity(0.018) : Color.black.opacity(0.02))
            : Color.white.opacity(0.018)
    }

    private var stripBorder: Color {
        usesCardPalette ? theme.borderSubtle : Color(red: 0x1C / 255.0, green: 0x1C / 255.0, blue: 0x1C / 255.0)
    }

    private var labelColor: Color {
        usesCardPalette ? theme.inkMeta : theme.activeCardReset
    }

    private var is3PCooling: Bool {
        guard let until = account.cooldowns?["3p"] else { return false }
        return until > now
    }

    var body: some View {
        HStack(spacing: 10) {
            HStack(spacing: 5) {
                Text("Claude / GPT")
                    .font(.system(size: 10, weight: .medium))
                    .foregroundStyle(labelColor)
                    .lineLimit(1)

                Text("3P")
                    .font(.system(size: 9, weight: .medium, design: .monospaced))
                    .foregroundStyle(labelColor.opacity(0.85))
                    .padding(.horizontal, 4)
                    .padding(.vertical, 1)
                    .background(labelColor.opacity(0.10))
                    .clipShape(RoundedRectangle(cornerRadius: 3, style: .continuous))
            }

            Spacer(minLength: 4)

            HStack(spacing: 12) {
                SecondaryMiniItem(
                    label: "5h",
                    bucket: account.bucket(for: "3p-5h"),
                    isCooling: is3PCooling,
                    theme: theme,
                    usesCardPalette: usesCardPalette
                )

                SecondaryMiniItem(
                    label: "wk",
                    bucket: account.bucket(for: "3p-weekly"),
                    isCooling: false,
                    theme: theme,
                    usesCardPalette: usesCardPalette
                )
            }
        }
        .padding(.vertical, 7)
        .padding(.horizontal, 10)
        .background(stripBackground)
        .clipShape(RoundedRectangle(cornerRadius: 7, style: .continuous))
        .overlay(
            RoundedRectangle(cornerRadius: 7, style: .continuous)
                .strokeBorder(stripBorder, lineWidth: 1)
        )
    }
}

private struct SecondaryMiniItem: View {
    let label: String
    let bucket: BucketSnapshot?
    let isCooling: Bool
    let theme: Theme
    let usesCardPalette: Bool

    private var trackColor: Color {
        usesCardPalette ? theme.trackBg : Color.white.opacity(0.08)
    }

    private var fillFraction: CGFloat {
        guard let bucket else { return 0 }
        return CGFloat(min(max(bucket.percent, 2), 100)) / 100.0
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

    var body: some View {
        VStack(alignment: .leading, spacing: 3) {
            HStack(spacing: 4) {
                Text(label)
                    .font(.system(size: 10, design: .monospaced))
                    .foregroundStyle(usesCardPalette ? theme.inkMeta : Color(red: 0x66 / 255.0, green: 0x66 / 255.0, blue: 0x66 / 255.0))

                Spacer(minLength: 2)

                Text(bucket.map { "\($0.percent)%" } ?? "—")
                    .font(.system(size: 10, weight: .medium, design: .monospaced))
                    .monospacedDigit()
                    .foregroundStyle(usesCardPalette ? theme.inkSecondary : Color(red: 0x9E / 255.0, green: 0x9E / 255.0, blue: 0x9E / 255.0))
            }

            GeometryReader { proxy in
                ZStack(alignment: .leading) {
                    Capsule()
                        .fill(trackColor)

                    Capsule()
                        .fill(fillColor.opacity(0.72))
                        .frame(width: max(0, proxy.size.width * fillFraction))
                }
            }
            .frame(height: 3)
        }
        .frame(width: 64)
    }
}

private struct EmptyPoolHeroCard: View {
    let isOnline: Bool
    let theme: Theme

    var body: some View {
        VStack(alignment: .leading, spacing: 6) {
            Text(isOnline ? "No Active Account" : "Daemon Offline")
                .font(.system(size: 15, weight: .semibold))
                .foregroundStyle(theme.activeCardInk)

            Text(
                isOnline
                    ? "Run agy-pool accounts capture <alias> to add an account."
                    : "Start the agy-pool daemon to view live quota and switch accounts."
            )
            .font(.system(size: 11, design: .monospaced))
            .foregroundStyle(theme.activeCardMuted)
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .padding(.vertical, 13)
        .padding(.horizontal, 14)
        .background(theme.activeHeroBg)
        .clipShape(RoundedRectangle(cornerRadius: 10, style: .continuous))
        .overlay(
            RoundedRectangle(cornerRadius: 10, style: .continuous)
                .strokeBorder(theme.activeHeroBorder, lineWidth: 1)
        )
        .opacity(isOnline ? 1.0 : 0.45)
    }
}

private struct BackupAccountRow: View {
    let account: AccountStatus
    let now: Date
    let isOnline: Bool
    let isBusy: Bool
    let theme: Theme
    let onSwitch: () -> Void
    let onToggle: (Bool) -> Void
    let onUnsuspend: () -> Void

    @State private var isExpanded = false
    @State private var isHoveringCard = false
    @State private var isHoveringSwitch = false
    @State private var isHoveringOverflow = false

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
            return "cooldown \(CountdownFormatter.format(until: cooldown.until, now: now))"
        }
        return nil
    }

    private var statusBadgeColor: Color {
        if account.suspended || account.authError {
            return theme.statusRed
        }
        if account.enabled, account.activeCooldown(now: now) != nil {
            return theme.statusAmber
        }
        return theme.inkSecondary
    }

    var body: some View {
        VStack(spacing: 0) {
            Button {
                withAnimation(.easeOut(duration: 0.2)) {
                    isExpanded.toggle()
                }
            } label: {
                HStack(spacing: 10) {
                    HStack(spacing: 8) {
                        GlowingStatusDot(
                            color: statusDotColor,
                            glows: isOnline && account.enabled
                        )

                        Text(account.alias)
                            .font(.system(size: 13, weight: .medium))
                            .foregroundStyle(theme.inkStrong)
                            .lineLimit(1)
                    }
                    .layoutPriority(1)

                    Spacer(minLength: 6)

                    if let overrideText = statusOverrideText {
                        Text(overrideText)
                            .font(.system(size: 10.5, weight: .medium, design: .monospaced))
                            .monospacedDigit()
                            .foregroundStyle(statusBadgeColor)
                            .padding(.horizontal, 7)
                            .padding(.vertical, 3)
                            .background(statusBadgeColor.opacity(0.12))
                            .clipShape(RoundedRectangle(cornerRadius: 5, style: .continuous))
                            .lineLimit(1)
                    } else {
                        HStack(spacing: 10) {
                            GeminiMiniCluster(
                                label: "5h",
                                bucket: account.bucket(for: "gemini-5h"),
                                theme: theme
                            )
                            GeminiMiniCluster(
                                label: "Weekly",
                                bucket: account.bucket(for: "gemini-weekly"),
                                theme: theme
                            )
                        }
                    }

                    Image(systemName: "chevron.down")
                        .font(.system(size: 11, weight: .medium))
                        .foregroundStyle(theme.inkSecondary)
                        .rotationEffect(.degrees(isExpanded ? 180 : 0))
                }
                .padding(.vertical, 11)
                .padding(.horizontal, 12)
                .contentShape(Rectangle())
            }
            .buttonStyle(.plain)

            if isExpanded {
                Rectangle()
                    .fill(theme.borderSubtle)
                    .frame(height: 1)

                VStack(spacing: 10) {
                    QuotaMetersGrid(
                        account: account,
                        now: now,
                        theme: theme,
                        usesCardPalette: true
                    )

                    HStack(spacing: 8) {
                        Button(action: onSwitch) {
                            Text("Switch to \(account.alias)")
                                .font(.system(size: 12, weight: .medium))
                                .foregroundStyle(theme.inkStrong)
                                .frame(maxWidth: .infinity)
                                .frame(height: 30)
                                .background(
                                    isHoveringSwitch && canSwitch
                                        ? theme.surfaceHover
                                        : theme.pillBg
                                )
                                .clipShape(RoundedRectangle(cornerRadius: 7, style: .continuous))
                                .overlay(
                                    RoundedRectangle(cornerRadius: 7, style: .continuous)
                                        .strokeBorder(
                                            isHoveringSwitch && canSwitch
                                                ? theme.inkSecondary.opacity(0.5)
                                                : theme.borderCard,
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
                                .font(.system(size: 12, weight: .semibold))
                                .foregroundStyle(isHoveringOverflow ? theme.inkStrong : theme.inkSecondary)
                                .frame(width: 30, height: 30)
                                .background(isHoveringOverflow ? theme.surfaceHover : Color.clear)
                                .clipShape(RoundedRectangle(cornerRadius: 7, style: .continuous))
                                .overlay(
                                    RoundedRectangle(cornerRadius: 7, style: .continuous)
                                        .strokeBorder(theme.borderCard, lineWidth: 1)
                                )
                                .contentShape(Rectangle())
                        }
                        .menuStyle(.borderlessButton)
                        .menuIndicator(.hidden)
                        .fixedSize()
                        .disabled(!isOnline || isBusy)
                        .opacity(!isOnline || isBusy ? 0.35 : 1.0)
                        .onHover { hovering in
                            isHoveringOverflow = hovering
                        }
                    }
                    .padding(.top, 2)
                }
                .padding(.horizontal, 12)
                .padding(.top, 10)
                .padding(.bottom, 12)
            }
        }
        .background(theme.surfaceCard)
        .clipShape(RoundedRectangle(cornerRadius: 10, style: .continuous))
        .overlay(
            RoundedRectangle(cornerRadius: 10, style: .continuous)
                .strokeBorder(
                    isHoveringCard ? theme.borderHover : theme.borderCard,
                    lineWidth: 1
                )
        )
        .opacity(isOnline ? 1.0 : 0.45)
        .onHover { hovering in
            isHoveringCard = hovering
        }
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

private struct GeminiMiniCluster: View {
    let label: String
    let bucket: BucketSnapshot?
    let theme: Theme

    private var fillFraction: CGFloat {
        guard let bucket else { return 0 }
        return CGFloat(min(max(bucket.percent, 2), 100)) / 100.0
    }

    private var fillColor: Color {
        guard let bucket else { return theme.trackBg }
        if bucket.percent <= 15 {
            return theme.statusRed
        }
        if bucket.percent <= 40 {
            return theme.statusAmber
        }
        return theme.statusGreen
    }

    private var percentText: String {
        bucket.map { "\($0.percent)%" } ?? "—"
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 3) {
            HStack(spacing: 2) {
                Text(label)
                    .font(.system(size: 10, weight: .medium))
                    .foregroundStyle(theme.inkSecondary)
                    .lineLimit(1)

                Spacer(minLength: 2)

                Text(percentText)
                    .font(.system(size: 10, weight: .medium, design: .monospaced))
                    .monospacedDigit()
                    .foregroundStyle(theme.inkPrimary)
                    .lineLimit(1)
            }

            GeometryReader { proxy in
                ZStack(alignment: .leading) {
                    Capsule()
                        .fill(theme.trackBg)

                    Capsule()
                        .fill(fillColor)
                        .frame(width: max(0, proxy.size.width * fillFraction))
                        .animation(.easeOut(duration: 0.35), value: fillFraction)
                }
            }
            .frame(height: 4)
        }
        .frame(width: 72)
    }
}
