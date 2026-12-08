import Foundation

public enum PoolJSON {
    public static func makeDecoder() -> JSONDecoder {
        let decoder = JSONDecoder()
        decoder.dateDecodingStrategy = .custom { decoder in
            let container = try decoder.singleValueContainer()
            let raw = try container.decode(String.self)
            guard let date = parseRFC3339(raw) else {
                throw DecodingError.dataCorruptedError(
                    in: container,
                    debugDescription: "Invalid RFC3339 timestamp: \(raw)"
                )
            }
            return date
        }
        return decoder
    }

    public static func makeEncoder() -> JSONEncoder {
        let encoder = JSONEncoder()
        encoder.dateEncodingStrategy = .iso8601
        return encoder
    }

    public static func parseRFC3339(_ raw: String) -> Date? {
        if let date = try? Date.ISO8601FormatStyle(includingFractionalSeconds: true).parse(raw) {
            return date
        }
        return try? Date.ISO8601FormatStyle(includingFractionalSeconds: false).parse(raw)
    }
}

public struct StatusResponse: Codable, Sendable, Equatable {
    public let ok: Bool
    public let activePins: Int
    public let active: [String: String]
    public let accounts: [AccountStatus]
    public let events: [PoolEvent]

    public init(
        ok: Bool,
        activePins: Int,
        active: [String: String] = [:],
        accounts: [AccountStatus],
        events: [PoolEvent] = []
    ) {
        self.ok = ok
        self.activePins = activePins
        self.active = active
        self.accounts = accounts
        self.events = events
    }

    private enum CodingKeys: String, CodingKey {
        case ok
        case activePins = "active_pins"
        case active
        case accounts
        case events
    }

    public init(from decoder: Decoder) throws {
        let container = try decoder.container(keyedBy: CodingKeys.self)
        ok = try container.decode(Bool.self, forKey: .ok)
        activePins = try container.decodeIfPresent(Int.self, forKey: .activePins) ?? 0
        active = try container.decodeIfPresent([String: String].self, forKey: .active) ?? [:]
        accounts = try container.decodeIfPresent([AccountStatus].self, forKey: .accounts) ?? []
        events = try container.decodeIfPresent([PoolEvent].self, forKey: .events) ?? []
    }

    public func effectiveActiveAccount(for group: String = "gemini", now: Date = Date()) -> AccountStatus? {
        if let alias = active[group],
           let match = accounts.first(where: { $0.alias == alias }) {
            return match
        }

        var earliestAccount: AccountStatus?
        var earliestUntil: Date?
        for account in accounts {
            guard account.enabled, !account.suspended, !account.authError else {
                continue
            }
            if let until = account.cooldowns?[group], until > now {
                if earliestAccount == nil || until < (earliestUntil ?? .distantFuture) {
                    earliestAccount = account
                    earliestUntil = until
                }
                continue
            }
            return account
        }

        return earliestAccount ?? accounts.first
    }

    public func backupAccounts(excluding activeAlias: String?) -> [AccountStatus] {
        guard let activeAlias else { return accounts }
        return accounts.filter { $0.alias != activeAlias }
    }
}

public struct AccountStatus: Codable, Sendable, Equatable, Identifiable {
    public var id: String { alias }

    public let alias: String
    public let email: String
    public let enabled: Bool
    public let suspended: Bool
    public let authError: Bool
    public let pins: Int
    public let cooldowns: [String: Date]?
    public let quota: AccountQuota?

    public init(
        alias: String,
        email: String,
        enabled: Bool,
        suspended: Bool = false,
        authError: Bool = false,
        pins: Int = 0,
        cooldowns: [String: Date]? = nil,
        quota: AccountQuota? = nil
    ) {
        self.alias = alias
        self.email = email
        self.enabled = enabled
        self.suspended = suspended
        self.authError = authError
        self.pins = pins
        self.cooldowns = cooldowns
        self.quota = quota
    }

    private enum CodingKeys: String, CodingKey {
        case alias
        case email
        case enabled
        case suspended
        case authError = "auth_error"
        case pins
        case cooldowns
        case quota
    }

    public init(from decoder: Decoder) throws {
        let container = try decoder.container(keyedBy: CodingKeys.self)
        alias = try container.decode(String.self, forKey: .alias)
        email = try container.decode(String.self, forKey: .email)
        enabled = try container.decode(Bool.self, forKey: .enabled)
        suspended = try container.decodeIfPresent(Bool.self, forKey: .suspended) ?? false
        authError = try container.decodeIfPresent(Bool.self, forKey: .authError) ?? false
        pins = try container.decodeIfPresent(Int.self, forKey: .pins) ?? 0
        cooldowns = try container.decodeIfPresent([String: Date].self, forKey: .cooldowns)
        quota = try container.decodeIfPresent(AccountQuota.self, forKey: .quota)
    }

    public func bucket(for id: String) -> BucketSnapshot? {
        quota?.buckets.first { $0.bucketID == id }
    }

    public func percent(for id: String) -> Int? {
        bucket(for: id)?.percent
    }

    public func limitingGeminiQuota() -> (percent: Int, label: String)? {
        let fiveHour = percent(for: "gemini-5h")
        let weekly = percent(for: "gemini-weekly")
        switch (fiveHour, weekly) {
        case let (h?, w?):
            if w < h {
                return (w, "gemini wk")
            }
            return (h, "gemini 5h")
        case let (h?, nil):
            return (h, "gemini 5h")
        case let (nil, w?):
            return (w, "gemini wk")
        case (nil, nil):
            return nil
        }
    }

    public func activeCooldown(now: Date = Date()) -> (group: String, until: Date)? {
        guard let cooldowns else { return nil }
        let active = cooldowns
            .filter { $0.value > now }
            .sorted { lhs, rhs in
                if lhs.value != rhs.value {
                    return lhs.value < rhs.value
                }
                return lhs.key < rhs.key
            }
        guard let first = active.first else { return nil }
        return (group: first.key, until: first.value)
    }
}

public struct AccountQuota: Codable, Sendable, Equatable {
    public let fetchedAt: Date
    public let buckets: [BucketSnapshot]

    public init(fetchedAt: Date, buckets: [BucketSnapshot]) {
        self.fetchedAt = fetchedAt
        self.buckets = buckets
    }

    private enum CodingKeys: String, CodingKey {
        case fetchedAt = "fetched_at"
        case buckets
    }

    public init(from decoder: Decoder) throws {
        let container = try decoder.container(keyedBy: CodingKeys.self)
        fetchedAt = try container.decode(Date.self, forKey: .fetchedAt)
        buckets = try container.decodeIfPresent([BucketSnapshot].self, forKey: .buckets) ?? []
    }
}

public struct BucketSnapshot: Codable, Sendable, Equatable, Identifiable {
    public var id: String { bucketID }

    public let bucketID: String
    public let window: String
    public let remainingFraction: Double
    public let resetTime: Date?

    public var percent: Int {
        let rounded = Int((remainingFraction * 100).rounded())
        return min(100, max(0, rounded))
    }

    public init(
        bucketID: String,
        window: String,
        remainingFraction: Double,
        resetTime: Date? = nil
    ) {
        self.bucketID = bucketID
        self.window = window
        self.remainingFraction = remainingFraction
        self.resetTime = resetTime
    }

    private enum CodingKeys: String, CodingKey {
        case bucketID = "bucket_id"
        case window
        case remainingFraction = "remaining_fraction"
        case resetTime = "reset_time"
    }
}

public struct PoolEvent: Codable, Sendable, Equatable, Identifiable {
    public var id: String {
        "\(timestamp.timeIntervalSince1970)-\(type)-\(from ?? "")-\(to ?? "")-\(alias ?? "")-\(group ?? "")-\(reason ?? "")-\(pinsMoved ?? 0)"
    }

    public let timestamp: Date
    public let type: String
    public let from: String?
    public let to: String?
    public let alias: String?
    public let group: String?
    public let reason: String?
    public let resetTime: String?
    public let pinsMoved: Int?

    public init(
        timestamp: Date,
        type: String,
        from: String? = nil,
        to: String? = nil,
        alias: String? = nil,
        group: String? = nil,
        reason: String? = nil,
        resetTime: String? = nil,
        pinsMoved: Int? = nil
    ) {
        self.timestamp = timestamp
        self.type = type
        self.from = from
        self.to = to
        self.alias = alias
        self.group = group
        self.reason = reason
        self.resetTime = resetTime
        self.pinsMoved = pinsMoved
    }

    private enum CodingKeys: String, CodingKey {
        case timestamp
        case type
        case from
        case to
        case alias
        case group
        case reason
        case resetTime = "reset_time"
        case pinsMoved = "pins_moved"
    }

    public func formattedTime(timeZone: TimeZone = .current) -> String {
        var calendar = Calendar(identifier: .gregorian)
        calendar.timeZone = timeZone
        let components = calendar.dateComponents([.hour, .minute, .second], from: timestamp)
        let hour = components.hour ?? 0
        let minute = components.minute ?? 0
        let second = components.second ?? 0
        return String(format: "[%02d:%02d:%02d]", hour, minute, second)
    }

    public var summary: String {
        switch type {
        case "failover":
            let route = routeDescription
            let detail = [group, reason].compactMap(nonEmpty).joined(separator: " ")
            return formatLine(head: "failover", target: route, detail: detail)
        case "manual_switch":
            let route = routeDescription
            let detail: String? = if let pinsMoved, pinsMoved > 0 {
                pinsMoved == 1 ? "1 pin" : "\(pinsMoved) pins"
            } else {
                nil
            }
            return formatLine(head: "manual_switch", target: route, detail: detail)
        case "cooldown":
            let detail = [group, reason].compactMap(nonEmpty).joined(separator: " ")
            return formatLine(head: "cooldown", target: nonEmpty(alias), detail: detail)
        case "token_refresh":
            return formatLine(head: "token_refresh", target: nonEmpty(alias), detail: nonEmpty(reason))
        case "suspended":
            return formatLine(head: "suspended", target: nonEmpty(alias), detail: nonEmpty(reason))
        case "unsuspended":
            return formatLine(head: "unsuspended", target: nonEmpty(alias), detail: nil)
        case "toggle":
            return formatLine(head: "toggle", target: nonEmpty(alias), detail: nonEmpty(reason))
        default:
            let target = routeDescription ?? nonEmpty(alias)
            let detail = [group, reason].compactMap(nonEmpty).joined(separator: " ")
            return formatLine(head: type, target: target, detail: detail)
        }
    }

    private var routeDescription: String? {
        switch (nonEmpty(from), nonEmpty(to)) {
        case let (source?, dest?):
            "\(source) → \(dest)"
        case let (nil, dest?):
            dest
        case let (source?, nil):
            source
        case (nil, nil):
            nil
        }
    }

    private func formatLine(head: String, target: String?, detail: String?) -> String {
        var parts = [head]
        if let target, !target.isEmpty {
            parts.append(target)
        }
        if let detail, !detail.isEmpty {
            parts.append("(\(detail))")
        }
        return parts.joined(separator: " ")
    }

    private func nonEmpty(_ value: String?) -> String? {
        guard let value, !value.isEmpty else { return nil }
        return value
    }
}

public enum CountdownFormatter {
    public static func format(until target: Date?, now: Date = Date()) -> String {
        guard let target else { return "—" }
        let remaining = target.timeIntervalSince(now)
        guard remaining > 0 else { return "—" }

        let totalSeconds = Int(remaining)
        if totalSeconds < 60 {
            return "<1m"
        }

        let totalMinutes = totalSeconds / 60
        let days = totalMinutes / (24 * 60)
        let hours = (totalMinutes % (24 * 60)) / 60
        let minutes = totalMinutes % 60

        if days >= 1 {
            return "\(days)d \(hours)h"
        }
        if hours >= 1 {
            return "\(hours)h \(minutes)m"
        }
        return "\(minutes)m"
    }
}

public enum MenuBarState: String, Sendable, Equatable {
    case active
    case cooldown
    case alert
    case offline
}

public struct MenuBarSummary: Sendable, Equatable {
    public let state: MenuBarState
    public let label: String
    public let headerPill: String
    public let activeAccount: AccountStatus?
    public let backupAccounts: [AccountStatus]

    public init(
        state: MenuBarState,
        label: String,
        headerPill: String,
        activeAccount: AccountStatus?,
        backupAccounts: [AccountStatus]
    ) {
        self.state = state
        self.label = label
        self.headerPill = headerPill
        self.activeAccount = activeAccount
        self.backupAccounts = backupAccounts
    }

    public static func derive(from status: StatusResponse?, now: Date = Date()) -> MenuBarSummary {
        guard let status else {
            return MenuBarSummary(
                state: .offline,
                label: "agy-pool",
                headerPill: "offline",
                activeAccount: nil,
                backupAccounts: []
            )
        }

        let activeAccount = status.effectiveActiveAccount(for: "gemini", now: now)
        let backupAccounts = status.backupAccounts(excluding: activeAccount?.alias)
        let hasSuspended = status.accounts.contains { $0.suspended }
        let hasAuthError = status.accounts.contains { $0.authError }
        let hasAlert = hasSuspended || hasAuthError
        let primaryCooldown = activeAccount?.activeCooldown(now: now)

        let state: MenuBarState = if hasAlert {
            .alert
        } else if primaryCooldown != nil {
            .cooldown
        } else {
            .active
        }

        let label: String = if let activeAccount {
            if state == .alert {
                "\(activeAccount.alias) !"
            } else if let limiting = activeAccount.limitingGeminiQuota() {
                "\(activeAccount.alias) \(limiting.percent)%"
            } else {
                activeAccount.alias
            }
        } else {
            "agy-pool"
        }

        let headerPill: String = switch state {
        case .alert:
            hasSuspended ? "403 alert" : "auth alert"
        case .cooldown:
            if let primaryCooldown {
                "cooldown \(CountdownFormatter.format(until: primaryCooldown.until, now: now))"
            } else {
                "cooldown"
            }
        case .active:
            status.activePins == 1 ? "1 pin" : "\(status.activePins) pins"
        case .offline:
            "offline"
        }

        return MenuBarSummary(
            state: state,
            label: label,
            headerPill: headerPill,
            activeAccount: activeAccount,
            backupAccounts: backupAccounts
        )
    }
}
