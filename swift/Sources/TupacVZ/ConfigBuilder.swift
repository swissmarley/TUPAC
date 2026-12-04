import Foundation
import Virtualization

/// Builds a VZVirtualMachineConfiguration from a VMSpec. Device surface is deliberately
/// minimal (RFC 0001 §4): block, net (optional), vsock, console, entropy, balloon, plus
/// opt-in virtio-fs shares/Rosetta and, for macOS guests, graphics + input.
public final class ConfigBuilder {
    public let spec: VMSpec
    /// Frame relays for file-handle NICs; the caller starts them and keeps them alive.
    public private(set) var relays: [FrameRelay] = []

    public init(spec: VMSpec) { self.spec = spec }

    public func build() throws -> VZVirtualMachineConfiguration {
        let c = VZVirtualMachineConfiguration()
        c.cpuCount = max(VZVirtualMachineConfiguration.minimumAllowedCPUCount,
                         min(spec.cpu, VZVirtualMachineConfiguration.maximumAllowedCPUCount))
        c.memorySize = max(VZVirtualMachineConfiguration.minimumAllowedMemorySize,
                           min(spec.memoryBytes, VZVirtualMachineConfiguration.maximumAllowedMemorySize))

        switch spec.os {
        case "linux":
            try configureLinux(c)
        case "macos":
            try configureMacOS(c)
        default:
            throw VMMError.config("unknown os \(spec.os)")
        }

        c.storageDevices = try spec.disks.map { d in
            let att = try VZDiskImageStorageDeviceAttachment(
                url: URL(fileURLWithPath: d.path),
                readOnly: d.readOnly ?? false,
                cachingMode: .automatic,
                synchronizationMode: syncMode(d.sync))
            return VZVirtioBlockDeviceConfiguration(attachment: att)
        }

        switch spec.network.mode {
        case "none":
            c.networkDevices = []
        case "nat":
            let n = VZVirtioNetworkDeviceConfiguration()
            n.attachment = VZNATNetworkDeviceAttachment()
            if let mac = spec.network.macAddress, let addr = VZMACAddress(string: mac) {
                n.macAddress = addr
            }
            c.networkDevices = [n]
        case "filehandle":
            // Frames are relayed to the TUPAC user-space netstack, which enforces egress policy.
            guard let netPath = spec.network.socketPath, let localPath = spec.network.localSocket else {
                throw VMMError.config("filehandle network needs socketPath and localSocket")
            }
            let relay = try FrameRelay(localPath: localPath, netstackPath: netPath)
            let n = VZVirtioNetworkDeviceConfiguration()
            let att = VZFileHandleNetworkDeviceAttachment(fileHandle: relay.vmFileHandle)
            att.maximumTransmissionUnit = 1500
            n.attachment = att
            if let mac = spec.network.macAddress, let addr = VZMACAddress(string: mac) {
                n.macAddress = addr
            }
            c.networkDevices = [n]
            relays.append(relay)
        default:
            throw VMMError.config("unknown network mode \(spec.network.mode)")
        }

        c.socketDevices = [VZVirtioSocketDeviceConfiguration()]
        c.entropyDevices = [VZVirtioEntropyDeviceConfiguration()]
        if spec.balloon {
            c.memoryBalloonDevices = [VZVirtioTraditionalMemoryBalloonDeviceConfiguration()]
        }

        let console = VZVirtioConsoleDeviceSerialPortConfiguration()
        console.attachment = try consoleAttachment()
        c.serialPorts = [console]

        var shares: [VZDirectorySharingDeviceConfiguration] = []
        for s in spec.shares ?? [] {
            try VZVirtioFileSystemDeviceConfiguration.validateTag(s.tag)
            let dev = VZVirtioFileSystemDeviceConfiguration(tag: s.tag)
            dev.share = VZSingleDirectoryShare(directory: VZSharedDirectory(
                url: URL(fileURLWithPath: s.path), readOnly: s.readOnly ?? false))
            shares.append(dev)
        }
        if spec.os == "linux", spec.linux?.rosetta == true {
            guard VZLinuxRosettaDirectoryShare.availability == .installed else {
                throw VMMError.unsupported("Rosetta for Linux is not installed (softwareupdate --install-rosetta)")
            }
            let dev = VZVirtioFileSystemDeviceConfiguration(tag: "rosetta")
            dev.share = try VZLinuxRosettaDirectoryShare()
            shares.append(dev)
        }
        c.directorySharingDevices = shares

        try c.validate()
        return c
    }

    private func syncMode(_ s: String?) -> VZDiskImageSynchronizationMode {
        switch s {
        case "none": return .none
        case "fsync": return .fsync
        default: return .full
        }
    }

    private func consoleAttachment() throws -> VZFileHandleSerialPortAttachment {
        let path = spec.console.logPath
        if !FileManager.default.fileExists(atPath: path) {
            FileManager.default.createFile(atPath: path, contents: nil, attributes: [.posixPermissions: 0o600])
        }
        guard let h = FileHandle(forWritingAtPath: path) else {
            throw VMMError.config("cannot open console log \(path)")
        }
        h.seekToEndOfFile()
        return VZFileHandleSerialPortAttachment(fileHandleForReading: nil, fileHandleForWriting: h)
    }

    private func configureLinux(_ c: VZVirtualMachineConfiguration) throws {
        guard let l = spec.linux else { throw VMMError.config("linux boot config missing") }
        let bl = VZLinuxBootLoader(kernelURL: URL(fileURLWithPath: l.kernel))
        if let initrd = l.initrd, !initrd.isEmpty {
            bl.initialRamdiskURL = URL(fileURLWithPath: initrd)
        }
        bl.commandLine = l.cmdline
        c.bootLoader = bl
        // A generic platform gets a random identifier unless one is set, and a saved state
        // restores only into a VM with the identifier it was saved with: keep it in a file
        // for the sandbox's lifetime (sleep/wake, memory snapshots).
        let p = VZGenericPlatformConfiguration()
        if let path = l.machineIdentifier, !path.isEmpty {
            let url = URL(fileURLWithPath: path)
            if let data = try? Data(contentsOf: url), let mid = VZGenericMachineIdentifier(dataRepresentation: data) {
                p.machineIdentifier = mid
            } else {
                try p.machineIdentifier.dataRepresentation.write(to: url, options: .atomic)
            }
        }
        c.platform = p
    }

    private func configureMacOS(_ c: VZVirtualMachineConfiguration) throws {
        guard let m = spec.macos else { throw VMMError.config("macos boot config missing") }
        let p = VZMacPlatformConfiguration()

        let hwData = try Data(contentsOf: URL(fileURLWithPath: m.hardwareModel))
        guard let hw = VZMacHardwareModel(dataRepresentation: hwData) else {
            throw VMMError.config("invalid hardware model data")
        }
        guard hw.isSupported else {
            throw VMMError.unsupported("the image's macOS hardware model is not supported by this host")
        }
        p.hardwareModel = hw

        // The identifier comes from the image (tupacd writes it before the first boot, so the
        // VM matches its auxiliary storage); only images without one get a fresh identifier.
        let idURL = URL(fileURLWithPath: m.machineIdentifier)
        if let data = try? Data(contentsOf: idURL), let mid = VZMacMachineIdentifier(dataRepresentation: data) {
            p.machineIdentifier = mid
        } else {
            let mid = VZMacMachineIdentifier()
            try mid.dataRepresentation.write(to: idURL, options: .atomic)
            p.machineIdentifier = mid
        }
        p.auxiliaryStorage = VZMacAuxiliaryStorage(url: URL(fileURLWithPath: m.auxStorage))
        c.platform = p
        c.bootLoader = VZMacOSBootLoader()

        let g = VZMacGraphicsDeviceConfiguration()
        g.displays = [VZMacGraphicsDisplayConfiguration(
            widthInPixels: m.display.width, heightInPixels: m.display.height, pixelsPerInch: m.display.ppi)]
        c.graphicsDevices = [g]
        c.keyboards = [VZUSBKeyboardConfiguration()]
        c.pointingDevices = [VZUSBScreenCoordinatePointingDeviceConfiguration()]
    }
}

/// Host capability report for `tupac-vmm probe` (consumed by `tupac doctor`).
public func probeHost() -> [String: Any] {
    var out: [String: Any] = [
        "vzSupported": VZVirtualMachine.isSupported,
        "minCPU": VZVirtualMachineConfiguration.minimumAllowedCPUCount,
        "maxCPU": VZVirtualMachineConfiguration.maximumAllowedCPUCount,
        "minMemory": VZVirtualMachineConfiguration.minimumAllowedMemorySize,
        "maxMemory": VZVirtualMachineConfiguration.maximumAllowedMemorySize,
        "macOSVersion": ProcessInfo.processInfo.operatingSystemVersionString,
    ]
    switch VZLinuxRosettaDirectoryShare.availability {
    case .installed: out["rosetta"] = "installed"
    case .notInstalled: out["rosetta"] = "not-installed"
    case .notSupported: out["rosetta"] = "not-supported"
    @unknown default: out["rosetta"] = "unknown"
    }
    out["saveRestore"] = true  // macOS 14+ API; the package requires macOS 15
    return out
}
