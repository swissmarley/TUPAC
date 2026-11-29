import Foundation
import TupacVZ

/// Newline-delimited JSON-RPC 2.0 over the control socket (see internal/vmm/client.go).
/// Methods: status, stop{graceful,timeoutSec}, kill, pause, resume, save{path,exitAfter}.
enum ControlServer {
    static func serve(fd: Int32, controller: VMController) {
        defer { close(fd) }
        var pending = Data()
        var buf = [UInt8](repeating: 0, count: 16 * 1024)
        while true {
            let n = buf.withUnsafeMutableBytes { read(fd, $0.baseAddress, $0.count) }
            if n < 0 && errno == EINTR { continue }
            if n <= 0 { return }
            pending.append(buf, count: n)
            if pending.count > 1 << 20 { return }  // refuse absurd requests
            while let nl = pending.firstIndex(of: 0x0A) {
                let line = pending.subdata(in: pending.startIndex..<nl)
                pending.removeSubrange(pending.startIndex...nl)
                let resp = handle(line: line, controller: controller)
                var out = (try? JSONSerialization.data(withJSONObject: resp, options: [])) ?? Data()
                out.append(0x0A)
                _ = out.withUnsafeBytes { write(fd, $0.baseAddress, $0.count) }
            }
        }
    }

    private static func handle(line: Data, controller: VMController) -> [String: Any] {
        guard let obj = try? JSONSerialization.jsonObject(with: line) as? [String: Any],
              let method = obj["method"] as? String else {
            return ["jsonrpc": "2.0", "id": NSNull(), "error": ["code": -32700, "message": "parse error"]]
        }
        let id = obj["id"] ?? NSNull()
        let params = obj["params"] as? [String: Any] ?? [:]

        // Run the operation on the VM queue and wait for its reply on this (background) thread.
        let sem = DispatchSemaphore(value: 0)
        var result: Any = [String: Any]()
        var failure: String?
        let reply: (Error?) -> Void = { err in
            if let err { failure = "\(err)" }
            sem.signal()
        }
        DispatchQueue.main.async {
            switch method {
            case "status":
                result = controller.status()
                sem.signal()
            case "stop":
                controller.stop(graceful: params["graceful"] as? Bool ?? true,
                                timeout: params["timeoutSec"] as? Int ?? 15, reply: reply)
            case "kill":
                reply(nil)
                controller.forceStop()
            case "pause":
                controller.pause(reply: reply)
            case "resume":
                controller.resume(reply: reply)
            case "save":
                guard let path = params["path"] as? String else {
                    failure = "save: path required"
                    sem.signal()
                    return
                }
                controller.save(path: path, exitAfter: params["exitAfter"] as? Bool ?? true, reply: reply)
            default:
                failure = "unknown method \(method)"
                sem.signal()
            }
        }
        if sem.wait(timeout: .now() + .seconds(300)) == .timedOut {
            failure = "\(method): timed out"
        }
        if let failure {
            return ["jsonrpc": "2.0", "id": id, "error": ["code": -32000, "message": failure]]
        }
        return ["jsonrpc": "2.0", "id": id, "result": result]
    }
}
