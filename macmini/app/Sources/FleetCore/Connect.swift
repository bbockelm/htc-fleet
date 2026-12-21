import Foundation

/// The program that connects this Mac, which root runs.
public let zygoteProgram = "/opt/htc-zygote/htc-zygote"

/// What an administrator approves: htc-zygote connect, as root, for a fleet,
/// with the user who follows the enrollment in this app.
public struct AdminCommand: Equatable {
    public let service: String
    public let uid: UInt32

    public init(service: String, uid: UInt32) {
        self.service = service
        self.uid = uid
    }

    /// The command for the shell, every word quoted.
    public var shell: String {
        [zygoteProgram, "connect", "-service", service, "-for", String(uid)].map(shellQuote).joined(separator: " ")
    }

    /// The text of the macOS dialog that asks for an administrator.
    public var prompt: String {
        "HTC Fleet wants to connect this Mac to \(hostOf(service)), to lend it to that fleet."
    }

    /// The AppleScript that runs it with the standard macOS dialog for an
    /// administrator's approval. Neither the name nor the password reaches
    /// this app.
    public var appleScript: String {
        "do shell script \(appleScriptString(shell)) with prompt \(appleScriptString(prompt)) with administrator privileges"
    }
}

/// shellQuote makes a word safe for a POSIX shell.
public func shellQuote(_ word: String) -> String {
    "'" + word.replacingOccurrences(of: "'", with: "'\\''") + "'"
}

/// appleScriptString makes text an AppleScript string literal.
public func appleScriptString(_ text: String) -> String {
    "\"" + text.replacingOccurrences(of: "\\", with: "\\\\").replacingOccurrences(of: "\"", with: "\\\"") + "\""
}

/// The steps of connecting this Mac.
public enum ConnectStep: Equatable {
    case idle
    /// The person is asked whether to connect to this fleet. service is
    /// nil if they have to type the address.
    case confirm(service: String?)
    /// macOS asks for an administrator.
    case authorizing(service: String)
    /// The agent shows a code, or waits for staff.
    case following(service: String)
    case connected(service: String)
    case failed(String)
}

/// ConnectFlow is what the Connect window does, apart from the window. A link
/// from a web page only fills in the address: nothing runs before the person
/// confirms.
public struct ConnectFlow: Equatable {
    public private(set) var step: ConnectStep = .idle
    /// What the agent last said, while following.
    public private(set) var connecting: Connecting?

    public init() {}

    /// open starts from a link of a fleet's Add a machine page.
    public mutating func open(link: URL, glance: Glance?) {
        switch connectLink(link) {
        case .failure(let e): step = .failed(e.message)
        case .success(let service): ask(service, glance: glance)
        }
    }

    /// open starts from the menu: with the fleet that htc-zygote is set up
    /// for, if there is one.
    public mutating func open(glance: Glance?) {
        ask(glance?.service.flatMap(fleetAddress), glance: glance)
    }

    private mutating func ask(_ service: String?, glance: Glance?) {
        connecting = nil
        if let glance, glance.connected, let now = glance.service {
            if service == nil || service == now {
                step = .connected(service: now)
            } else {
                step = .failed("This Mac is connected to \(hostOf(now)). To connect it to another fleet, remove it from that one first.")
            }
            return
        }
        step = .confirm(service: service)
    }

    /// confirm is the person's click. It returns what the administrator is
    /// asked to approve, if the address can be used.
    public mutating func confirm(address: String, uid: UInt32) -> AdminCommand? {
        guard case .confirm(let given) = step else { return nil }
        guard let service = fleetAddress(given ?? address.trimmingCharacters(in: .whitespaces)) else { return nil }
        step = .authorizing(service: service)
        return AdminCommand(service: service, uid: uid)
    }

    /// AdminResult is how the administrator's command ended.
    public enum AdminResult: Equatable {
        case ran
        case cancelled
        case failed(String)
    }

    public mutating func authorized(_ result: AdminResult) {
        guard case .authorizing(let service) = step else { return }
        switch result {
        case .ran: step = .following(service: service)
        case .cancelled: step = .confirm(service: service)
        case .failed(let text): step = .failed(text)
        }
    }

    /// update follows the agent while it connects.
    public mutating func update(_ glance: Glance) {
        guard case .following(let service) = step else { return }
        connecting = glance.connecting
        if glance.connected || glance.connecting?.done == true {
            step = .connected(service: glance.service ?? service)
        } else if let failed = glance.connecting?.failed {
            step = .failed(failed)
        }
    }

    public mutating func cancel() {
        step = .idle
        connecting = nil
    }
}

/// adminFailure makes the error text of a command that ran as root fit to
/// show.
public func adminFailure(_ text: String) -> String {
    var s = text.trimmingCharacters(in: .whitespacesAndNewlines)
    if let line = s.split(separator: "\n").last { s = String(line) }
    if s.hasPrefix("htc-zygote: ") { s.removeFirst("htc-zygote: ".count) }
    return s.isEmpty ? "Connecting did not work." : sentence(s)
}
