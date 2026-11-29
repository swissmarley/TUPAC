import Foundation

/// Minimal POSIX helpers for Unix-domain stream sockets.
public enum UnixSocket {
    /// Creates, binds and listens on a Unix socket at path (removing a stale file first).
    public static func listen(path: String, backlog: Int32 = 16) throws -> Int32 {
        unlink(path)
        let fd = socket(AF_UNIX, SOCK_STREAM, 0)
        guard fd >= 0 else { throw posixError("socket") }
        var addr = sockaddr_un()
        addr.sun_family = sa_family_t(AF_UNIX)
        let maxLen = MemoryLayout.size(ofValue: addr.sun_path)
        guard path.utf8.count < maxLen else {
            close(fd)
            throw VMMError.config("socket path too long (\(path.utf8.count) >= \(maxLen)): \(path)")
        }
        withUnsafeMutablePointer(to: &addr.sun_path) { ptr in
            ptr.withMemoryRebound(to: CChar.self, capacity: maxLen) { dst in
                _ = path.withCString { strncpy(dst, $0, maxLen - 1) }
            }
        }
        let len = socklen_t(MemoryLayout<sockaddr_un>.size)
        let rc = withUnsafePointer(to: &addr) {
            $0.withMemoryRebound(to: sockaddr.self, capacity: 1) { bind(fd, $0, len) }
        }
        guard rc == 0 else {
            close(fd)
            throw posixError("bind \(path)")
        }
        chmod(path, 0o600)
        guard Darwin.listen(fd, backlog) == 0 else {
            close(fd)
            throw posixError("listen")
        }
        return fd
    }

    /// Accepts connections forever on a background thread, calling handler for each fd.
    public static func acceptLoop(fd: Int32, name: String, handler: @escaping (Int32) -> Void) {
        let t = Thread {
            while true {
                let c = accept(fd, nil, nil)
                if c < 0 {
                    if errno == EINTR || errno == ECONNABORTED { continue }
                    logJSON("error", "accept failed", ["socket": name, "errno": errno])
                    return
                }
                var one: Int32 = 1
                setsockopt(c, SOL_SOCKET, SO_NOSIGPIPE, &one, socklen_t(MemoryLayout<Int32>.size))
                handler(c)
            }
        }
        t.name = "accept-\(name)"
        t.start()
    }

    /// Copies bytes from src to dst until EOF/error, then half-closes dst.
    public static func pump(from src: Int32, to dst: Int32) {
        var buf = [UInt8](repeating: 0, count: 64 * 1024)
        while true {
            let n = buf.withUnsafeMutableBytes { read(src, $0.baseAddress, $0.count) }
            if n < 0 && errno == EINTR { continue }
            if n <= 0 { break }
            var off = 0
            while off < n {
                let w = buf.withUnsafeBytes { write(dst, $0.baseAddress! + off, n - off) }
                if w < 0 && errno == EINTR { continue }
                if w <= 0 { shutdown(dst, SHUT_WR); return }
                off += w
            }
        }
        shutdown(dst, SHUT_WR)
    }

    static func posixError(_ what: String) -> Error {
        NSError(domain: NSPOSIXErrorDomain, code: Int(errno),
                userInfo: [NSLocalizedDescriptionKey: "\(what): \(String(cString: strerror(errno)))"])
    }
}
