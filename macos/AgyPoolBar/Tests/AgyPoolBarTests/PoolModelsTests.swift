import AgyPoolBarCore
import Foundation
import Testing

@Suite("PoolModels")
struct PoolModelsTests {
    @Test("Decodes realistic GET /status payload with fractional and whole-second RFC3339 timestamps")
    func decodeRealisticStatus() throws {
        let json = """
        {
          "ok": true,
          "active_pins": 3,
          "active": {
            "gemini": "backup",
            "3p": "primary"
          },
          "accounts": [
            {
              "alias": "primary",
              "email": "primary@example.com",
              "enabled": true,
              "suspended": false,
              "auth_error": false,
              "pins": 2,
              "cooldowns": {
                "gemini": "2026-12-06T12:13:14.250000Z"
              },
              "quota": {
                "fetched_at": "2026-12-06T11:55:00Z",
                "buckets": [
                  {
                    "bucket_id": "gemini-5h",
                    "window": "5h",
                    "remaining_fraction": 0.72,
                    "reset_time": "2026-12-06T12:13:14Z"
                  },
                  {
                    "bucket_id": "gemini-weekly",
                    "window": "weekly",
                    "remaining_fraction": 0.92,
                    "reset_time": "2026-12-13T07:13:14.5Z"
                  },
                  {
                    "bucket_id": "3p-5h",
                    "window": "5h",
                    "remaining_fraction": 1.0
                  },
                  {
                    "bucket_id": "3p-weekly",
                    "window": "weekly",
                    "remaining_fraction": 0.06,
                    "reset_time": null
                  }
                ]
              }
            },
            {
              "alias": "backup",
              "email": "backup@example.com",
              "enabled": true,
              "suspended": false,
              "auth_error": false
            }
          ],
          "events": [
            {
              "timestamp": "2026-12-06T11:58:32.123456789Z",
              "type": "failover",
              "from": "primary",
              "to": "backup",
              "group": "gemini",
              "reason": "429",
              "reset_time": "2026-12-06T12:13:14Z",
              "pins_moved": 1
            },
            {
              "timestamp": "2026-12-06T11:59:00Z",
              "type": "manual_switch",
              "from": "primary",
              "to": "backup",
              "pins_moved": 3
            }
          ]
        }
        """

        let decoded = try PoolJSON.makeDecoder().decode(StatusResponse.self, from: Data(json.utf8))
        #expect(decoded.ok == true)
        #expect(decoded.activePins == 3)
        #expect(decoded.active["gemini"] == "backup")
        #expect(decoded.active["3p"] == "primary")
        #expect(decoded.accounts.count == 2)
        #expect(decoded.events.count == 2)

        let primary = try #require(decoded.accounts.first)
        #expect(primary.id == "primary")
        #expect(primary.pins == 2)
        #expect(primary.email == "primary@example.com")
        #expect(primary.percent(for: "gemini-5h") == 72)
        #expect(primary.percent(for: "gemini-weekly") == 92)
        #expect(primary.percent(for: "3p-5h") == 100)
        #expect(primary.percent(for: "3p-weekly") == 6)
        #expect(primary.bucket(for: "3p-5h")?.resetTime == nil)
        #expect(primary.bucket(for: "3p-weekly")?.resetTime == nil)
        #expect(primary.bucket(for: "gemini-5h")?.resetTime != nil)
        #expect(primary.bucket(for: "gemini-weekly")?.resetTime != nil)
        #expect(primary.cooldowns?["gemini"] != nil)

        let failover = decoded.events[0]
        #expect(failover.formattedTime(timeZone: TimeZone(secondsFromGMT: 0)!) == "[11:58:32]")
        #expect(failover.summary == "failover primary → backup (gemini 429)")

        let manualSwitch = decoded.events[1]
        #expect(manualSwitch.summary == "manual_switch primary → backup (3 pins)")
    }

    @Test("Defaults missing events and accounts to empty arrays")
    func decodeMissingEvents() throws {
        let json = """
        {
          "ok": true,
          "active_pins": 0
        }
        """
        let decoded = try PoolJSON.makeDecoder().decode(StatusResponse.self, from: Data(json.utf8))
        #expect(decoded.ok == true)
        #expect(decoded.accounts.isEmpty)
        #expect(decoded.events.isEmpty)
    }

    @Test("Formats human-readable summaries for all event types")
    func eventSummaries() throws {
        let ts = try #require(PoolJSON.parseRFC3339("2026-12-06T12:00:00Z"))

        let refresh = PoolEvent(timestamp: ts, type: "token_refresh", alias: "backup")
        #expect(refresh.summary == "token_refresh backup")

        let suspended = PoolEvent(timestamp: ts, type: "suspended", alias: "backup", reason: "403 TOS_VIOLATION")
        #expect(suspended.summary == "suspended backup (403 TOS_VIOLATION)")

        let unsuspended = PoolEvent(timestamp: ts, type: "unsuspended", alias: "backup")
        #expect(unsuspended.summary == "unsuspended backup")

        let cooldown = PoolEvent(timestamp: ts, type: "cooldown", alias: "primary", group: "3p", reason: "429")
        #expect(cooldown.summary == "cooldown primary (3p 429)")

        let toggle = PoolEvent(timestamp: ts, type: "toggle", alias: "backup", reason: "disabled")
        #expect(toggle.summary == "toggle backup (disabled)")

        let singlePin = PoolEvent(timestamp: ts, type: "manual_switch", from: "primary", to: "backup", pinsMoved: 1)
        #expect(singlePin.summary == "manual_switch primary → backup (1 pin)")
    }

    @Test("Clamps bucket percent between 0 and 100")
    func bucketPercentClamping() {
        let negative = BucketSnapshot(bucketID: "gemini-5h", window: "5h", remainingFraction: -0.25)
        let over = BucketSnapshot(bucketID: "gemini-5h", window: "5h", remainingFraction: 1.42)
        #expect(negative.percent == 0)
        #expect(over.percent == 100)
    }
}

@Suite("CountdownFormatter")
struct CountdownFormatterTests {
    @Test("Formats days, hours, minutes, sub-minute, past, and nil")
    func countdownFormatting() throws {
        let now = try #require(PoolJSON.parseRFC3339("2026-12-06T12:00:00Z"))

        #expect(CountdownFormatter.format(until: nil, now: now) == "—")
        #expect(CountdownFormatter.format(until: now.addingTimeInterval(-10), now: now) == "—")
        #expect(CountdownFormatter.format(until: now, now: now) == "—")
        #expect(CountdownFormatter.format(until: now.addingTimeInterval(35), now: now) == "<1m")
        #expect(CountdownFormatter.format(until: now.addingTimeInterval(12 * 60 + 20), now: now) == "12m")
        #expect(CountdownFormatter.format(until: now.addingTimeInterval(4 * 3600 + 58 * 60), now: now) == "4h 58m")
        #expect(CountdownFormatter.format(until: now.addingTimeInterval(2 * 86400 + 1 * 3600 + 15 * 60), now: now) == "2d 1h")
    }
}

@Suite("MenuBarSummary")
struct MenuBarSummaryTests {
    @Test("Derives offline state when status is nil")
    func deriveOffline() {
        let summary = MenuBarSummary.derive(from: nil)
        #expect(summary.state == .offline)
        #expect(summary.label == "agy-pool")
        #expect(summary.headerPill == "offline")
        #expect(summary.activeAccount == nil)
        #expect(summary.backupAccounts.isEmpty)
    }

    @Test("Derives active state with hero percent, pin count, and backup split")
    func deriveActive() throws {
        let now = try #require(PoolJSON.parseRFC3339("2026-12-06T12:00:00Z"))
        let primary = AccountStatus(
            alias: "primary",
            email: "primary@example.com",
            enabled: true,
            quota: AccountQuota(
                fetchedAt: now,
                buckets: [
                    BucketSnapshot(bucketID: "gemini-5h", window: "5h", remainingFraction: 0.72),
                ]
            )
        )
        let backup = AccountStatus(alias: "backup", email: "backup@example.com", enabled: true)
        let status = StatusResponse(ok: true, activePins: 3, accounts: [primary, backup])

        let summary = MenuBarSummary.derive(from: status, now: now)
        #expect(summary.state == .active)
        #expect(summary.label == "primary 72%")
        #expect(summary.headerPill == "3 pins")
        #expect(summary.activeAccount == primary)
        #expect(summary.backupAccounts == [backup])
    }

    @Test("Derives cooldown state when primary has an active cooldown")
    func deriveCooldown() throws {
        let now = try #require(PoolJSON.parseRFC3339("2026-12-06T12:00:00Z"))
        let primary = AccountStatus(
            alias: "primary",
            email: "primary@example.com",
            enabled: true,
            cooldowns: ["gemini": now.addingTimeInterval(4 * 60 + 15)],
            quota: AccountQuota(
                fetchedAt: now,
                buckets: [
                    BucketSnapshot(bucketID: "gemini-5h", window: "5h", remainingFraction: 0.0),
                ]
            )
        )
        let status = StatusResponse(ok: true, activePins: 2, accounts: [primary])

        let summary = MenuBarSummary.derive(from: status, now: now)
        #expect(summary.state == .cooldown)
        #expect(summary.label == "primary 0%")
        #expect(summary.headerPill == "cooldown 4m")
    }

    @Test("Derives alert state when any account is suspended or has auth_error")
    func deriveAlert() throws {
        let now = try #require(PoolJSON.parseRFC3339("2026-12-06T12:00:00Z"))
        let primary = AccountStatus(alias: "primary", email: "primary@example.com", enabled: true)
        let suspendedBackup = AccountStatus(
            alias: "backup",
            email: "backup@example.com",
            enabled: true,
            suspended: true
        )
        let suspendedStatus = StatusResponse(ok: true, activePins: 1, accounts: [primary, suspendedBackup])

        let suspendedSummary = MenuBarSummary.derive(from: suspendedStatus, now: now)
        #expect(suspendedSummary.state == .alert)
        #expect(suspendedSummary.label == "primary !")
        #expect(suspendedSummary.headerPill == "403 alert")

        let authBackup = AccountStatus(
            alias: "backup",
            email: "backup@example.com",
            enabled: true,
            authError: true
        )
        let authStatus = StatusResponse(ok: true, activePins: 1, accounts: [primary, authBackup])
        let authSummary = MenuBarSummary.derive(from: authStatus, now: now)
        #expect(authSummary.state == .alert)
        #expect(authSummary.label == "primary !")
        #expect(authSummary.headerPill == "auth alert")
    }

    @Test("Follows failover target and uses limiting Gemini quota in menu bar summary")
    func deriveFailoverAndLimitingQuota() throws {
        let now = try #require(PoolJSON.parseRFC3339("2026-12-06T12:00:00Z"))
        let primary = AccountStatus(
            alias: "primary",
            email: "primary@example.com",
            enabled: true,
            cooldowns: ["gemini": now.addingTimeInterval(4 * 86400)],
            quota: AccountQuota(
                fetchedAt: now,
                buckets: [
                    BucketSnapshot(bucketID: "gemini-5h", window: "5h", remainingFraction: 0.42),
                    BucketSnapshot(bucketID: "gemini-weekly", window: "weekly", remainingFraction: 0.0),
                ]
            )
        )
        let backup = AccountStatus(
            alias: "backup",
            email: "backup@example.com",
            enabled: true,
            quota: AccountQuota(
                fetchedAt: now,
                buckets: [
                    BucketSnapshot(bucketID: "gemini-5h", window: "5h", remainingFraction: 1.0),
                    BucketSnapshot(bucketID: "gemini-weekly", window: "weekly", remainingFraction: 0.59),
                ]
            )
        )
        let status = StatusResponse(
            ok: true,
            activePins: 5,
            active: ["gemini": "backup", "3p": "primary"],
            accounts: [primary, backup]
        )

        let summary = MenuBarSummary.derive(from: status, now: now)
        #expect(summary.state == .active)
        #expect(summary.activeAccount == backup)
        #expect(summary.backupAccounts == [primary])
        #expect(summary.label == "backup 59%")
        #expect(summary.headerPill == "5 pins")
        #expect(primary.limitingGeminiQuota()?.percent == 0)
        #expect(primary.limitingGeminiQuota()?.label == "gemini wk")
        #expect(backup.limitingGeminiQuota()?.percent == 59)
        #expect(backup.limitingGeminiQuota()?.label == "gemini wk")
    }
}

@Suite("AdminClient")
struct AdminClientTests {
    @Test("Sends expected HTTP requests for status, refresh, switch, toggle, unsuspend, and reload")
    func clientRequests() async throws {
        let host = "mock-\(UUID().uuidString.lowercased()).local"
        let baseURL = try #require(URL(string: "http://\(host)"))
        let recorder = RequestRecorder()

        let statusBody = Data(
            """
            {
              "ok": true,
              "active_pins": 2,
              "accounts": [
                {
                  "alias": "backup",
                  "email": "backup@example.com",
                  "enabled": true,
                  "suspended": false,
                  "auth_error": false
                }
              ],
              "events": []
            }
            """.utf8
        )

        MockURLProtocol.register(host: host) { request in
            recorder.record(request)
            let path = request.url?.path ?? ""
            if path == "/reload" {
                let response = HTTPURLResponse(
                    url: request.url!,
                    statusCode: 200,
                    httpVersion: nil,
                    headerFields: ["Content-Type": "application/json"]
                )!
                return (response, Data(#"{"ok":true}"#.utf8))
            }
            let response = HTTPURLResponse(
                url: request.url!,
                statusCode: 200,
                httpVersion: nil,
                headerFields: ["Content-Type": "application/json"]
            )!
            return (response, statusBody)
        }
        defer { MockURLProtocol.unregister(host: host) }

        let client = AdminClient(baseURL: baseURL, session: makeMockSession())

        let status = try await client.fetchStatus()
        #expect(status.activePins == 2)

        _ = try await client.refreshQuota(force: false)
        _ = try await client.refreshQuota(force: true)
        _ = try await client.switchAccount(alias: "backup")
        _ = try await client.toggleAccount(alias: "backup", enabled: false)
        _ = try await client.unsuspendAccount(alias: "backup")
        let reloaded = try await client.reloadConfig()
        #expect(reloaded.ok == true)

        let captured = recorder.snapshot()
        #expect(captured.count == 8)

        #expect(captured[0].method == "GET")
        #expect(captured[0].path == "/status")

        #expect(captured[1].method == "POST")
        #expect(captured[1].path == "/quota/refresh")
        #expect(captured[1].query == nil)

        #expect(captured[2].method == "POST")
        #expect(captured[2].path == "/quota/refresh")
        #expect(captured[2].query == "force=true")

        #expect(captured[3].method == "POST")
        #expect(captured[3].path == "/accounts/switch")
        let switchJSON = try JSONDecoder().decode([String: String].self, from: captured[3].body)
        #expect(switchJSON == ["alias": "backup"])

        #expect(captured[4].method == "POST")
        #expect(captured[4].path == "/accounts/toggle")
        let toggleBody = try JSONSerialization.jsonObject(with: captured[4].body) as? [String: Any]
        #expect(toggleBody?["alias"] as? String == "backup")
        #expect(toggleBody?["enabled"] as? Bool == false)

        #expect(captured[5].method == "POST")
        #expect(captured[5].path == "/accounts/unsuspend")
        let unsuspendJSON = try JSONDecoder().decode([String: String].self, from: captured[5].body)
        #expect(unsuspendJSON == ["alias": "backup"])

        #expect(captured[6].method == "POST")
        #expect(captured[6].path == "/reload")
        #expect(captured[7].method == "GET")
        #expect(captured[7].path == "/status")
    }

    @Test("Surfaces structured HTTP error messages")
    func httpErrorHandling() async throws {
        let host = "mock-\(UUID().uuidString.lowercased()).local"
        let baseURL = try #require(URL(string: "http://\(host)"))

        MockURLProtocol.register(host: host) { request in
            let response = HTTPURLResponse(
                url: request.url!,
                statusCode: 409,
                httpVersion: nil,
                headerFields: ["Content-Type": "application/json"]
            )!
            let payload = Data(#"{"ok":false,"error":"router: account is suspended"}"#.utf8)
            return (response, payload)
        }
        defer { MockURLProtocol.unregister(host: host) }

        let client = AdminClient(baseURL: baseURL, session: makeMockSession())

        await #expect(throws: AdminClientError.httpError(statusCode: 409, message: "router: account is suspended")) {
            _ = try await client.switchAccount(alias: "backup")
        }
    }

    @Test("Maps transport failures to offline error")
    func offlineErrorHandling() async throws {
        let host = "mock-\(UUID().uuidString.lowercased()).local"
        let baseURL = try #require(URL(string: "http://\(host)"))

        MockURLProtocol.register(host: host) { _ in
            throw URLError(.cannotConnectToHost)
        }
        defer { MockURLProtocol.unregister(host: host) }

        let client = AdminClient(baseURL: baseURL, session: makeMockSession())

        await #expect(throws: AdminClientError.offline) {
            _ = try await client.fetchStatus()
        }
    }

    @Test("Maps malformed JSON to decodingError")
    func decodingErrorHandling() async throws {
        let host = "mock-\(UUID().uuidString.lowercased()).local"
        let baseURL = try #require(URL(string: "http://\(host)"))

        MockURLProtocol.register(host: host) { request in
            let response = HTTPURLResponse(
                url: request.url!,
                statusCode: 200,
                httpVersion: nil,
                headerFields: ["Content-Type": "application/json"]
            )!
            return (response, Data("{not-json".utf8))
        }
        defer { MockURLProtocol.unregister(host: host) }

        let client = AdminClient(baseURL: baseURL, session: makeMockSession())

        do {
            _ = try await client.fetchStatus()
            Issue.record("Expected decodingError to be thrown")
        } catch let error as AdminClientError {
            if case .decodingError = error {
                // Expected.
            } else {
                Issue.record("Unexpected AdminClientError: \(error)")
            }
        }
    }

    private func makeMockSession() -> URLSession {
        let configuration = URLSessionConfiguration.ephemeral
        configuration.protocolClasses = [MockURLProtocol.self]
        return URLSession(configuration: configuration)
    }
}

private struct CapturedRequest: Sendable {
    let method: String
    let path: String
    let query: String?
    let body: Data
}

private final class RequestRecorder: @unchecked Sendable {
    private let lock = NSLock()
    private var items: [CapturedRequest] = []

    func record(_ request: URLRequest) {
        let bodyData = readBody(from: request)
        let entry = CapturedRequest(
            method: request.httpMethod ?? "",
            path: request.url?.path ?? "",
            query: request.url?.query,
            body: bodyData
        )
        lock.lock()
        items.append(entry)
        lock.unlock()
    }

    func snapshot() -> [CapturedRequest] {
        lock.lock()
        defer { lock.unlock() }
        return items
    }

    private func readBody(from request: URLRequest) -> Data {
        if let body = request.httpBody {
            return body
        }
        guard let stream = request.httpBodyStream else {
            return Data()
        }
        stream.open()
        defer { stream.close() }
        var data = Data()
        var buffer = [UInt8](repeating: 0, count: 1024)
        while stream.hasBytesAvailable {
            let read = stream.read(&buffer, maxLength: buffer.count)
            if read <= 0 {
                break
            }
            data.append(buffer, count: read)
        }
        return data
    }
}

private final class MockURLProtocol: URLProtocol, @unchecked Sendable {
    typealias Handler = @Sendable (URLRequest) throws -> (HTTPURLResponse, Data)

    private static let registry = HandlerRegistry()

    static func register(host: String, handler: @escaping Handler) {
        registry.set(host: host, handler: handler)
    }

    static func unregister(host: String) {
        registry.remove(host: host)
    }

    override class func canInit(with request: URLRequest) -> Bool {
        true
    }

    override class func canonicalRequest(for request: URLRequest) -> URLRequest {
        request
    }

    override func startLoading() {
        guard let host = request.url?.host,
              let handler = Self.registry.get(host: host) else {
            client?.urlProtocol(self, didFailWithError: URLError(.cannotFindHost))
            return
        }

        do {
            let (response, data) = try handler(request)
            client?.urlProtocol(self, didReceive: response, cacheStoragePolicy: .notAllowed)
            client?.urlProtocol(self, didLoad: data)
            client?.urlProtocolDidFinishLoading(self)
        } catch {
            client?.urlProtocol(self, didFailWithError: error)
        }
    }

    override func stopLoading() {}
}

private final class HandlerRegistry: @unchecked Sendable {
    private let lock = NSLock()
    private var handlers: [String: MockURLProtocol.Handler] = [:]

    func set(host: String, handler: @escaping MockURLProtocol.Handler) {
        lock.lock()
        handlers[host] = handler
        lock.unlock()
    }

    func get(host: String) -> MockURLProtocol.Handler? {
        lock.lock()
        defer { lock.unlock() }
        return handlers[host]
    }

    func remove(host: String) {
        lock.lock()
        handlers.removeValue(forKey: host)
        lock.unlock()
    }
}
