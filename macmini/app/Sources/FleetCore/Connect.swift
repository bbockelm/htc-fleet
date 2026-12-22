import Foundation

/// The program that connects this Mac, which root runs.
public let zygoteProgram = "/opt/htc-zygote/htc-zygote"

/// The program that runs the AppleScript that asks for an administrator.
public let osascriptProgram = "/usr/bin/osascript"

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

    /// The arguments of osascriptProgram that run appleScript.
    public var osascriptArguments: [String] { ["-e", appleScript] }
}

/// shellQuote makes a word safe for a POSIX shell.
public func shellQuote(_ word: String) -> String {
    "'" + word.replacingOccurrences(of: "'", with: "'\\''") + "'"
}

/// appleScriptString makes text an AppleScript string literal.
public func appleScriptString(_ text: String) -> String {
    "\"" + text.replacingOccurrences(of: "\\", with: "\\\\").replacingOccurrences(of: "\"", with: "\\\"") + "\""
}

/// adminResult reads how osascriptProgram ended: its exit status and what
/// it wrote to standard error.
public func adminResult(status: Int32, stderr: String) -> ConnectFlow.AdminResult {
    if status == 0 { return .ran }
    // AppleScript's error -128 is the administrator's Cancel.
    if stderr.trimmingCharacters(in: .whitespacesAndNewlines).hasSuffix("(-128)") { return .cancelled }
    return .failed(adminFailure(stderr))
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
    /// Whether the Mac waits for staff, while following.
    public private(set) var waitingForStaff = false
    /// The address of a link that was left aside, because the person is
    /// asked about another fleet.
    public private(set) var ignored: String?

    public init() {}

    /// open starts from a link of a fleet's Add a machine page. While the
    /// person is asked about one fleet, a link to another is left aside.
    public mutating func open(link: URL, glance: Glance?) {
        switch connectLink(link) {
        case .failure(let e):
            if case .confirm = step { return }
            step = .failed(e.message)
        case .success(let service):
            if case .confirm(let shown?) = step {
                if shown != service { ignored = service }
                return
            }
            ask(service, glance: glance)
        }
    }

    /// open starts from the menu: it follows an enrollment that goes on, or
    /// a Mac that waits for staff, or else asks with the fleet that
    /// htc-zygote is set up for, if there is one.
    public mutating func open(glance: Glance?) {
        if let glance, goesOn(glance) {
            follow(glance)
            return
        }
        startOver(glance: glance)
    }

    /// reopen shows the window again while it asks: it follows an
    /// enrollment that goes on, which an administrator's approval may have
    /// started, and else keeps the question.
    public mutating func reopen(glance: Glance?) {
        guard case .confirm = step, let glance, goesOn(glance) else { return }
        follow(glance)
    }

    /// goesOn reports whether the agent connects this Mac for this user, or
    /// the Mac waits for staff.
    private func goesOn(_ glance: Glance) -> Bool {
        if glance.connected { return false }
        let connects = glance.connecting.map { $0.goesOn && ($0.acceptedBy == nil || glance.state == Glance.waiting) } ?? false
        return connects || glance.state == Glance.waiting
    }

    private mutating func follow(_ glance: Glance) {
        step = .following(service: glance.waitingFleet ?? glance.service ?? "")
        connecting = glance.connecting
        waitingForStaff = glance.state == Glance.waiting
        ignored = nil
    }

    /// startOver asks again, whatever went before.
    public mutating func startOver(glance: Glance?) {
        ask((glance?.waitingFleet ?? glance?.service).flatMap(fleetAddress), glance: glance)
    }

    private mutating func ask(_ service: String?, glance: Glance?) {
        connecting = nil
        waitingForStaff = false
        ignored = nil
        // A Mac that waits for a fleet's staff is not connected again: the
        // window follows the wait, or says that it waits for another fleet.
        if let glance, let at = glance.waitingFleet {
            if service == nil || service == fleetAddress(at) {
                follow(glance)
            } else {
                step = .failed("This Mac waits for approval at \(hostOf(at)). To connect it to another fleet, try again once staff there have answered.")
            }
            return
        }
        if let glance, let was = glance.enrolledElsewhere {
            step = .failed("This Mac is connected to \(hostOf(was)), and waits for \(hostOf(glance.service ?? "")) to answer. Try again once it has.")
            return
        }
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

    /// authorized takes how the administrator's command ended. After a
    /// cancel, glance tells whether a command that was approved already
    /// started an enrollment, which is then followed.
    public mutating func authorized(_ result: AdminResult, glance: Glance? = nil) {
        guard case .authorizing(let service) = step else { return }
        switch result {
        case .ran: step = .following(service: service)
        case .cancelled:
            step = .confirm(service: service)
            reopen(glance: glance)
        case .failed(let text): step = .failed(text)
        }
    }

    /// update follows the agent while it connects. It ends when the agent
    /// no longer connects: once the Mac is connected, the enrollment failed,
    /// staff's wait ended, or the agent started again and lost it.
    public mutating func update(_ glance: Glance) {
        guard case .following(let service) = step else { return }
        let waited = waitingForStaff || connecting?.acceptedBy != nil
        connecting = glance.connecting
        waitingForStaff = glance.state == Glance.waiting
        if glance.connected || glance.connecting?.done == true {
            step = .connected(service: glance.service ?? service)
        } else if let failed = glance.connecting?.failed {
            step = .failed(failed)
        } else if waitingForStaff {
            return
        } else if waited || glance.connecting?.acceptedBy != nil {
            step = .failed(glance.reason.isEmpty ? "Staff did not approve this Mac." : glance.reason)
        } else if glance.connecting == nil {
            step = .failed("Connecting stopped before this Mac was connected.")
        }
    }

    public mutating func cancel() {
        step = .idle
        connecting = nil
        waitingForStaff = false
        ignored = nil
    }
}

/// adminFailure makes the error text of a command that ran as root fit to
/// show. osascript writes it as "0:123: execution error: TEXT (1)".
public func adminFailure(_ text: String) -> String {
    var s = text.trimmingCharacters(in: .whitespacesAndNewlines)
    if let range = s.range(of: "execution error: ") { s = String(s[range.upperBound...]) }
    if s.hasSuffix(")"), let open = s.lastIndex(of: "("), s[s.index(after: open)..<s.index(before: s.endIndex)].allSatisfy({ $0 == "-" || $0.isNumber }) {
        s = String(s[..<open]).trimmingCharacters(in: .whitespaces)
    }
    if let line = s.split(separator: "\n").last { s = String(line) }
    if s.hasPrefix("htc-zygote: ") { s.removeFirst("htc-zygote: ".count) }
    return s.isEmpty ? "Connecting did not work." : sentence(s)
}
