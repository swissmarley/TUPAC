import XCTest
@testable import TupacVZ

final class SpecTests: XCTestCase {
    /// The Go side writes this exact shape (internal/vmm/spec.go); decoding must not drift.
    func testDecodesGoSpec() throws {
        let json = """
        {
          "version": 1, "sandboxId": "sbx-k7f3x9m2q4", "os": "linux", "cpu": 2, "memoryBytes": 1073741824,
          "disks": [{"path": "/tmp/disk.img", "sync": "full"}],
          "linux": {"kernel": "/k", "initrd": "/i", "cmdline": "console=hvc0", "rosetta": false, "machineIdentifier": "/m"},
          "network": {"mode": "nat", "macAddress": "02:6b:37:66:33:78"},
          "vsock": {"agentPort": 1024, "bridgeSocket": "/var/tupac/run/sbx/agent.sock"},
          "console": {"logPath": "/tmp/console.log"},
          "control": {"socket": "/var/tupac/run/sbx/ctl.sock"},
          "balloon": true,
          "exitFile": "/var/tupac/run/sbx/exit.json"
        }
        """
        let path = NSTemporaryDirectory() + "spec-\(UUID().uuidString).json"
        try json.write(toFile: path, atomically: true, encoding: .utf8)
        let spec = try VMSpec.load(path: path)
        XCTAssertEqual(spec.cpu, 2)
        XCTAssertEqual(spec.linux?.kernel, "/k")
        XCTAssertEqual(spec.linux?.machineIdentifier, "/m")
        XCTAssertEqual(spec.network.mode, "nat")
        XCTAssertNil(spec.macos)
        XCTAssertNil(spec.restoreState)
    }

    func testRejectsUnknownVersion() throws {
        let path = NSTemporaryDirectory() + "spec-\(UUID().uuidString).json"
        try #"{"version": 99}"#.write(toFile: path, atomically: true, encoding: .utf8)
        XCTAssertThrowsError(try VMSpec.load(path: path))
    }

    func testExitFile() throws {
        let path = NSTemporaryDirectory() + "exit-\(UUID().uuidString).json"
        writeExitFile(path: path, code: .vmLimit, reason: "vm-limit", message: "too many")
        let obj = try JSONSerialization.jsonObject(with: Data(contentsOf: URL(fileURLWithPath: path))) as? [String: Any]
        XCTAssertEqual(obj?["code"] as? Int, 12)
        XCTAssertEqual(obj?["reason"] as? String, "vm-limit")
    }
}
