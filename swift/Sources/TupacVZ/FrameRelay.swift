import Foundation

/// Relays Ethernet frames between the guest NIC and the TUPAC netstack (RFC 0001 D5).
///
/// Virtualization.framework gets one end of a SOCK_DGRAM socketpair as the NIC's file handle
/// (one datagram = one frame). The relay binds `localPath` and forwards:
///   guest -> `vmEnd` -> sendto(netstackPath)
///   recvfrom(localPath) -> `vmEnd` -> guest
/// Both socket paths are fixed per sandbox, so tupacd (and its netstack) can restart while
/// the VM keeps running: frames are dropped while nobody listens and flow again as soon as
/// the netstack re-binds its socket.
public final class FrameRelay {
    public let vmFileHandle: FileHandle
    private let vmEnd: Int32
    private let local: Int32
    private let peer: sockaddr_un
    private var dropped: UInt64 = 0

    public init(localPath: String, netstackPath: String) throws {
        var fds: [Int32] = [0, 0]
        guard socketpair(AF_UNIX, SOCK_DGRAM, 0, &fds) == 0 else { throw UnixSocket.posixError("socketpair") }
        for fd in fds { FrameRelay.tune(fd) }
        vmFileHandle = FileHandle(fileDescriptor: fds[0], closeOnDealloc: true)
        vmEnd = fds[1]

        unlink(localPath)
        let sock = socket(AF_UNIX, SOCK_DGRAM, 0)
        guard sock >= 0 else { throw UnixSocket.posixError("socket") }
        FrameRelay.tune(sock)
        var addr = try FrameRelay.address(localPath)
        let rc = withUnsafePointer(to: &addr) {
            $0.withMemoryRebound(to: sockaddr.self, capacity: 1) { bind(sock, $0, socklen_t(MemoryLayout<sockaddr_un>.size)) }
        }
        guard rc == 0 else {
            close(sock)
            throw UnixSocket.posixError("bind \(localPath)")
        }
        chmod(localPath, 0o600)
        // Assign stored properties only after the closures above (no `self` capture).
        local = sock
        peer = try FrameRelay.address(netstackPath)
    }

    /// Apple's guidance for file-handle NICs: large buffers, receive >= 2x send.
    static func tune(_ fd: Int32) {
        var snd: Int32 = 1 << 20
        var rcv: Int32 = 4 << 20
        setsockopt(fd, SOL_SOCKET, SO_SNDBUF, &snd, socklen_t(MemoryLayout<Int32>.size))
        setsockopt(fd, SOL_SOCKET, SO_RCVBUF, &rcv, socklen_t(MemoryLayout<Int32>.size))
        var one: Int32 = 1
        setsockopt(fd, SOL_SOCKET, SO_NOSIGPIPE, &one, socklen_t(MemoryLayout<Int32>.size))
    }

    static func address(_ path: String) throws -> sockaddr_un {
        var addr = sockaddr_un()
        addr.sun_family = sa_family_t(AF_UNIX)
        let maxLen = MemoryLayout.size(ofValue: addr.sun_path)
        guard path.utf8.count < maxLen else {
            throw VMMError.config("socket path too long (\(path.utf8.count) >= \(maxLen)): \(path)")
        }
        withUnsafeMutablePointer(to: &addr.sun_path) { ptr in
            ptr.withMemoryRebound(to: CChar.self, capacity: maxLen) { dst in
                _ = path.withCString { strncpy(dst, $0, maxLen - 1) }
            }
        }
        return addr
    }

    public func start() {
        let out = Thread { [self] in self.guestToNetstack() }
        out.name = "net-out"
        out.qualityOfService = .userInteractive
        out.start()
        let inb = Thread { [self] in self.netstackToGuest() }
        inb.name = "net-in"
        inb.qualityOfService = .userInteractive
        inb.start()
    }

    private func guestToNetstack() {
        var buf = [UInt8](repeating: 0, count: 65536)
        var to = peer
        while true {
            let n = buf.withUnsafeMutableBytes { recv(vmEnd, $0.baseAddress, $0.count, 0) }
            if n < 0 {
                if errno == EINTR { continue }
                logJSON("error", "netrelay: guest read failed", ["errno": errno])
                return
            }
            let w = buf.withUnsafeBytes { b in
                withUnsafePointer(to: &to) {
                    $0.withMemoryRebound(to: sockaddr.self, capacity: 1) {
                        sendto(local, b.baseAddress, n, 0, $0, socklen_t(MemoryLayout<sockaddr_un>.size))
                    }
                }
            }
            if w < 0 { noteDrop(errno) } // netstack not (yet) listening or full: drop like a wire would
        }
    }

    private func netstackToGuest() {
        var buf = [UInt8](repeating: 0, count: 65536)
        while true {
            let n = buf.withUnsafeMutableBytes { recvfrom(local, $0.baseAddress, $0.count, 0, nil, nil) }
            if n < 0 {
                if errno == EINTR { continue }
                logJSON("error", "netrelay: netstack read failed", ["errno": errno])
                return
            }
            let w = buf.withUnsafeBytes { send(vmEnd, $0.baseAddress, n, 0) }
            if w < 0 { noteDrop(errno) }
        }
    }

    private func noteDrop(_ err: Int32) {
        dropped += 1
        if dropped == 1 || dropped % 10000 == 0 {
            logJSON("warn", "netrelay: dropping frames", ["errno": err, "dropped": dropped])
        }
    }
}
