import Foundation

public enum AdminClientError: Error, LocalizedError, Sendable, Equatable {
    case offline
    case httpError(statusCode: Int, message: String)
    case decodingError(String)

    public var errorDescription: String? {
        switch self {
        case .offline:
            "agy-pool daemon is offline"
        case let .httpError(statusCode, message):
            message.isEmpty ? "HTTP \(statusCode)" : message
        case let .decodingError(detail):
            "Failed to decode daemon response: \(detail)"
        }
    }
}

public struct AdminClient: Sendable {
    public static let defaultBaseURL = URL(string: "http://127.0.0.1:8319")!

    public let baseURL: URL
    private let session: URLSession

    public init(baseURL: URL = AdminClient.defaultBaseURL, session: URLSession = .shared) {
        self.baseURL = baseURL
        self.session = session
    }

    public func fetchStatus() async throws -> StatusResponse {
        try await send(method: "GET", path: "/status", body: Optional<EmptyBody>.none)
    }

    public func refreshQuota(force: Bool = false) async throws -> StatusResponse {
        let query = force ? [URLQueryItem(name: "force", value: "true")] : []
        return try await send(method: "POST", path: "/quota/refresh", queryItems: query, body: Optional<EmptyBody>.none)
    }

    public func switchAccount(alias: String) async throws -> StatusResponse {
        try await send(method: "POST", path: "/accounts/switch", body: AliasRequest(alias: alias))
    }

    public func toggleAccount(alias: String, enabled: Bool) async throws -> StatusResponse {
        try await send(method: "POST", path: "/accounts/toggle", body: ToggleRequest(alias: alias, enabled: enabled))
    }

    public func unsuspendAccount(alias: String) async throws -> StatusResponse {
        try await send(method: "POST", path: "/accounts/unsuspend", body: AliasRequest(alias: alias))
    }

    public func reloadConfig() async throws -> StatusResponse {
        let _: OKResponse = try await send(method: "POST", path: "/reload", body: Optional<EmptyBody>.none)
        return try await fetchStatus()
    }

    private func send<Response: Decodable, Body: Encodable>(
        method: String,
        path: String,
        queryItems: [URLQueryItem] = [],
        body: Body?
    ) async throws -> Response {
        let url = makeURL(path: path, queryItems: queryItems)
        var request = URLRequest(url: url)
        request.httpMethod = method
        request.setValue("application/json", forHTTPHeaderField: "Accept")
        request.timeoutInterval = 15

        if let body {
            request.setValue("application/json", forHTTPHeaderField: "Content-Type")
            request.httpBody = try PoolJSON.makeEncoder().encode(body)
        }

        let (data, response): (Data, URLResponse)
        do {
            (data, response) = try await session.data(for: request)
        } catch is CancellationError {
            throw CancellationError()
        } catch let urlError as URLError where urlError.code == .cancelled {
            throw CancellationError()
        } catch {
            throw AdminClientError.offline
        }

        guard let httpResponse = response as? HTTPURLResponse else {
            throw AdminClientError.offline
        }

        guard (200 ..< 300).contains(httpResponse.statusCode) else {
            let message = extractErrorMessage(from: data, statusCode: httpResponse.statusCode)
            throw AdminClientError.httpError(statusCode: httpResponse.statusCode, message: message)
        }

        do {
            return try PoolJSON.makeDecoder().decode(Response.self, from: data)
        } catch {
            throw AdminClientError.decodingError(error.localizedDescription)
        }
    }

    private func makeURL(path: String, queryItems: [URLQueryItem]) -> URL {
        var components = URLComponents(url: baseURL, resolvingAgainstBaseURL: false)
        let normalizedBasePath = (components?.path ?? "").trimmingCharacters(in: CharacterSet(charactersIn: "/"))
        let normalizedPath = path.trimmingCharacters(in: CharacterSet(charactersIn: "/"))
        if normalizedBasePath.isEmpty {
            components?.path = "/\(normalizedPath)"
        } else {
            components?.path = "/\(normalizedBasePath)/\(normalizedPath)"
        }
        if !queryItems.isEmpty {
            components?.queryItems = queryItems
        }
        return components?.url ?? baseURL.appendingPathComponent(normalizedPath)
    }

    private func extractErrorMessage(from data: Data, statusCode: Int) -> String {
        if let decoded = try? PoolJSON.makeDecoder().decode(OKResponse.self, from: data),
           let error = decoded.error,
           !error.isEmpty {
            return error
        }
        if let raw = String(data: data, encoding: .utf8)?
            .trimmingCharacters(in: .whitespacesAndNewlines),
           !raw.isEmpty {
            return raw
        }
        return HTTPURLResponse.localizedString(forStatusCode: statusCode)
    }
}

private struct EmptyBody: Encodable {}

private struct AliasRequest: Encodable {
    let alias: String
}

private struct ToggleRequest: Encodable {
    let alias: String
    let enabled: Bool
}

private struct OKResponse: Decodable {
    let ok: Bool
    let error: String?
}
