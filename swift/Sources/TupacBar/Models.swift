import Foundation

// Subset of the public API types (pkg/types). Unknown fields are ignored by Codable.

struct Slots: Codable, Equatable {
    var total: Int
    var used: Int
    var foreign: Int
    var queued: Int
}

struct Capacity: Codable, Equatable {
    var macosSlots: Slots
    var cpus: Int
    var memoryBudget: UInt64
    var memoryPressure: String?
    var diskAvailBytes: UInt64
    var usedVCPUs: Int
    var usedMemoryBytes: UInt64
    var frozen: Bool?
}

struct NodeInfo: Codable, Identifiable, Equatable {
    var id: String
    var name: String
    var state: String
    var local: Bool?
    var frozen: Bool?
    var lastSeen: Date?
    var capacity: Capacity?
    var sandboxes: Int
}

struct NodeList: Codable { var items: [NodeInfo] }

struct Resources: Codable, Equatable {
    var cpu: Int
    var memoryMiB: UInt64
    var diskGiB: UInt64?
}

struct NetworkInfo: Codable, Equatable { var profile: String? }

struct Sandbox: Codable, Identifiable, Equatable {
    var id: String
    var name: String?
    var os: String
    var state: String
    var stateReason: String?
    var image: String
    var resources: Resources
    var network: NetworkInfo?
    var nodeId: String?
    var queuePosition: Int?
    var createdAt: Date

    var displayName: String { (name?.isEmpty == false ? name! : image) }
    var isMacOS: Bool { os == "macos" }
}

struct SandboxList: Codable { var items: [Sandbox] }

struct Preview: Codable, Identifiable, Equatable {
    var id: String
    var port: Int
    var access: String
    var url: String
}

struct PreviewList: Codable { var items: [Preview] }
struct PreviewLink: Codable { var url: String }

struct KillSwitch: Codable, Equatable {
    var engaged: Bool
    var mode: String?
    var engagedAt: Date?
    var affected: [String]?
}

struct UISession: Codable { var token: String; var path: String }

struct Info: Codable { var version: String; var caller: String; var features: [String]? }

struct Event: Codable {
    var seq: Int64
    var time: Date
    var type: String
    var subject: String?
    var actor: String?
}

struct Problem: Codable, Error, LocalizedError {
    var type: String?
    var title: String?
    var status: Int?
    var detail: String?
    var errorDescription: String? { detail ?? title ?? "HTTP \(status ?? 0)" }
}

extension JSONDecoder {
    /// Decoder for the API: RFC 3339 dates with or without fractional seconds.
    static var tupac: JSONDecoder {
        let d = JSONDecoder()
        d.dateDecodingStrategy = .custom { dec in
            let s = try dec.singleValueContainer().decode(String.self)
            if let t = parseDate(s) { return t }
            throw DecodingError.dataCorrupted(.init(codingPath: dec.codingPath, debugDescription: "bad date \(s)"))
        }
        return d
    }
}

func parseDate(_ s: String) -> Date? {
    let f = ISO8601DateFormatter()
    f.formatOptions = [.withInternetDateTime, .withFractionalSeconds]
    if let d = f.date(from: s) { return d }
    f.formatOptions = [.withInternetDateTime]
    return f.date(from: s)
}

func formatBytes(_ n: UInt64) -> String {
    ByteCountFormatter.string(fromByteCount: Int64(clamping: n), countStyle: .memory)
}
