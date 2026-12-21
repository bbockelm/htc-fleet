import Darwin
import Foundation

/// Why the agent could not be asked.
public enum AgentError: Error, Equatable {
    /// Nothing listens: htc-zygote is not set up, or not running.
    case notRunning
    /// The agent answered with an error.
    case refused(Int, String)
    case broken(String)

    public var message: String {
        switch self {
        case .notRunning: return "The service that lends this Mac is not running."
        case .refused(_, let text): return text
        case .broken(let text): return text
        }
    }
}

/// AgentClient asks htc-zygote over its console socket, which answers the
/// user logged in at the screen: status, pause and resume.
public struct AgentClient {
    public static let socketPath = "/private/var/run/htc-zygote/console.sock"
    public var path: String
    public var timeout: TimeInterval

    public init(path: String = AgentClient.socketPath, timeout: TimeInterval = 5) {
        self.path = path
        self.timeout = timeout
    }

    public func glance() throws -> Glance {
        let (_, body) = try request("GET", "/status")
        do {
            return try Glance.decode(body)
        } catch {
            throw AgentError.broken("The service that lends this Mac answered in a way that cannot be read.")
        }
    }

    public func pause() throws { _ = try request("POST", "/pause") }
    public func resume() throws { _ = try request("POST", "/resume") }
    /// stopConnecting ends the enrollment that this user follows, if there is one.
    public func stopConnecting() throws { _ = try request("POST", "/stop-connecting") }

    /// request sends one HTTP/1.0 request, after which the agent closes the
    /// connection.
    func request(_ method: String, _ target: String) throws -> (Int, Data) {
        let fd = socket(AF_UNIX, SOCK_STREAM, 0)
        guard fd >= 0 else { throw AgentError.broken(String(cString: strerror(errno))) }
        defer { close(fd) }
        var on: Int32 = 1
        setsockopt(fd, SOL_SOCKET, SO_NOSIGPIPE, &on, socklen_t(MemoryLayout<Int32>.size))
        var tv = timeval(tv_sec: Int(timeout), tv_usec: 0)
        setsockopt(fd, SOL_SOCKET, SO_RCVTIMEO, &tv, socklen_t(MemoryLayout<timeval>.size))
        setsockopt(fd, SOL_SOCKET, SO_SNDTIMEO, &tv, socklen_t(MemoryLayout<timeval>.size))

        var addr = sockaddr_un()
        addr.sun_family = sa_family_t(AF_UNIX)
        let bytes = Array(path.utf8)
        guard bytes.count < MemoryLayout.size(ofValue: addr.sun_path) else { throw AgentError.broken("the socket's path is too long") }
        withUnsafeMutableBytes(of: &addr.sun_path) { raw in
            raw.copyBytes(from: bytes)
            raw[bytes.count] = 0
        }
        addr.sun_len = UInt8(MemoryLayout<sockaddr_un>.size)
        let connected = withUnsafePointer(to: &addr) {
            $0.withMemoryRebound(to: sockaddr.self, capacity: 1) { connect(fd, $0, socklen_t(MemoryLayout<sockaddr_un>.size)) }
        }
        guard connected == 0 else {
            if errno == ENOENT || errno == ECONNREFUSED { throw AgentError.notRunning }
            throw AgentError.broken(String(cString: strerror(errno)))
        }

        let text = Array("\(method) \(target) HTTP/1.0\r\nHost: agent\r\nContent-Length: 0\r\n\r\n".utf8)
        var sent = 0
        while sent < text.count {
            let n = text[sent...].withUnsafeBytes { write(fd, $0.baseAddress, $0.count) }
            guard n > 0 else { throw AgentError.broken(String(cString: strerror(errno))) }
            sent += n
        }
        var answer = Data()
        var buffer = [UInt8](repeating: 0, count: 16384)
        while true {
            let n = read(fd, &buffer, buffer.count)
            if n == 0 { break }
            guard n > 0 else { throw AgentError.broken(String(cString: strerror(errno))) }
            answer.append(contentsOf: buffer[0..<n])
            guard answer.count < 1 << 20 else { throw AgentError.broken("the answer is too long") }
        }
        guard let (status, body) = parseResponse(answer) else { throw AgentError.broken("the answer cannot be read") }
        guard (200..<300).contains(status) else {
            let text = String(decoding: body, as: UTF8.self).trimmingCharacters(in: .whitespacesAndNewlines)
            throw AgentError.refused(status, sentence(text))
        }
        return (status, body)
    }
}

/// parseResponse splits an HTTP/1.x response into its status and its body.
public func parseResponse(_ data: Data) -> (Int, Data)? {
    let separator = Data("\r\n\r\n".utf8)
    guard let end = data.range(of: separator) else { return nil }
    let head = String(decoding: data[data.startIndex..<end.lowerBound], as: UTF8.self)
    let statusLine = head.split(separator: "\r\n", maxSplits: 1).first.map(String.init) ?? ""
    let words = statusLine.split(separator: " ", maxSplits: 2)
    guard words.count >= 2, words[0].hasPrefix("HTTP/1."), let status = Int(words[1]) else { return nil }
    return (status, Data(data[end.upperBound...]))
}

/// sentence makes text from the agent a sentence.
func sentence(_ text: String) -> String {
    guard let first = text.first else { return text }
    let s = first.uppercased() + text.dropFirst()
    return s.hasSuffix(".") ? s : s + "."
}
