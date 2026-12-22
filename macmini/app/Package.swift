// swift-tools-version:6.0
// The Mac app: a menu bar item that shows how this Mac lends its time, pauses
// and resumes it, and connects the Mac to a fleet.
import PackageDescription

let package = Package(
    name: "htc-fleet-app",
    platforms: [.macOS("26.0")],
    products: [.executable(name: "htc-fleet-app", targets: ["HTCFleet"])],
    targets: [
        .target(name: "FleetCore"),
        .executableTarget(name: "HTCFleet", dependencies: ["FleetCore"]),
        // The tests, as a program: the command line tools have neither XCTest
        // nor Swift Testing's macros.
        .executableTarget(name: "FleetCoreChecks", dependencies: ["FleetCore"]),
    ],
    swiftLanguageModes: [.v5]
)
