import Foundation
import TupacVZ
import Virtualization

/// Owns one VZVirtualMachine. All VZ calls happen on the main queue.
final class VMController: NSObject, VZVirtualMachineDelegate {
    let spec: VMSpec
    private var vm: VZVirtualMachine!
    private var canSave = false
    private let started = Date()
    private var finishing = false
    /// Live vsock connections must be retained until both pump directions finish.
    private var connections: [ObjectIdentifier: VZVirtioSocketConnection] = [:]
    private let connLock = NSLock()
    /// Rate-limited logging of vsock connection failures (agent not listening yet).
    private var vsockFailures = 0
    private var lastVsockLog = Date.distantPast
    /// Netstack frame relays (file-handle NICs), alive for the VM's lifetime.
    private var relays: [FrameRelay] = []

    init(spec: VMSpec) {
        self.spec = spec
    }

    // MARK: lifecycle

    func boot() {
        let config: VZVirtualMachineConfiguration
        do {
            let builder = ConfigBuilder(spec: spec)
            config = try builder.build()
            relays = builder.relays
            relays.forEach { $0.start() }
        } catch {
            finish(.configError, "invalid-config", "\(error)")
            return
        }
        do {
            try config.validateSaveRestoreSupport()
            canSave = true
        } catch {
            canSave = false
            logJSON("warn", "save/restore not supported for this configuration", ["err": "\(error)"])
        }
        vm = VZVirtualMachine(configuration: config, queue: .main)
        vm.delegate = self

        do {
            try startControlServer()
            try startVsockBridge()
        } catch {
            finish(.configError, "sockets", "\(error)")
            return
        }

        if let state = spec.restoreState, !state.isEmpty {
            logJSON("info", "restoring saved state", ["path": state])
            vm.restoreMachineStateFrom(url: URL(fileURLWithPath: state)) { [weak self] err in
                guard let self else { return }
                if let err {
                    self.finish(.restoreFailed, "restore-failed", "\(err)")
                    return
                }
                self.vm.resume { result in
                    if case .failure(let e) = result {
                        self.finish(.restoreFailed, "resume-failed", "\(e)")
                    } else {
                        logJSON("info", "vm resumed from saved state", ["sandbox": self.spec.sandboxId])
                    }
                }
            }
            return
        }
        vm.start { [weak self] result in
            guard let self else { return }
            switch result {
            case .success:
                logJSON("info", "vm started", ["sandbox": self.spec.sandboxId, "os": self.spec.os])
            case .failure(let error):
                if let vzErr = error as? VZError, vzErr.code == .virtualMachineLimitExceeded {
                    self.finish(.vmLimit, "vm-limit", "\(error)")
                } else {
                    self.finish(.guestError, "start-failed", "\(error)")
                }
            }
        }
    }

    func stateName() -> String {
        guard let vm else { return "starting" }
        switch vm.state {
        case .stopped: return "stopped"
        case .running: return "running"
        case .paused: return "paused"
        case .error: return "error"
        case .starting: return "starting"
        case .pausing: return "running"
        case .resuming: return "starting"
        case .stopping: return "stopping"
        case .saving: return "saving"
        case .restoring: return "starting"
        @unknown default: return "error"
        }
    }

    /// Writes the exit file and terminates the process.
    func finish(_ code: ExitCode, _ reason: String, _ message: String) {
        if finishing { return }
        finishing = true
        logJSON(code == .clean || code == .saved ? "info" : "error", "vmm exiting",
                ["code": Int(code.rawValue), "reason": reason, "message": message])
        writeExitFile(path: spec.exitFile, code: code, reason: reason, message: message)
        unlink(spec.control.socket)
        unlink(spec.vsock.bridgeSocket)
        exit(code.rawValue)
    }

    // MARK: VZVirtualMachineDelegate

    func guestDidStop(_ virtualMachine: VZVirtualMachine) {
        finish(.clean, "guest-stopped", "")
    }

    func virtualMachine(_ virtualMachine: VZVirtualMachine, didStopWithError error: Error) {
        finish(.guestError, "stopped-with-error", "\(error)")
    }

    func virtualMachine(_ virtualMachine: VZVirtualMachine, networkDevice: VZNetworkDevice,
                        attachmentWasDisconnectedWithError error: Error) {
        logJSON("warn", "network attachment disconnected", ["err": "\(error)"])
    }

    // MARK: control operations (main queue)

    func stop(graceful: Bool, timeout: Int, reply: @escaping (Error?) -> Void) {
        if graceful, vm.canRequestStop {
            do {
                try vm.requestStop()
                reply(nil)
                DispatchQueue.main.asyncAfter(deadline: .now() + .seconds(max(1, timeout))) { [weak self] in
                    self?.forceStop()
                }
                return
            } catch {
                logJSON("warn", "requestStop failed, forcing", ["err": "\(error)"])
            }
        }
        reply(nil)
        forceStop()
    }

    func forceStop() {
        guard vm.canStop else {
            finish(.clean, "stopped", "")
            return
        }
        vm.stop { [weak self] err in
            self?.finish(.clean, "stopped", err.map { "\($0)" } ?? "")
        }
    }

    func pause(reply: @escaping (Error?) -> Void) {
        vm.pause { result in
            if case .failure(let e) = result { reply(e) } else { reply(nil) }
        }
    }

    func resume(reply: @escaping (Error?) -> Void) {
        vm.resume { result in
            if case .failure(let e) = result { reply(e) } else { reply(nil) }
        }
    }

    /// Pauses, saves machine state and (optionally) exits with code 15 for "sleeping".
    func save(path: String, exitAfter: Bool, reply: @escaping (Error?) -> Void) {
        guard canSave else {
            reply(VMMError.unsupported("this VM configuration does not support save/restore"))
            return
        }
        // A VM the caller paused itself (live snapshot) stays paused after saving, so its
        // disks remain consistent with the saved memory until the caller resumes it.
        let wasPaused = vm.state == .paused
        let doSave = {
            self.vm.saveMachineStateTo(url: URL(fileURLWithPath: path)) { [weak self] err in
                guard let self else { return }
                if let err {
                    reply(err)
                    if !wasPaused { self.vm.resume { _ in } }
                    return
                }
                reply(nil)
                if exitAfter {
                    // Give the reply a moment to flush before the process exits.
                    DispatchQueue.main.asyncAfter(deadline: .now() + .milliseconds(100)) {
                        self.finish(.saved, "saved", path)
                    }
                } else if !wasPaused {
                    self.vm.resume { _ in }
                }
            }
        }
        if vm.state == .paused {
            doSave()
        } else {
            vm.pause { result in
                if case .failure(let e) = result { reply(e); return }
                doSave()
            }
        }
    }

    func status() -> [String: Any] {
        [
            "state": stateName(),
            "pid": Int(getpid()),
            "sandboxId": spec.sandboxId,
            "uptimeSec": Int(Date().timeIntervalSince(started)),
            "canSave": canSave,
        ]
    }

    // MARK: sockets

    private func startControlServer() throws {
        let fd = try UnixSocket.listen(path: spec.control.socket)
        UnixSocket.acceptLoop(fd: fd, name: "control") { [weak self] c in
            guard let self else { close(c); return }
            Thread { ControlServer.serve(fd: c, controller: self) }.start()
        }
    }

    /// Each connection to the bridge socket becomes one vsock connection to the guest agent.
    private func startVsockBridge() throws {
        let fd = try UnixSocket.listen(path: spec.vsock.bridgeSocket)
        let port = spec.vsock.agentPort
        UnixSocket.acceptLoop(fd: fd, name: "vsock-bridge") { [weak self] client in
            DispatchQueue.main.async {
                guard let self, let dev = self.vm?.socketDevices.first as? VZVirtioSocketDevice else {
                    close(client)
                    return
                }
                dev.connect(toPort: port) { result in
                    switch result {
                    case .failure(let error):
                        // The agent is not listening yet (still booting): the client retries.
                        self.noteVsockFailure(error)
                        close(client)
                    case .success(let conn):
                        self.retain(conn)
                        let guestFD = conn.fileDescriptor
                        let group = DispatchGroup()
                        for (src, dst) in [(client, guestFD), (guestFD, client)] {
                            group.enter()
                            DispatchQueue.global(qos: .userInitiated).async {
                                UnixSocket.pump(from: src, to: dst)
                                group.leave()
                            }
                        }
                        group.notify(queue: .main) {
                            close(client)
                            conn.close()
                            self.release(conn)
                        }
                    }
                }
            }
        }
    }

    private func noteVsockFailure(_ error: Error) {
        vsockFailures += 1
        let now = Date()
        guard now.timeIntervalSince(lastVsockLog) >= 30 else { return }
        lastVsockLog = now
        logJSON("info", "agent not reachable over vsock yet (guest booting, or agent not running)",
                ["port": Int(spec.vsock.agentPort), "attempts": vsockFailures, "err": "\(error)"])
    }

    private func retain(_ c: VZVirtioSocketConnection) {
        connLock.lock(); connections[ObjectIdentifier(c)] = c; connLock.unlock()
    }

    private func release(_ c: VZVirtioSocketConnection) {
        connLock.lock(); connections.removeValue(forKey: ObjectIdentifier(c)); connLock.unlock()
    }
}
