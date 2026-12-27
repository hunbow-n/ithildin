import AppKit
import Foundation
import UserNotifications

@MainActor
final class Store: ObservableObject {
    static let shared = Store()

    @Published var online = false
    @Published var status: StatusResponse?
    @Published var secrets: [SecretInfo] = []
    @Published var agents: [AgentInfo] = []
    @Published var pending: [Pending] = []
    /// False until the daemon first returns the queue, so a request opened at launch is not reported as gone.
    @Published var pendingLoaded = false
    @Published var activity: [Event] = []
    @Published var sessions: [LiveSession] = []
    @Published var settings: Settings?
    @Published var telegram: TelegramSettings?
    @Published var integrations: [IntegrationInfo] = []
    @Published var lastError: String?
    @Published var busy = false

    private var started = false
    private var notified = Set<String>()
    private var sessionsTask: Task<Void, Never>?

    var servers: [ServerInfo] { (status?.servers ?? []).sorted { a, b in
        (a.draft == true ? 0 : 1, a.name) < (b.draft == true ? 0 : 1, b.name)
    } }
    var drafts: [ServerInfo] { servers.filter { $0.draft == true || $0.state == "draft" } }
    var readyServers: Int { servers.filter { $0.state == "ready" }.count }
    var toolCount: Int { servers.filter { $0.state == "ready" }.reduce(0) { $0 + ($1.tools ?? 0) } }

    enum Health { case offline, ok, blocked, attention }
    var health: Health {
        guard online, let box = status?.box else { return .offline }
        if !box.gateError.isEmpty { return box.tunlockGate == "block" ? .blocked : .attention }
        if !pending.isEmpty || !drafts.isEmpty { return .attention }
        return .ok
    }

    func start() {
        guard !started else { return }
        started = true
        Task { await ensureDaemon() }
        Task { await pollLoop() }
        Task { await approvalsLoop() }
    }

    /// Starts the daemon through launchd if it is not answering.
    func ensureDaemon() async {
        guard Paths.ownsLaunchd else { return }
        if await API.shared.healthy() {
            // After an update the old daemon keeps running: replace it with the bundled one.
            // The build ID tells apart builds of the same version.
            let info = Bundle.main.infoDictionary
            let version = info?["CFBundleShortVersionString"] as? String
            let build = info?["IthilBuild"] as? String
            guard let version, let cli = Paths.bundledCLI?.path,
                  let st: StatusResponse = try? await API.shared.call("GET", "/api/status"),
                  st.box.version != version || st.box.build != build else { return }
            _ = await CLI.run(["install"], using: cli)
            for _ in 0..<20 {
                try? await Task.sleep(nanoseconds: 300_000_000)
                if await API.shared.healthy() { break }
            }
            await refresh()
            return
        }
        guard let cli = Paths.bundledCLI?.path ?? CLI.path else { return }
        _ = await CLI.run(["install"], using: cli)
        for _ in 0..<20 {
            if await API.shared.healthy() { break }
            try? await Task.sleep(nanoseconds: 300_000_000)
        }
        await refresh()
    }

    private func pollLoop() async {
        while true {
            await refresh()
            try? await Task.sleep(nanoseconds: 3_000_000_000)
        }
    }

    private func approvalsLoop() async {
        while true {
            if online, let list: [Pending] = try? await API.shared.call("GET", "/api/approvals/wait", timeout: 35) {
                apply(pending: list)
            } else {
                try? await Task.sleep(nanoseconds: 2_000_000_000)
            }
        }
    }

    private func apply(pending list: [Pending]) {
        assign(\.pending, list)
        assign(\.pendingLoaded, true)
        for p in list where !notified.contains(p.id) {
            notified.insert(p.id)
            if let q = p.questions?.first {
                Notifier.post(title: T("\(p.agent) asks a question", "\(p.agent) задаёт вопрос"),
                              body: String(q.question.prefix(180)), id: p.id)
            } else {
                Notifier.post(title: T("\(p.agent) wants to run \(p.server).\(p.tool)", "\(p.agent) хочет выполнить \(p.server).\(p.tool)"),
                              body: String(p.args.prefix(180)), id: p.id)
            }
        }
    }

    func refresh() async {
        async let stReq: StatusResponse = API.shared.call("GET", "/api/status")
        async let srv: [ServerInfo] = API.shared.call("GET", "/api/servers")
        async let s: [SecretInfo] = API.shared.call("GET", "/api/secrets")
        async let a: [AgentInfo] = API.shared.call("GET", "/api/agents")
        async let p: [Pending] = API.shared.call("GET", "/api/approvals")
        async let e: [Event] = API.shared.call("GET", "/api/activity?n=200")
        async let set: Settings = API.shared.call("GET", "/api/settings")
        async let tg: TelegramSettings = API.shared.call("GET", "/api/telegram")
        async let ints: [IntegrationInfo] = API.shared.call("GET", "/api/integrations")
        guard var st = try? await stReq else {
            assign(\.online, false)
            return
        }
        // /api/status lists servers without their settings; showing that list makes the cards flicker.
        st.servers = (try? await srv) ?? status?.servers ?? st.servers
        assign(\.status, st)
        assign(\.online, true)
        assign(\.secrets, (try? await s) ?? secrets)
        assign(\.agents, (try? await a) ?? agents)
        if let list = try? await p { apply(pending: list) }
        assign(\.activity, (try? await e) ?? activity)
        assign(\.settings, (try? await set) ?? settings)
        assign(\.telegram, (try? await tg) ?? telegram)
        assign(\.integrations, (try? await ints) ?? integrations)
    }

    /// Follows running sessions while the overview shows them; with it closed the daemon does not poll them.
    func watchSessions(_ on: Bool) {
        if on, sessionsTask == nil {
            sessionsTask = Task { await sessionsLoop() }
        } else if !on {
            sessionsTask?.cancel()
            sessionsTask = nil
        }
    }

    /// The daemon's stream sends the list on connect and on each change, so a reconnect replaces a stale list.
    /// A daemon without the stream is polled instead, never both.
    private func sessionsLoop() async {
        var pause: UInt64 = 1
        while !Task.isCancelled {
            let end = await API.shared.streamSessions { [weak self] list in self?.assign(\.sessions, list) }
            if Task.isCancelled { return }
            switch end {
            case .ended: pause = 1
            case .unsupported:
                let list: [LiveSession]? = try? await API.shared.call("GET", "/api/sessions")
                assign(\.sessions, list ?? [])
                pause = 3
            case .off, .failed:
                // The archive is off or the daemon is gone: its old sessions are unknown now.
                assign(\.sessions, [])
                pause = min(pause * 2, 5)
            }
            try? await Task.sleep(nanoseconds: pause * 1_000_000_000)
        }
    }

    /// Publishes only changes: every write to a @Published property redraws the window.
    private func assign<T: Equatable>(_ key: ReferenceWritableKeyPath<Store, T>, _ value: T) {
        if self[keyPath: key] != value { self[keyPath: key] = value }
    }

    /// Runs an action and refreshes; errors go to `lastError`.
    func act(_ fn: @escaping () async throws -> Void) {
        Task {
            busy = true
            defer { busy = false }
            do {
                try await fn()
                lastError = nil
            } catch {
                lastError = error.localizedDescription
            }
            await refresh()
        }
    }

    func setIntegration(_ name: String, _ on: Bool) {
        if let i = integrations.firstIndex(where: { $0.name == name }) { integrations[i].enabled = on }
        act { try await API.shared.send("POST", "/api/integrations/\(name)", body: ["enabled": on]) }
    }

    func setAgentScopes(_ id: String, _ scopes: [String]) {
        if let i = agents.firstIndex(where: { $0.id == id }) { agents[i].scopes = scopes }
        act { try await API.shared.send("PUT", "/api/agents/\(API.segment(id))/scopes", body: ["scopes": scopes]) }
    }

    func updateAgentProjects(_ id: String, _ projects: [String]) async throws -> AgentInfo {
        let updated: AgentInfo = try await API.shared.call(
            "PUT",
            "/api/agents/\(API.segment(id))/projects",
            body: ["projects": projects]
        )
        if let i = agents.firstIndex(where: { $0.id == updated.id }) {
            agents[i] = updated
        }
        await refresh()
        return updated
    }

    func updateAgentChatSources(_ id: String, _ chatSources: [String]) async throws -> AgentInfo {
        let updated: AgentInfo = try await API.shared.call(
            "PUT",
            "/api/agents/\(API.segment(id))/chat-sources",
            body: ["chat_sources": chatSources]
        )
        if let i = agents.firstIndex(where: { $0.id == updated.id }) {
            agents[i] = updated
        }
        await refresh()
        return updated
    }

    func decide(_ id: String, allow: Bool) {
        act { try await API.shared.send("POST", "/api/approvals/\(id)", body: ["allow": allow]) }
        resolved(id)
    }

    /// Answers an owner question, one reply per question in order.
    func answer(_ id: String, _ replies: [QuestionReply]) {
        act { try await API.shared.send("POST", "/api/approvals/\(id)/answer", body: ["answers": replies]) }
        resolved(id)
    }

    private func resolved(_ id: String) {
        pending.removeAll { $0.id == id }
        // Otherwise the window would report the request just decided here as gone.
        if MainSelection.shared.approval == id { MainSelection.shared.approval = nil }
    }
}

enum Notifier {
    static let approvalCategory = "approval"
    static let denyAction = "deny"
    static var available: Bool { Bundle.main.bundleIdentifier != nil }

    /// Registers the click handler and the Deny action. Permission is asked with the first approval request, not here.
    static func setUp() {
        guard available else { return }
        let center = UNUserNotificationCenter.current()
        center.delegate = NotificationHandler.shared
        // No Allow action: approving must happen in the app, where the call's arguments are visible.
        let deny = UNNotificationAction(identifier: denyAction, title: T("Deny", "Отклонить"), options: [.destructive])
        center.setNotificationCategories([UNNotificationCategory(identifier: approvalCategory, actions: [deny], intentIdentifiers: [])])
    }

    static func post(title: String, body: String, id: String) {
        guard available else { return }
        let c = UNMutableNotificationContent()
        c.title = title
        c.body = body
        c.sound = .default
        c.categoryIdentifier = approvalCategory
        let center = UNUserNotificationCenter.current()
        // Shows the system prompt only the first time; later calls return the saved answer.
        center.requestAuthorization(options: [.alert, .sound]) { granted, error in
            guard granted else { return NSLog("Ithildin: notifications not allowed: \(String(describing: error))") }
            center.add(UNNotificationRequest(identifier: id, content: c, trigger: nil)) { error in
                if let error { NSLog("Ithildin: notification failed: \(error)") }
            }
        }
    }

    static func status() async -> UNAuthorizationStatus {
        guard available else { return .denied }
        return await UNUserNotificationCenter.current().notificationSettings().authorizationStatus
    }

    /// Returns why macOS refused, e.g. "Notifications are not allowed for this application" for an ad hoc signed build.
    static func requestPermission() async -> String? {
        guard available else { return nil }
        do {
            _ = try await UNUserNotificationCenter.current().requestAuthorization(options: [.alert, .sound])
            return nil
        } catch {
            NSLog("Ithildin: notification permission failed: \(error)")
            return error.localizedDescription
        }
    }

    /// macOS lets an app ask only once; after a refusal only System Settings can turn notifications on.
    static func openSystemSettings() {
        let id = Bundle.main.bundleIdentifier ?? ""
        if let url = URL(string: "x-apple.systempreferences:com.apple.Notifications-Settings.extension?id=\(id)") {
            NSWorkspace.shared.open(url)
        }
    }
}

/// Handles clicks on approval notifications; the notification ID is the approval ID.
final class NotificationHandler: NSObject, UNUserNotificationCenterDelegate {
    static let shared = NotificationHandler()

    // Without this macOS hides banners while the app is active, e.g. with the window open on another section.
    func userNotificationCenter(_ center: UNUserNotificationCenter, willPresent notification: UNNotification,
                                withCompletionHandler done: @escaping (UNNotificationPresentationOptions) -> Void) {
        done([.banner, .list, .sound])
    }

    func userNotificationCenter(_ center: UNUserNotificationCenter, didReceive response: UNNotificationResponse,
                                withCompletionHandler done: @escaping () -> Void) {
        let id = response.notification.request.identifier
        let action = response.actionIdentifier
        Task { @MainActor in
            switch action {
            case Notifier.denyAction: Store.shared.decide(id, allow: false)
            case UNNotificationDefaultActionIdentifier: Windows.showApproval(id)
            default: break
            }
            done()
        }
    }
}
