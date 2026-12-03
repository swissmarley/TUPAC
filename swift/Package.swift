// swift-tools-version:5.10
import PackageDescription

let package = Package(
    name: "TUPAC",
    platforms: [.macOS("15.0")],
    products: [
        .executable(name: "tupac-vmm", targets: ["TupacVMM"]),
        .executable(name: "TupacBar", targets: ["TupacBar"]),
        .library(name: "TupacVZ", targets: ["TupacVZ"]),
    ],
    targets: [
        // VM spec model + Virtualization.framework configuration builders.
        .target(name: "TupacVZ", path: "Sources/TupacVZ"),
        // One process per VM: lifecycle, JSON-RPC control socket, vsock bridge.
        .executableTarget(name: "TupacVMM", dependencies: ["TupacVZ"], path: "Sources/TupacVMM"),
        // Menu bar app: telemetry, sandboxes, quick actions, kill switch (talks to the API).
        .executableTarget(name: "TupacBar", path: "Sources/TupacBar"),
        .testTarget(name: "TupacBarTests", dependencies: ["TupacBar"], path: "Tests/TupacBarTests"),
        .testTarget(name: "TupacVZTests", dependencies: ["TupacVZ"], path: "Tests/TupacVZTests"),
    ]
)
