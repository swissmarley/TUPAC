import Foundation

/// Mirror of the Go `vmm.Spec` (internal/vmm/spec.go). Keep both in sync; the schema is
/// documented in api/vmm/vmm.schema.json.
public struct VMSpec: Codable {
    public static let supportedVersion = 1

    public var version: Int
    public var sandboxId: String
    public var os: String  // "linux" | "macos"
    public var cpu: Int
    public var memoryBytes: UInt64
    public var disks: [Disk]
    public var linux: LinuxBoot?
    public var macos: MacOSBoot?
    public var network: Network
    public var vsock: Vsock
    public var shares: [Share]?
    public var console: Console
    public var control: Control
    public var balloon: Bool
    public var restoreState: String?
    public var exitFile: String

    public struct Disk: Codable {
        public var path: String
        public var readOnly: Bool?
        public var sync: String?
    }

    public struct LinuxBoot: Codable {
        public var kernel: String
        public var initrd: String?
        public var cmdline: String
        public var rosetta: Bool?
        /// File holding a VZGenericMachineIdentifier.dataRepresentation; created on first boot.
        /// A saved state restores only with the identifier it was saved with.
        public var machineIdentifier: String?
    }

    public struct MacOSBoot: Codable {
        public var hardwareModel: String
        public var machineIdentifier: String
        public var auxStorage: String
        public var display: Display
    }

    public struct Display: Codable {
        public var width: Int
        public var height: Int
        public var ppi: Int
    }

    public struct Network: Codable {
        public var mode: String  // "none" | "nat" | "filehandle"
        public var macAddress: String?
        public var socketPath: String?   // netstack's socket (filehandle mode)
        public var localSocket: String?  // socket tupac-vmm binds (filehandle mode)
    }

    public struct Vsock: Codable {
        public var agentPort: UInt32
        public var bridgeSocket: String
    }

    public struct Share: Codable {
        public var tag: String
        public var path: String
        public var readOnly: Bool?
    }

    public struct Console: Codable {
        public var logPath: String
    }

    public struct Control: Codable {
        public var socket: String
    }

    public static func load(path: String) throws -> VMSpec {
        let data = try Data(contentsOf: URL(fileURLWithPath: path))
        let spec = try JSONDecoder().decode(VMSpec.self, from: data)
        guard spec.version == supportedVersion else {
            throw VMMError.config("spec version \(spec.version) unsupported (want \(supportedVersion))")
        }
        return spec
    }
}

/// Exit codes shared with the Go side (internal/vmm/spec.go).
public enum ExitCode: Int32 {
    case clean = 0
    case guestError = 10
    case configError = 11
    case vmLimit = 12
    case restoreFailed = 13
    case unsupported = 14
    case saved = 15
}

public enum VMMError: Error, CustomStringConvertible {
    case config(String)
    case unsupported(String)

    public var description: String {
        switch self {
        case .config(let m): return "configuration error: \(m)"
        case .unsupported(let m): return "unsupported: \(m)"
        }
    }
}

/// Writes the exit file the Go worker reads to classify why the VM process ended.
public func writeExitFile(path: String, code: ExitCode, reason: String, message: String) {
    let obj: [String: Any] = [
        "code": Int(code.rawValue),
        "reason": reason,
        "message": message,
        "at": ISO8601DateFormatter().string(from: Date()),
    ]
    guard let data = try? JSONSerialization.data(withJSONObject: obj, options: [.sortedKeys]) else { return }
    let tmp = path + ".tmp"
    if FileManager.default.createFile(atPath: tmp, contents: data, attributes: [.posixPermissions: 0o600]) {
        _ = rename(tmp, path)
    }
}

/// Structured JSON logging to stderr (captured into vmm.log by the worker).
public func logJSON(_ level: String, _ msg: String, _ fields: [String: Any] = [:]) {
    var obj = fields
    obj["level"] = level
    obj["msg"] = msg
    obj["time"] = ISO8601DateFormatter().string(from: Date())
    obj["component"] = "tupac-vmm"
    if let data = try? JSONSerialization.data(withJSONObject: obj, options: [.sortedKeys]),
       let line = String(data: data, encoding: .utf8) {
        FileHandle.standardError.write((line + "\n").data(using: .utf8)!)
    }
}
