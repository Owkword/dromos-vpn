// swift-tools-version: 6.0
import PackageDescription

let package = Package(
    name: "DromosVPN",
    platforms: [
        .iOS(.v17)
    ],
    products: [
        .library(
            name: "DromosVPN",
            targets: ["DromosVPN"]
        ),
        .library(
            name: "DromosPacketTunnel",
            targets: ["DromosPacketTunnel"]
        )
    ],
    targets: [
        .target(
            name: "DromosCore",
            path: "Sources/DromosCore"
        ),
        .target(
            name: "DromosVPN",
            dependencies: ["DromosCore"],
            path: "Sources/DromosVPN"
        ),
        .target(
            name: "DromosPacketTunnel",
            dependencies: ["DromosCore"],
            path: "Sources/DromosPacketTunnel"
        )
    ]
)
