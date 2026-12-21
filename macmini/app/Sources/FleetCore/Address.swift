import Foundation

/// The characters that a fleet's address may have: enough for a host, a port
/// and a path, and nothing that needs quoting.
private let addressCharacters = Set("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-._~:/[]")

/// fleetAddress checks the address of a fleet, as htc-zygote connect does,
/// and returns it without a final slash, or nil. It must be https, with a
/// host, and without a user, a query or a fragment.
public func fleetAddress(_ text: String) -> String? {
    guard text.hasPrefix("https://"), text.allSatisfy({ addressCharacters.contains($0) }),
          let parts = URLComponents(string: text), parts.scheme == "https",
          let host = parts.host, !host.isEmpty,
          parts.user == nil, parts.password == nil, parts.query == nil, parts.fragment == nil
    else { return nil }
    var address = text
    while address.hasSuffix("/") { address.removeLast() }
    return address
}

/// The host of an address, to name a fleet in a few words.
public func hostOf(_ address: String) -> String {
    URLComponents(string: address)?.host ?? address
}

/// Why a link to connect this Mac cannot be used.
public enum LinkError: Error, Equatable {
    case notAConnectLink
    case badAddress(String)

    public var message: String {
        switch self {
        case .notAConnectLink: return "This link does not connect a Mac to a fleet."
        case .badAddress(let s): return "This link names an address that cannot be used: \(s)"
        }
    }
}

/// connectLink reads htc-fleet://connect?service=https://fleet.example.org,
/// the link of a fleet's Add a machine page, and returns the fleet's address.
/// It only reads the link: the person still has to confirm.
public func connectLink(_ url: URL) -> Result<String, LinkError> {
    guard let parts = URLComponents(url: url, resolvingAgainstBaseURL: false),
          parts.scheme?.lowercased() == "htc-fleet", parts.host?.lowercased() == "connect",
          parts.path.isEmpty || parts.path == "/", parts.fragment == nil, parts.user == nil,
          let items = parts.queryItems, items.count == 1, items[0].name == "service",
          let service = items[0].value
    else { return .failure(.notAConnectLink) }
    guard let address = fleetAddress(service) else { return .failure(.badAddress(service)) }
    return .success(address)
}

/// The link of the Add a machine page for a fleet, as the page makes it.
public func connectLinkFor(_ address: String) -> URL? {
    var parts = URLComponents()
    parts.scheme = "htc-fleet"
    parts.host = "connect"
    parts.queryItems = [URLQueryItem(name: "service", value: address)]
    return parts.url
}

/// A page that may be opened in the browser: https, and nothing else.
public func browsable(_ text: String?) -> URL? {
    guard let text, text.hasPrefix("https://"), let url = URL(string: text), url.host != nil else { return nil }
    return url
}
