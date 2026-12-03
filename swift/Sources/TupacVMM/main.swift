// tupac-vmm: hosts exactly one Virtualization.framework VM.
//
//   tupac-vmm run --spec <runtime>/<id>/spec.json
//   tupac-vmm probe            # JSON host capability report for `tupac doctor`
//   tupac-vmm version
//
// The process is spawned detached (own session) by the TUPAC worker and outlives worker
// restarts. It reports its outcome through the spec's exit file (see ExitCode).
import Foundation
import TupacVZ
import Virtualization

let version = "0.2.0-dev"

func usage() -> Never {
    FileHandle.standardError.write("usage: tupac-vmm run --spec <path> | probe | version\n".data(using: .utf8)!)
    exit(2)
}

let args = CommandLine.arguments
guard args.count >= 2 else { usage() }

switch args[1] {
case "version":
    print(version)
    exit(0)

case "probe":
    let report = probeHost()
    let data = try! JSONSerialization.data(withJSONObject: report, options: [.prettyPrinted, .sortedKeys])
    print(String(data: data, encoding: .utf8)!)
    exit(VZVirtualMachine.isSupported ? 0 : ExitCode.unsupported.rawValue)

case "run":
    guard args.count >= 4, args[2] == "--spec" else { usage() }
    let spec: VMSpec
    do {
        spec = try VMSpec.load(path: args[3])
    } catch {
        logJSON("error", "cannot load spec", ["path": args[3], "err": "\(error)"])
        exit(ExitCode.configError.rawValue)
    }
    guard VZVirtualMachine.isSupported else {
        writeExitFile(path: spec.exitFile, code: .unsupported, reason: "unsupported", message: "Virtualization.framework not supported on this host")
        exit(ExitCode.unsupported.rawValue)
    }
    // Never die from SIGPIPE when a bridge client disconnects.
    signal(SIGPIPE, SIG_IGN)

    let controller = VMController(spec: spec)

    // SIGTERM / SIGINT: graceful guest stop, then force after 15 s.
    var signalSources: [DispatchSourceSignal] = []
    for sig in [SIGTERM, SIGINT] {
        signal(sig, SIG_IGN)
        let src = DispatchSource.makeSignalSource(signal: sig, queue: .main)
        src.setEventHandler { controller.stop(graceful: true, timeout: 15) { _ in } }
        src.resume()
        signalSources.append(src)
    }

    logJSON("info", "tupac-vmm starting", ["version": version, "sandbox": spec.sandboxId, "os": spec.os, "pid": Int(getpid())])
    DispatchQueue.main.async { controller.boot() }
    dispatchMain()

default:
    usage()
}
