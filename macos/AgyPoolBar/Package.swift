// swift-tools-version: 6.0

import PackageDescription

let package = Package(
    name: "AgyPoolBar",
    platforms: [
        .macOS(.v14),
    ],
    products: [
        .library(
            name: "AgyPoolBarCore",
            targets: ["AgyPoolBarCore"]
        ),
        .executable(
            name: "AgyPoolBar",
            targets: ["AgyPoolBar"]
        ),
    ],
    targets: [
        .target(
            name: "AgyPoolBarCore"
        ),
        .executableTarget(
            name: "AgyPoolBar",
            dependencies: ["AgyPoolBarCore"]
        ),
        .testTarget(
            name: "AgyPoolBarTests",
            dependencies: ["AgyPoolBarCore"]
        ),
    ]
)
