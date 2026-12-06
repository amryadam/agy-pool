import AgyPoolBarCore
import Foundation
import Observation

enum PopoverTab: String, CaseIterable, Identifiable, Sendable {
    case pool
    case switches
    case daemon

    var id: String { rawValue }

    var title: String {
        switch self {
        case .pool: "Pool"
        case .switches: "Switches"
        case .daemon: "Daemon"
        }
    }

    var systemImage: String {
        switch self {
        case .pool: "square.grid.2x2"
        case .switches: "terminal"
        case .daemon: "gearshape"
        }
    }
}

@MainActor
@Observable
final class PoolStore {
    private let adminClient: AdminClient
    private var pollTask: Task<Void, Never>?
    private var toastTask: Task<Void, Never>?
    private var popoverAppearTask: Task<Void, Never>?

    var status: StatusResponse?
    var lastKnownStatus: StatusResponse?
    var isRefreshing = false
    var isBusy = false
    var toastMessage: String?
    var selectedTab: PopoverTab = .pool
    var now = Date()

    var isOnline: Bool { status != nil }

    var displayedStatus: StatusResponse? {
        status ?? lastKnownStatus
    }

    var summary: MenuBarSummary {
        MenuBarSummary.derive(from: status, now: now)
    }

    var endpointDisplay: String {
        let host = adminClient.baseURL.host ?? "127.0.0.1"
        if let port = adminClient.baseURL.port {
            return "\(host):\(port)"
        }
        return host
    }

    init(adminClient: AdminClient = AdminClient()) {
        self.adminClient = adminClient
        startPolling()
    }

    func startPolling() {
        pollTask?.cancel()
        pollTask = Task { [weak self] in
            while !Task.isCancelled {
                guard let self else { return }
                await self.fetchStatus()
                try? await Task.sleep(for: .seconds(15))
            }
        }
    }

    func onPopoverAppear() {
        popoverAppearTask?.cancel()
        popoverAppearTask = Task { [weak self] in
            guard let self else { return }
            await self.fetchStatus()
            guard !Task.isCancelled, self.isOnline else { return }
            await self.refreshQuota(force: false, showFeedback: false)
        }
    }

    func fetchStatus() async {
        now = Date()
        do {
            let response = try await adminClient.fetchStatus()
            applyStatus(response)
        } catch is CancellationError {
            return
        } catch {
            status = nil
        }
    }

    func refreshQuota(force: Bool, showFeedback: Bool = false) async {
        guard !isRefreshing else { return }
        isRefreshing = true
        defer { isRefreshing = false }

        do {
            let response = try await adminClient.refreshQuota(force: force)
            applyStatus(response)
            if showFeedback {
                showToast("Quota refreshed")
            }
        } catch is CancellationError {
            return
        } catch let error as AdminClientError {
            if case .offline = error {
                status = nil
            }
            if showFeedback {
                showToast(error.localizedDescription)
            }
        } catch {
            if showFeedback {
                showToast("Refresh failed")
            }
        }
    }

    func switchAccount(alias: String) async {
        guard !isBusy else { return }
        isBusy = true
        defer { isBusy = false }

        do {
            let response = try await adminClient.switchAccount(alias: alias)
            applyStatus(response)
            let pinLabel = response.activePins == 1 ? "1 pin" : "\(response.activePins) pins"
            showToast("Switched to \(alias) · \(pinLabel)")
        } catch is CancellationError {
            return
        } catch let error as AdminClientError {
            if case .offline = error {
                status = nil
            }
            showToast(error.localizedDescription)
        } catch {
            showToast("Switch failed")
        }
    }

    func toggleAccount(alias: String, enabled: Bool) async {
        guard !isBusy else { return }
        isBusy = true
        defer { isBusy = false }

        do {
            let response = try await adminClient.toggleAccount(alias: alias, enabled: enabled)
            applyStatus(response)
            showToast("\(alias) \(enabled ? "enabled" : "disabled")")
        } catch is CancellationError {
            return
        } catch let error as AdminClientError {
            if case .offline = error {
                status = nil
            }
            showToast(error.localizedDescription)
        } catch {
            showToast("Toggle failed")
        }
    }

    func unsuspendAccount(alias: String) async {
        guard !isBusy else { return }
        isBusy = true
        defer { isBusy = false }

        do {
            let response = try await adminClient.unsuspendAccount(alias: alias)
            applyStatus(response)
            showToast("Quarantine cleared")
        } catch is CancellationError {
            return
        } catch let error as AdminClientError {
            if case .offline = error {
                status = nil
            }
            showToast(error.localizedDescription)
        } catch {
            showToast("Clear failed")
        }
    }

    func reloadConfig() async {
        guard !isBusy else { return }
        isBusy = true
        defer { isBusy = false }

        do {
            let response = try await adminClient.reloadConfig()
            applyStatus(response)
            showToast("Config reloaded")
        } catch is CancellationError {
            return
        } catch let error as AdminClientError {
            if case .offline = error {
                status = nil
            }
            showToast(error.localizedDescription)
        } catch {
            showToast("Reload failed")
        }
    }

    func retryConnection() async {
        await fetchStatus()
        if isOnline {
            showToast("Connected to \(endpointDisplay)")
            await refreshQuota(force: false, showFeedback: false)
        } else {
            showToast("Daemon unreachable")
        }
    }

    func showToast(_ message: String) {
        toastTask?.cancel()
        toastMessage = message
        toastTask = Task { [weak self] in
            try? await Task.sleep(for: .seconds(2))
            guard !Task.isCancelled else { return }
            self?.toastMessage = nil
        }
    }

    private func applyStatus(_ response: StatusResponse) {
        now = Date()
        status = response
        lastKnownStatus = response
    }
}
