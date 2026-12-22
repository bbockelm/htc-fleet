import AppKit
import FleetCore
import ServiceManagement

/// The menu bar item: how this Mac lends its time, and what the person at
/// the screen may do about it.
final class AppDelegate: NSObject, NSApplicationDelegate, NSMenuDelegate {
    private let agent = AgentCalls()
    private var statusItem: NSStatusItem!
    private var timer: Timer?
    private var last: Result<Glance, AgentError> = .failure(.notRunning)
    private lazy var connect = ConnectWindow(agent: agent)
    /// The menu while it is open.
    private var shownMenu: NSMenu?

    func applicationDidFinishLaunching(_ notification: Notification) {
        statusItem = NSStatusBar.system.statusItem(withLength: NSStatusItem.variableLength)
        let menu = NSMenu()
        menu.delegate = self
        menu.autoenablesItems = false
        statusItem.menu = menu
        updateIcon()
        timer = Timer.scheduledTimer(withTimeInterval: 30, repeats: true) { [weak self] _ in self?.refresh() }

        let defaults = UserDefaults.standard
        if !defaults.bool(forKey: "openedBefore") {
            defaults.set(true, forKey: "openedBefore")
            try? SMAppService.mainApp.register()
        }
        refresh { [weak self] in
            guard let self else { return }
            // The package opens the app after it installs: straight to Connect.
            if CommandLine.arguments.contains("--installed"), !self.connected {
                self.connect.show(glance: self.glance)
            }
        }
    }

    func application(_ application: NSApplication, open urls: [URL]) {
        guard let url = urls.first else { return }
        refresh { [weak self] in
            guard let self else { return }
            self.connect.show(link: url, glance: self.glance)
        }
    }

    func applicationShouldHandleReopen(_ sender: NSApplication, hasVisibleWindows flag: Bool) -> Bool {
        refresh { [weak self] in
            guard let self else { return }
            if !self.connected { self.connect.show(glance: self.glance) }
        }
        return false
    }

    private var glance: Glance? { try? last.get() }
    private var connected: Bool { glance?.connected ?? false }

    /// refresh asks the agent how this Mac stands, and shows its answer when
    /// it comes, in the menu too if it is open. then runs after.
    func refresh(then: (() -> Void)? = nil) {
        agent.glance { [weak self] result in
            guard let self else { return }
            let changed = result != self.last
            self.last = result
            self.updateIcon()
            if changed, let menu = self.shownMenu { self.build(menu) }
            then?()
        }
    }

    private func updateIcon() {
        let symbol: String
        switch glance?.state {
        case Glance.lending: symbol = "laptopcomputer"
        case Glance.paused: symbol = "pause.circle"
        case Glance.notWorking: symbol = "exclamationmark.triangle"
        case Glance.waiting: symbol = "hourglass"
        default: symbol = "laptopcomputer.slash"
        }
        let image = NSImage(systemSymbolName: symbol, accessibilityDescription: glance?.title ?? "Not connected")
        image?.isTemplate = true
        statusItem.button?.image = image
        statusItem.button?.toolTip = "HTC Fleet: " + (glance.map { "\($0.title). \($0.reason)" } ?? "not connected")
    }

    // The menu opens at once with what the agent said last, and is made anew
    // when the agent answers again.
    func menuNeedsUpdate(_ menu: NSMenu) {
        shownMenu = menu
        build(menu)
        refresh()
    }

    func menuDidClose(_ menu: NSMenu) {
        shownMenu = nil
    }

    private func build(_ menu: NSMenu) {
        menu.removeAllItems()
        func line(_ title: String, bold: Bool = false) {
            let item = NSMenuItem(title: title, action: nil, keyEquivalent: "")
            if bold {
                item.attributedTitle = NSAttributedString(string: title, attributes: [.font: NSFont.menuFont(ofSize: 0).bold])
            }
            item.isEnabled = false
            menu.addItem(item)
        }
        func action(_ title: String, _ selector: Selector) {
            let item = NSMenuItem(title: title, action: selector, keyEquivalent: "")
            item.target = self
            menu.addItem(item)
        }
        switch last {
        case .failure(.notRunning):
            line("Not connected", bold: true)
            line("This Mac does not lend its time yet.")
        case .failure(let e):
            line("Cannot tell how this Mac is", bold: true)
            line(e.message)
        case .success(let g):
            line(g.connected ? "Connected to \(hostOf(g.service ?? ""))" : g.title, bold: true)
            if g.connected { line("\(g.title): \(g.reason)") } else { line(g.reason) }
            if let note = g.note { line(note) }
        }
        menu.addItem(.separator())
        if glance?.offersConnect ?? true { action("Connect This Mac…", #selector(openConnect)) }
        switch glance?.offeredSwitch ?? .none {
        case .pause: action("Pause Lending", #selector(pause))
        case .resume: action("Resume Lending", #selector(resume))
        case .none: break
        }
        if browsable(glance?.machinePage) != nil { action("Open Machine Page", #selector(openMachinePage)) }
        menu.addItem(.separator())
        let login = NSMenuItem(title: "Open at Login", action: #selector(toggleLogin), keyEquivalent: "")
        login.target = self
        login.state = SMAppService.mainApp.status == .enabled ? .on : .off
        menu.addItem(login)
        let quit = NSMenuItem(title: "Quit HTC Fleet", action: #selector(NSApplication.terminate(_:)), keyEquivalent: "q")
        quit.subtitle = "This Mac goes on lending without the app."
        menu.addItem(quit)
    }

    @objc private func openConnect() { connect.show(glance: glance) }

    @objc private func pause() { change { try $0.pause() } }
    @objc private func resume() { change { try $0.resume() } }

    private func change(_ f: @escaping (AgentClient) throws -> Void) {
        agent.run(f) { [weak self] result in
            if case .failure(let error) = result {
                let alert = NSAlert()
                alert.messageText = "That did not work"
                alert.informativeText = error.message
                NSApp.activate()
                alert.runModal()
            }
            self?.refresh()
        }
    }

    @objc private func openMachinePage() {
        if let url = browsable(glance?.machinePage) { NSWorkspace.shared.open(url) }
    }

    @objc private func toggleLogin() {
        let service = SMAppService.mainApp
        do {
            if service.status == .enabled {
                try service.unregister()
            } else {
                try service.register()
            }
        } catch {
            let alert = NSAlert()
            alert.messageText = "Open at Login could not be changed"
            alert.informativeText = error.localizedDescription
            NSApp.activate()
            alert.runModal()
        }
    }
}

private extension NSFont {
    var bold: NSFont { NSFontManager.shared.convert(self, toHaveTrait: .boldFontMask) }
}
