import AppKit
import ServiceManagement

// --forget, which the package's remove runs as the user at the screen,
// turns Open at Login off and clears the app's settings.
if CommandLine.arguments.contains("--forget") {
    try? SMAppService.mainApp.unregister()
    if let id = Bundle.main.bundleIdentifier { UserDefaults.standard.removePersistentDomain(forName: id) }
    exit(0)
}

// A menu bar item, without a Dock icon.
let app = NSApplication.shared
let delegate = AppDelegate()
app.delegate = delegate
app.setActivationPolicy(.accessory)
app.run()
