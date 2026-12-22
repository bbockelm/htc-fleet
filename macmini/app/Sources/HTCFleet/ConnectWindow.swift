import AppKit
import Combine
import FleetCore
import SwiftUI

/// The window that connects this Mac to a fleet.
final class ConnectWindow {
    private let model: ConnectModel
    private var window: NSWindow?

    init(agent: AgentCalls) {
        model = ConnectModel(agent: agent)
    }

    func show(link: URL, glance: Glance?) {
        model.open { $0.open(link: link, glance: glance) }
        present()
    }

    func show(glance: Glance?) {
        model.open(glance: glance)
        present()
    }

    private func present() {
        if window == nil {
            let w = NSWindow(contentRect: NSRect(x: 0, y: 0, width: 440, height: 300),
                             styleMask: [.titled, .closable], backing: .buffered, defer: false)
            w.title = "Connect This Mac"
            w.isReleasedWhenClosed = false
            w.contentView = NSHostingView(rootView: ConnectView(model: model, close: { [weak w] in w?.close() }))
            w.center()
            NotificationCenter.default.addObserver(forName: NSWindow.willCloseNotification, object: w, queue: .main) { [weak self] _ in
                self?.model.hidden()
            }
            window = w
        }
        NSApp.activate()
        window?.makeKeyAndOrderFront(nil)
    }
}

/// ConnectModel runs a ConnectFlow: it asks for the administrator, and
/// follows the agent while it connects.
final class ConnectModel: ObservableObject {
    @Published private(set) var flow = ConnectFlow()
    @Published var typed = ""
    private let agent: AgentCalls
    private var timer: Timer?
    private var shown = false
    /// The process that asks for an administrator, and whether the person
    /// cancelled it.
    private var asking: Process?
    private var cancelled = false

    init(agent: AgentCalls) {
        self.agent = agent
    }

    /// open shows the window again: it goes on with what it does, or
    /// starts with f.
    func open(_ f: ((inout ConnectFlow) -> Void)?) {
        shown = true
        switch flow.step {
        case .authorizing: break // the dialog is up
        case .following: poll()
        default:
            let before = flow.step
            f?(&flow)
            if flow.step != before { typed = "" }
        }
        follow()
    }

    /// open from the menu keeps a question that is asked, unless an
    /// enrollment for this user goes on.
    func open(glance: Glance?) {
        if case .confirm = flow.step {
            open { $0.reopen(glance: glance) }
        } else {
            open { $0.open(glance: glance) }
        }
    }

    /// hidden is the window's closing: nothing is followed while it is closed.
    func hidden() {
        shown = false
        follow()
    }

    var canConfirm: Bool {
        if case .confirm(let given) = flow.step { return given != nil || fleetAddress(typed.trimmingCharacters(in: .whitespaces)) != nil }
        return false
    }

    /// confirm is the person's click: macOS asks for an administrator, and
    /// htc-zygote connect runs as root. This app sees neither the name nor
    /// the password.
    func confirm() {
        guard let command = flow.confirm(address: typed, uid: getuid()) else { return }
        let p = Process()
        p.executableURL = URL(fileURLWithPath: osascriptProgram)
        p.arguments = command.osascriptArguments
        let errors = Pipe()
        p.standardError = errors
        p.standardOutput = FileHandle.nullDevice
        do {
            try p.run()
        } catch {
            flow.authorized(.failed(error.localizedDescription))
            return
        }
        asking = p
        cancelled = false
        DispatchQueue.global().async { [weak self] in
            let text = String(decoding: errors.fileHandleForReading.readDataToEndOfFile(), as: UTF8.self)
            p.waitUntilExit()
            DispatchQueue.main.async {
                guard let self else { return }
                let result = self.cancelled ? .cancelled : adminResult(status: p.terminationStatus, stderr: text)
                self.asking = nil
                let finish = { (glance: Glance?) in
                    self.flow.authorized(result, glance: glance)
                    self.poll()
                    self.follow()
                }
                if result == .cancelled {
                    self.agent.glance { finish(try? $0.get()) }
                } else {
                    finish(nil)
                }
            }
        }
    }

    /// cancelAuthorizing takes the administrator's dialog away. A command
    /// that was approved already goes on as root: the window follows the
    /// enrollment that it starts at once if it is there, or when the window
    /// opens again.
    func cancelAuthorizing() {
        cancelled = true
        asking?.terminate()
    }

    func tryAgain() {
        agent.glance { [weak self] result in
            guard let self else { return }
            self.flow.cancel()
            self.flow.startOver(glance: try? result.get())
            self.typed = ""
            self.follow()
        }
    }

    func cancel() {
        if case .authorizing = flow.step { return }
        flow.cancel()
        follow()
    }

    /// stop ends the enrollment that this window follows.
    func stop() {
        agent.run { try $0.stopConnecting() }
        flow.cancel()
        follow()
    }

    /// follow asks the agent every two seconds while it connects and the
    /// window is open.
    private func follow() {
        let following: Bool
        if case .following = flow.step { following = shown } else { following = false }
        if following, timer == nil {
            timer = Timer.scheduledTimer(withTimeInterval: 2, repeats: true) { [weak self] _ in self?.poll() }
        } else if !following {
            timer?.invalidate()
            timer = nil
        }
    }

    private func poll() {
        agent.glance { [weak self] result in
            guard let self, case .success(let glance) = result else { return }
            self.flow.update(glance)
            self.follow()
        }
    }
}

struct ConnectView: View {
    @ObservedObject var model: ConnectModel
    let close: () -> Void

    var body: some View {
        VStack(alignment: .leading, spacing: 14) {
            content
        }
        .padding(24)
        .frame(width: 440, alignment: .leading)
        .fixedSize(horizontal: false, vertical: true)
    }

    @ViewBuilder private var content: some View {
        switch model.flow.step {
        case .idle:
            Text("Nothing to do.")
            buttons { Button("Close", action: close).keyboardShortcut(.defaultAction) }
        case .confirm(let service):
            Text("Connect this Mac to a fleet?").font(.title2.bold())
            if let service {
                Text("This Mac will lend its spare time to the fleet at:")
                Text(service).font(.body.monospaced()).textSelection(.enabled)
                    .padding(8).frame(maxWidth: .infinity, alignment: .leading)
                    .background(RoundedRectangle(cornerRadius: 6).fill(Color.secondary.opacity(0.12)))
            } else {
                Text("Enter the address of the fleet, or click Add this Mac on the fleet's Add a machine page.")
                TextField("https://fleet.example.org", text: $model.typed).textFieldStyle(.roundedBorder)
            }
            if let other = model.flow.ignored {
                Text("A link to another fleet, \(hostOf(other)), was left aside. To connect to that fleet instead, click Cancel and open its link again.")
                    .font(.callout).foregroundStyle(.orange)
            }
            Text("Connect only to a fleet that you know. Jobs from that fleet run on this Mac while nobody uses it. You can pause it at any time from the menu bar.")
                .font(.callout).foregroundStyle(.secondary)
            Text("macOS asks for an administrator's name and password next.")
                .font(.callout).foregroundStyle(.secondary)
            buttons {
                Button("Cancel") { model.cancel(); close() }.keyboardShortcut(.cancelAction)
                Button("Connect") { model.confirm() }.keyboardShortcut(.defaultAction).disabled(!model.canConfirm)
            }
        case .authorizing:
            Text("Connect this Mac to a fleet?").font(.title2.bold())
            HStack(spacing: 8) {
                ProgressView().controlSize(.small)
                Text("Waiting for an administrator to approve, and for the fleet…")
            }
            buttons { Button("Cancel") { model.cancelAuthorizing() }.keyboardShortcut(.cancelAction) }
        case .following(let service):
            following(service)
        case .connected(let service):
            Text("This Mac is connected").font(.title2.bold())
            Text("It lends its spare time to \(hostOf(service)). The menu bar shows how it is doing.")
            buttons { Button("Done", action: close).keyboardShortcut(.defaultAction) }
        case .failed(let text):
            Text("This Mac is not connected").font(.title2.bold())
            Text(text).textSelection(.enabled)
            buttons {
                Button("Close", action: close).keyboardShortcut(.cancelAction)
                Button("Try Again") { model.tryAgain() }.keyboardShortcut(.defaultAction)
            }
        }
    }

    @ViewBuilder private func following(_ service: String) -> some View {
        let c = model.flow.connecting
        if c?.acceptedBy != nil || model.flow.waitingForStaff {
            Text("Waiting for staff").font(.title2.bold())
            Text("\(c?.acceptedBy.map { "Accepted by \($0). " } ?? "")Staff of \(hostOf(service)) have to approve this Mac. It connects by itself once they do; you may close this window.")
            buttons { Button("Close", action: close).keyboardShortcut(.defaultAction) }
        } else if let code = c?.code {
            Text("Sign in to approve this Mac").font(.title2.bold())
            Text("Open the fleet's page in your browser, sign in, and check that it shows this code:")
            Text(code).font(.system(size: 28, weight: .semibold, design: .monospaced)).textSelection(.enabled)
                .frame(maxWidth: .infinity)
            if let expiry = c?.expiry {
                Text("The code is good until \(expiry.formatted(date: .omitted, time: .shortened)).")
                    .font(.callout).foregroundStyle(.secondary)
            }
            if let note = c?.note { Text(note).font(.callout) }
            HStack {
                Button("Cancel") { model.stop(); close() }
                Spacer()
                Button("Copy Code") {
                    NSPasteboard.general.clearContents()
                    NSPasteboard.general.setString(code, forType: .string)
                }
                Button("Open in Browser") {
                    if let url = browsable(c?.link) { NSWorkspace.shared.open(url) }
                }.keyboardShortcut(.defaultAction).disabled(browsable(c?.link) == nil)
            }
            .padding(.top, 6)
        } else {
            Text("Connecting to \(hostOf(service))").font(.title2.bold())
            HStack(spacing: 8) {
                ProgressView().controlSize(.small)
                Text(c?.note ?? "Getting a code from the fleet…")
            }
            buttons { Button("Cancel") { model.stop(); close() }.keyboardShortcut(.cancelAction) }
        }
    }

    private func buttons<B: View>(@ViewBuilder _ b: () -> B) -> some View {
        HStack {
            Spacer()
            b()
        }
        .padding(.top, 6)
    }
}
