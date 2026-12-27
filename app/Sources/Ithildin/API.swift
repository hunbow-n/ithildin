import Foundation

/// Localised string: Russian when the system prefers it, English otherwise.
func T(_ en: String, _ ru: String) -> String { Lang.ru ? ru : en }

/// Localised noun form for a count, without the number: plural(5, "server", "servers", "сервер", "сервера", "серверов").
func plural(_ n: Int, _ enOne: String, _ enMany: String, _ ruOne: String, _ ruFew: String, _ ruMany: String) -> String {
    Lang.ru ? ruForm(n, ruOne, ruFew, ruMany) : enForm(n, enOne, enMany)
}

enum Lang {
    static let ru: Bool = (Locale.preferredLanguages.first ?? "en").hasPrefix("ru")
}

enum Paths {
    static let defaultSupport = FileManager.default.homeDirectoryForCurrentUser
        .appendingPathComponent("Library/Application Support/Ithildin")
    static let support: URL = {
        if let h = ProcessInfo.processInfo.environment["ITHIL_HOME"], !h.isEmpty { return URL(fileURLWithPath: h) }
        return defaultSupport
    }()
    /// launchd serves only the default vault; a separate ITHIL_HOME (snapshots) runs its own daemon.
    static var ownsLaunchd: Bool { support.standardizedFileURL.path == defaultSupport.standardizedFileURL.path }
    static var adminToken: URL { support.appendingPathComponent("admin.token") }
    static var daemonInfo: URL { support.appendingPathComponent("daemon.json") }
    static var installedCLI: URL { support.appendingPathComponent("bin/ithil") }
    /// The CLI bundled in the app, used to install the daemon.
    static var bundledCLI: URL? { Bundle.main.url(forResource: "ithil", withExtension: nil) }
}

// MARK: - Models

struct TunlockStatus: Codable, Equatable {
    var installed: Bool
    var mode: String?
    var phase: String?
    var egressOk: Bool?
    var egressIp: String?
    var egressCountry: String?
    var stale: Bool?
    var error: String?

    var verified: Bool { mode == "protected" && phase == "open" && egressOk == true && stale != true }
}

struct MaskSettings: Codable, Equatable {
    var enabled: Bool
    var types: [String]?
    var demaskSecrets: Bool
}

struct Box: Codable, Equatable {
    var version: String
    var build: String?
    var listen: String
    var tunlock: TunlockStatus
    var tunlockGate: String
    var gateError: String
    var mask: MaskSettings
    var maskEntries: Int
    var secrets: Int
    var agents: Int
    var pending: Int
    var vault: String
    var chats: ChatStatus?
    var audit: AuditStatus?
}

struct AuditStatus: Codable, Equatable {
    var lastError: String?
    var writeErrors: Int?
    var rotateErrors: Int?
}

struct ChatStatus: Codable, Equatable {
    var enabled: Bool
    var threads: Int?
    var projects: Int?
    var bySource: [String: Int]?
}

struct ServerInfo: Codable, Identifiable, Hashable {
    var id: String { name }
    var name: String
    var kind: String
    var command: String?
    var args: [String]?
    var env: [String: String]?
    var url: String?
    var headers: [String: String]?
    var enabled: Bool?
    var draft: Bool?
    var approval: String?
    var writeTools: [String]?
    var readTools: [String]?
    var note: String?
    var state: String?
    var error: String?
    var tools: Int?
    var toolNames: [String]?

    var approvalSpec: ApprovalSpec {
        ApprovalSpec(
            kind: kind,
            enabled: enabled ?? true,
            draft: draft == true || state == "draft",
            approval: approval,
            writeTools: writeTools ?? [],
            readTools: readTools ?? []
        )
    }
}

struct StatusResponse: Codable, Equatable {
    var box: Box
    var servers: [ServerInfo]
}

struct SecretInfo: Codable, Identifiable, Hashable {
    var id: String { name }
    var name: String
    var note: String?
    var updated: Date?
    var usedBy: [String]?
    var fingerprint: String?
    var length: Int?
}

struct AgentInfo: Codable, Identifiable, Hashable {
    var id: String
    var name: String
    var scopes: [String]
    var projects: [String]?
    var chatSources: [String]?
    var parent: String?
    var created: Date?
    var expires: Date?

    var scopeSpec: AgentScopeSpec {
        AgentScopeSpec(
            id: id,
            name: name,
            scopes: scopes,
            parent: parent,
            projects: projects ?? [],
            chatSources: chatSources ?? []
        )
    }
}

struct NewAgent: Codable {
    var agent: AgentInfo
    var token: String
}

struct Pending: Codable, Identifiable, Hashable {
    var id: String
    var agent: String
    var server: String
    var tool: String
    var args: String
    var created: Date
    /// Set for an owner question (Claude's AskUserQuestion), masked; answered, never allowed.
    var questions: [PendingQuestion]?
}

struct PendingQuestion: Codable, Hashable {
    var question: String
    var header: String?
    var multiSelect: Bool?
    var options: [PendingOption]
}

struct PendingOption: Codable, Hashable {
    var label: String
    var description: String?
}

/// One answer to a PendingQuestion: option indexes (the labels the app sees are masked) and the owner's own text.
struct QuestionReply: Codable {
    var options: [Int]
    var text: String
}

/// A running agent session from /api/sessions.
struct LiveSession: Codable, Identifiable, Hashable {
    // One Claude session can be open in two processes.
    var id: String { "\(source)-\(sid)-\(pid ?? 0)" }
    var source: String
    var sid: String
    var profile: String?
    var pid: Int?
    var host: String?
    var project: String?
    var title: String?
    var thread: Int64?
    var state: String
    var activity: String?
    var tool: String?
    var approval: String?
    var last: Date
    // Claude rewrites its transcript while idle, so last is no sign of activity.
    var stateSince: Date?
    var idleSince: Date { stateSince ?? last }

    enum CodingKeys: String, CodingKey {
        case source, sid = "id", profile, pid, host, project, title, thread, state, activity, tool, approval, last, stateSince
    }
}

struct Event: Codable, Identifiable, Hashable {
    var id: String { "\(time.timeIntervalSince1970)-\(kind)-\(tool ?? "")-\(server ?? "")" }
    var time: Date
    var kind: String
    var agent: String?
    var server: String?
    var tool: String?
    var outcome: String
    var error: String?
    var ms: Double
    var masked: [String: Int]?
    var model: String?
    /// Approval request id on approval events.
    var approval: String?
}

struct Settings: Codable, Equatable {
    var listen: String
    var upstream: String
    var mask: MaskSettings
    var tunlockGate: String
    var integrations: [String: Bool]?
    var fallback: String?
}

struct TelegramSettings: Codable, Equatable {
    var chatId: Int64
    var ownerId: Int64
    var approvals: Bool

    var enabled: Bool { chatId != 0 && ownerId > 0 }
}

struct TelegramBotInfo: Codable, Equatable {
    var id: Int64
    var username: String?
    var firstName: String?
}

struct TelegramDetectedChat: Codable, Equatable, Identifiable {
    var id: String { "\(chatId):\(ownerId)" }
    var chatId: Int64
    var chatType: String
    var chatTitle: String?
    var ownerId: Int64
    var from: String?
    var fromUsername: String?
    var text: String?
    var date: String?
}

struct TelegramDetectResponse: Codable, Equatable {
    var bot: TelegramBotInfo
    var candidates: [TelegramDetectedChat]
}

struct IntegrationInfo: Codable, Identifiable, Hashable {
    var id: String { name }
    var name: String
    var title: String
    var installed: Bool
    var enabled: Bool
    var mcp: Bool
    var masking: Bool
    var canMask: Bool
    var maskingNote: String?
    var archive: Bool
    var error: String?
}

struct MaskResult: Codable {
    var masked: String
    var found: [String: Int]?
    var ms: Double
    var restored: String
}

// MARK: - Client

struct APIError: LocalizedError {
    var message: String
    var errorDescription: String? { message }
}

final class API {
    static let shared = API()

    private let session: URLSession = {
        let c = URLSessionConfiguration.ephemeral
        c.timeoutIntervalForRequest = 40
        c.connectionProxyDictionary = [:] // the daemon is local: never via a proxy
        return URLSession(configuration: c)
    }()

    // Its own pool: an open stream must not hold a connection the other calls wait for.
    private let streams: URLSession = {
        let c = URLSessionConfiguration.ephemeral
        c.connectionProxyDictionary = [:]
        return URLSession(configuration: c)
    }()

    private let decoder: JSONDecoder = {
        let d = JSONDecoder()
        d.keyDecodingStrategy = .convertFromSnakeCase
        let frac = ISO8601DateFormatter()
        frac.formatOptions = [.withInternetDateTime, .withFractionalSeconds]
        let plain = ISO8601DateFormatter()
        d.dateDecodingStrategy = .custom { dec in
            let s = try dec.singleValueContainer().decode(String.self)
            if let x = frac.date(from: s) ?? plain.date(from: s) { return x }
            return Date(timeIntervalSince1970: 0)
        }
        return d
    }()

    private let encoder: JSONEncoder = {
        let e = JSONEncoder()
        e.keyEncodingStrategy = .convertToSnakeCase
        return e
    }()

    var base: String {
        if let data = try? Data(contentsOf: Paths.daemonInfo),
           let obj = try? JSONSerialization.jsonObject(with: data) as? [String: Any],
           let listen = obj["listen"] as? String { return "http://" + listen }
        return "http://127.0.0.1:47390"
    }

    var mcpURL: String { base + "/mcp" }

    private var token: String? {
        (try? String(contentsOf: Paths.adminToken, encoding: .utf8))?.trimmingCharacters(in: .whitespacesAndNewlines)
    }

    func healthy() async -> Bool {
        guard let url = URL(string: base + "/healthz") else { return false }
        var req = URLRequest(url: url)
        req.timeoutInterval = 2
        return ((try? await session.data(for: req))?.1 as? HTTPURLResponse)?.statusCode == 200
    }

    func call<T: Decodable>(_ method: String, _ path: String, body: Encodable? = nil, timeout: TimeInterval = 15) async throws -> T {
        let data = try await raw(method, path, body: body, timeout: timeout)
        return try decoder.decode(T.self, from: data)
    }

    /// One URL path segment: a name like "aiant/momentbook" must not turn
    /// into two segments, or the daemon reads its second half as an action.
    static func segment(_ value: String) -> String {
        var allowed = CharacterSet.urlPathAllowed
        allowed.remove(charactersIn: "/")
        return value.addingPercentEncoding(withAllowedCharacters: allowed) ?? value
    }

    func send(_ method: String, _ path: String, body: Encodable? = nil) async throws {
        _ = try await raw(method, path, body: body, timeout: 30)
    }

    enum StreamEnd { case ended, unsupported, off, failed }

    /// Reads the daemon's session stream until it ends; each list goes to onList.
    func streamSessions(_ onList: @escaping @MainActor ([LiveSession]) -> Void) async -> StreamEnd {
        guard let token, let url = URL(string: base + "/api/events") else { return .failed }
        var req = URLRequest(url: url)
        req.timeoutInterval = 60 // idle limit: the daemon pings every 25 s
        req.setValue("Bearer " + token, forHTTPHeaderField: "Authorization")
        req.setValue("text/event-stream", forHTTPHeaderField: "Accept")
        do {
            let (bytes, resp) = try await streams.bytes(for: req)
            switch (resp as? HTTPURLResponse)?.statusCode ?? 0 {
            case 200: break
            case 404, 405: return .unsupported // a daemon older than the stream
            case 503: return .off
            default: return .failed
            }
            // lines skips blank lines, so each data line is taken as a whole event: the daemon sends one per event.
            var event = ""
            for try await line in bytes.lines {
                if line.hasPrefix("event: ") {
                    event = String(line.dropFirst(7))
                } else if line.hasPrefix("data: ") {
                    if event == "sessions", let list = try? decoder.decode([LiveSession].self, from: Data(line.dropFirst(6).utf8)) {
                        await onList(list)
                    }
                    event = ""
                }
            }
            return .ended
        } catch {
            return .failed
        }
    }

    private func raw(_ method: String, _ path: String, body: Encodable?, timeout: TimeInterval) async throws -> Data {
        guard let token else { throw APIError(message: T("The daemon has not started yet.", "Служба ещё не запускалась.")) }
        guard let url = URL(string: base + path) else { throw APIError(message: "bad url") }
        var req = URLRequest(url: url)
        req.httpMethod = method
        req.timeoutInterval = timeout
        req.setValue("Bearer " + token, forHTTPHeaderField: "Authorization")
        if let body {
            req.setValue("application/json", forHTTPHeaderField: "Content-Type")
            req.httpBody = try encoder.encode(AnyEncodable(body))
        }
        let (data, resp) = try await session.data(for: req)
        let code = (resp as? HTTPURLResponse)?.statusCode ?? 0
        if code >= 300 {
            if let obj = try? JSONSerialization.jsonObject(with: data) as? [String: Any], let e = obj["error"] as? String {
                throw APIError(message: e)
            }
            throw APIError(message: "HTTP \(code)")
        }
        return data
    }
}

private struct AnyEncodable: Encodable {
    let value: Encodable
    init(_ v: Encodable) { value = v }
    func encode(to encoder: Encoder) throws { try value.encode(to: encoder) }
}

/// Runs the CLI (installed copy first, then the bundled one).
enum CLI {
    static var path: String? {
        let candidates: [String?] = [Paths.installedCLI.path, Paths.bundledCLI?.path, "/opt/homebrew/bin/ithil", "/usr/local/bin/ithil"]
        for p in candidates.compactMap({ $0 }) where FileManager.default.isExecutableFile(atPath: p) { return p }
        return nil
    }

    /// Runs `ithil args...` and returns combined output.
    static func run(_ args: [String], using exe: String? = nil) async -> (ok: Bool, output: String) {
        guard let exe = exe ?? path else { return (false, T("ithil CLI not found", "CLI ithil не найден")) }
        return await withCheckedContinuation { cont in
            let p = Process()
            p.executableURL = URL(fileURLWithPath: exe)
            p.arguments = args
            var env = ProcessInfo.processInfo.environment
            // Agent CLIs (claude, codex, qwen) live in user PATH locations.
            let home = FileManager.default.homeDirectoryForCurrentUser.path
            var extra = ["/opt/homebrew/bin", "/usr/local/bin", home + "/.local/bin"]
            if let nvm = try? FileManager.default.contentsOfDirectory(atPath: home + "/.nvm/versions/node") {
                extra += nvm.sorted().reversed().map { home + "/.nvm/versions/node/\($0)/bin" }
            }
            env["PATH"] = (extra + [env["PATH"] ?? "/usr/bin:/bin"]).joined(separator: ":")
            p.environment = env
            let pipe = Pipe()
            p.standardOutput = pipe
            p.standardError = pipe
            p.terminationHandler = { proc in
                let out = String(data: pipe.fileHandleForReading.readDataToEndOfFile(), encoding: .utf8) ?? ""
                cont.resume(returning: (proc.terminationStatus == 0, out.trimmingCharacters(in: .whitespacesAndNewlines)))
            }
            do { try p.run() } catch { cont.resume(returning: (false, error.localizedDescription)) }
        }
    }
}
