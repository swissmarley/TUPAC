import Foundation

/// Minimal client for the tupacd REST API (see api/openapi/tupac.v1.yaml).
struct APIClient: Sendable {
    var baseURL: URL
    var token: String

    private var session: URLSession {
        let c = URLSessionConfiguration.ephemeral
        c.timeoutIntervalForRequest = 30
        c.connectionProxyDictionary = [:] // the API is local or on the tailnet: never proxy
        return URLSession(configuration: c)
    }

    private func request(_ method: String, _ path: String, body: Encodable? = nil, query: [URLQueryItem] = []) throws -> URLRequest {
        guard var comps = URLComponents(url: baseURL.appendingPathComponent(path), resolvingAgainstBaseURL: false) else {
            throw Problem(title: "bad URL")
        }
        if !query.isEmpty { comps.queryItems = query }
        var req = URLRequest(url: comps.url!)
        req.httpMethod = method
        if !token.isEmpty { req.setValue("Bearer \(token)", forHTTPHeaderField: "Authorization") }
        if let body {
            req.httpBody = try JSONEncoder().encode(AnyEncodable(body))
            req.setValue("application/json", forHTTPHeaderField: "Content-Type")
        }
        return req
    }

    func send<T: Decodable>(_ method: String, _ path: String, body: Encodable? = nil, query: [URLQueryItem] = [], as: T.Type) async throws -> T {
        let (data, resp) = try await session.data(for: request(method, path, body: body, query: query))
        let status = (resp as? HTTPURLResponse)?.statusCode ?? 0
        guard (200..<300).contains(status) else {
            var p = (try? JSONDecoder.tupac.decode(Problem.self, from: data)) ?? Problem()
            p.status = status
            throw p
        }
        if T.self == Empty.self { return Empty() as! T }
        return try JSONDecoder.tupac.decode(T.self, from: data)
    }

    struct Empty: Decodable {}

    func info() async throws -> Info { try await send("GET", "v1/info", as: Info.self) }
    func nodes() async throws -> [NodeInfo] { try await send("GET", "v1/nodes", as: NodeList.self).items }
    func sandboxes() async throws -> [Sandbox] {
        try await send("GET", "v1/sandboxes", query: [URLQueryItem(name: "limit", value: "500")], as: SandboxList.self).items
    }
    func killSwitch() async throws -> KillSwitch { try await send("GET", "v1/admin/kill-switch", as: KillSwitch.self) }
    func engageKillSwitch(mode: String) async throws -> KillSwitch {
        try await send("POST", "v1/admin/kill-switch", body: ["mode": mode], as: KillSwitch.self)
    }
    func releaseKillSwitch() async throws { _ = try await send("DELETE", "v1/admin/kill-switch", as: Empty.self) }
    func action(_ id: String, _ action: String) async throws {
        _ = try await send("POST", "v1/sandboxes/\(id)/\(action)", as: Empty.self)
    }
    func previews(_ id: String) async throws -> [Preview] {
        try await send("GET", "v1/sandboxes/\(id)/previews", as: PreviewList.self).items
    }
    func previewLink(_ id: String, _ previewID: String) async throws -> URL? {
        URL(string: try await send("POST", "v1/sandboxes/\(id)/previews/\(previewID)/link", as: PreviewLink.self).url)
    }
    /// One-time dashboard URL (signs the browser in).
    func dashboardURL() async throws -> URL? {
        let s = try await send("POST", "v1/ui/sessions", as: UISession.self)
        return URL(string: baseURL.absoluteString.trimmingCharacters(in: CharacterSet(charactersIn: "/")) + s.path)
    }

    /// Streams events (SSE) until the task is cancelled or the connection drops.
    func events(since: Int64, onEvent: @Sendable (Event) async -> Void) async throws {
        var q = [URLQueryItem(name: "since", value: String(since))]
        if since == 0 { q = [URLQueryItem(name: "tail", value: "1")] }
        var req = try request("GET", "v1/events", query: q)
        req.timeoutInterval = 3600
        req.setValue("text/event-stream", forHTTPHeaderField: "Accept")
        let (bytes, resp) = try await session.bytes(for: req)
        guard (resp as? HTTPURLResponse)?.statusCode == 200 else { throw Problem(title: "event stream refused") }
        for try await line in bytes.lines {
            guard line.hasPrefix("data:") else { continue }
            let json = line.dropFirst(5).trimmingCharacters(in: .whitespaces)
            if let ev = try? JSONDecoder.tupac.decode(Event.self, from: Data(json.utf8)) {
                await onEvent(ev)
            }
        }
    }
}

/// Type-erased Encodable (for request bodies).
struct AnyEncodable: Encodable {
    let value: Encodable
    init(_ v: Encodable) { value = v }
    func encode(to encoder: Encoder) throws { try value.encode(to: encoder) }
}
