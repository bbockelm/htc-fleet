import AppKit
import Combine
import FleetCore
import SwiftUI

/// The window that connects this Mac to a fleet.
final class ConnectWindow {
    private let model: ConnectModel
    private var window: NSWindow?

    init(agent: AgentClient) {
        model = ConnectModel(agent: agent)
    }

    func show(link: URL, glance: Glance?) {
        model.open { $0.open(link: link, glance: glance) }
        present()
    }

    func show(glance: Glance?) {
        model.open { $0.open(glance: glance) }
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
    private let agent: AgentClient
    private var timer: Timer?

    init(agent: AgentClient) {
        self.agent = agent
    }

    func open(_ f: (inout ConnectFlow) -> Void) {
        if case .authorizing = flow.step { return } // the dialog is up
        if case .following = flow.step { return }
        f(&flow)
        typed = ""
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
        let source = command.appleScript
        Thread.detachNewThread { [weak self] in
            var error: NSDictionary?
            NSAppleScript(source: source)?.executeAndReturnError(&error)
            let result: ConnectFlow.AdminResult
            if let error {
                if (error[NSAppleScript.errorNumber] as? Int) == -128 {
                    result = .cancelled
                } else {
                    result = .failed(adminFailure(error[NSAppleScript.errorMessage] as? String ?? ""))
                }
            } else {
                result = .ran
            }
            DispatchQueue.main.async {
                self?.flow.authorized(result)
                self?.poll()
                self?.follow()
            }
        }
    }

    func tryAgain() {
        flow.cancel()
        open { $0.open(glance: try? agent.glance()) }
    }

    func cancel() {
        if case .authorizing = flow.step { return }
        flow.cancel()
        follow()
    }

    /// follow asks the agent every two seconds while it connects.
    private func follow() {
        let following: Bool
        if case .following = flow.step { following = true } else { following = false }
        if following, timer == nil {
            timer = Timer.scheduledTimer(withTimeInterval: 2, repeats: true) { [weak self] _ in self?.poll() }
        } else if !following {
            timer?.invalidate()
            timer = nil
        }
    }

    private func poll() {
        guard let glance = try? agent.glance() else { return }
        flow.update(glance)
        follow()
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
                Text("Enter the address of the fleet, as its Add a machine page shows it.")
                TextField("https://fleet.example.org", text: $model.typed).textFieldStyle(.roundedBorder)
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
        if let owner = c?.acceptedBy {
            Text("Waiting for staff").font(.title2.bold())
            Text("Accepted by \(owner). Staff of \(hostOf(service)) have to approve this Mac too. It connects by itself once they do; you may close this window.")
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
            buttons {
                Button("Copy Code") {
                    NSPasteboard.general.clearContents()
                    NSPasteboard.general.setString(code, forType: .string)
                }
                Button("Open in Browser") {
                    if let url = browsable(c?.link) { NSWorkspace.shared.open(url) }
                }.keyboardShortcut(.defaultAction).disabled(browsable(c?.link) == nil)
            }
        } else {
            Text("Connecting to \(hostOf(service))").font(.title2.bold())
            HStack(spacing: 8) {
                ProgressView().controlSize(.small)
                Text(c?.note ?? "Getting a code from the fleet…")
            }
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
