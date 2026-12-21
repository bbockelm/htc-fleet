import Foundation

/// How this Mac stands, as the agent tells the person at the screen.
public struct Glance: Decodable, Equatable {
    public var service: String?
    public var connected: Bool
    public var state: String
    public var reason: String
    public var note: String?
    public var machinePage: String?
    public var connecting: Connecting?

    public init(service: String? = nil, connected: Bool = false, state: String = Glance.notConnected, reason: String = "",
                note: String? = nil, machinePage: String? = nil, connecting: Connecting? = nil) {
        self.service = service
        self.connected = connected
        self.state = state
        self.reason = reason
        self.note = note
        self.machinePage = machinePage
        self.connecting = connecting
    }

    enum CodingKeys: String, CodingKey {
        case service, connected, state, reason, note, connecting
        case machinePage = "machine_page"
    }

    public static let lending = "lending"
    public static let paused = "paused"
    public static let notWorking = "not-working"
    public static let notConnected = "not-connected"
    public static let waiting = "waiting"

    /// The state in a word or two.
    public var title: String {
        switch state {
        case Glance.lending: return "Lending"
        case Glance.paused: return "Paused"
        case Glance.notWorking: return "Not working"
        case Glance.waiting: return "Waiting for approval"
        default: return "Not connected"
        }
    }

    public static func decode(_ data: Data) throws -> Glance {
        try JSONDecoder().decode(Glance.self, from: data)
    }
}

/// An enrollment that an administrator started for the person at the screen.
public struct Connecting: Decodable, Equatable {
    public var code: String?
    public var link: String?
    public var expires: String?
    public var acceptedBy: String?
    public var note: String?
    public var failed: String?
    public var done: Bool?

    public init(code: String? = nil, link: String? = nil, expires: String? = nil, acceptedBy: String? = nil,
                note: String? = nil, failed: String? = nil, done: Bool? = nil) {
        self.code = code
        self.link = link
        self.expires = expires
        self.acceptedBy = acceptedBy
        self.note = note
        self.failed = failed
        self.done = done
    }

    enum CodingKeys: String, CodingKey {
        case code, link, expires, note, failed, done
        case acceptedBy = "accepted_by"
    }

    /// When the code expires, if it does.
    public var expiry: Date? {
        guard let expires else { return nil }
        let f = ISO8601DateFormatter()
        f.formatOptions = [.withInternetDateTime, .withFractionalSeconds]
        if let d = f.date(from: expires) { return d }
        f.formatOptions = [.withInternetDateTime]
        return f.date(from: expires)
    }
}
