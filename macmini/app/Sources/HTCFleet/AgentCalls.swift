import Foundation
import FleetCore

/// AgentCalls asks the agent off the main thread, one request at a time and in
/// order, and answers on the main thread: a slow agent leaves the menu bar
/// free. It is used from the main thread only.
final class AgentCalls {
    private let client: AgentClient
    private let queue = DispatchQueue(label: "htc-fleet.agent")
    /// Who waits for the glance that was asked for last.
    private var waiting: [(Result<Glance, AgentError>) -> Void] = []

    init(client: AgentClient = AgentClient()) {
        self.client = client
    }

    /// glance asks how this Mac stands. Whoever asks while an answer is
    /// awaited gets that answer.
    func glance(_ then: @escaping (Result<Glance, AgentError>) -> Void) {
        dispatchPrecondition(condition: .onQueue(.main))
        waiting.append(then)
        guard waiting.count == 1 else { return }
        queue.async { [client] in
            let result = AgentCalls.result { try client.glance() }
            DispatchQueue.main.async {
                let waiting = self.waiting
                self.waiting = []
                for then in waiting { then(result) }
            }
        }
    }

    /// run sends a request, and then says how it went.
    func run(_ request: @escaping (AgentClient) throws -> Void, then: @escaping (Result<Void, AgentError>) -> Void = { _ in }) {
        dispatchPrecondition(condition: .onQueue(.main))
        queue.async { [client] in
            let result = AgentCalls.result { try request(client) }
            DispatchQueue.main.async { then(result) }
        }
    }

    private static func result<T>(_ f: () throws -> T) -> Result<T, AgentError> {
        do {
            return .success(try f())
        } catch let e as AgentError {
            return .failure(e)
        } catch {
            return .failure(.broken(error.localizedDescription))
        }
    }
}
