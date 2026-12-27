import AppKit
import CryptoKit
import SwiftUI
import UserNotifications

enum Section: String, CaseIterable, Identifiable {
    case overview, chats, approvals, servers, secrets, agents, activity, masking, settings
    var id: String { rawValue }

    var title: String {
        switch self {
        case .overview: return T("Overview", "Обзор")
        case .chats: return T("Chats", "Чаты")
        case .approvals: return T("Approvals", "Подтверждения")
        case .servers: return T("MCP servers", "MCP-серверы")
        case .secrets: return T("Keys", "Ключи")
        case .agents: return T("Agents", "Агенты")
        case .activity: return T("Activity", "Журнал")
        case .masking: return T("Masking", "Маскирование")
        case .settings: return T("Settings", "Настройки")
        }
    }

    var symbol: String {
        switch self {
        case .overview: return "moon.stars"
        case .chats: return "bubble.left.and.bubble.right"
        case .approvals: return "hand.raised"
        case .servers: return "point.3.connected.trianglepath.dotted"
        case .secrets: return "key"
        case .agents: return "person.crop.circle.badge.checkmark"
        case .activity: return "list.bullet.rectangle"
        case .masking: return "eye.slash"
        case .settings: return "gearshape"
        }
    }
}

struct MainWindow: View {
    @EnvironmentObject var store: Store
    @ObservedObject var selection = MainSelection.shared

    var body: some View {
        NavigationSplitView {
            List(Section.allCases, selection: Binding(get: { selection.section }, set: { if let s = $0 { selection.section = s } })) { s in
                HStack {
                    Label(s.title, systemImage: s.symbol)
                    Spacer()
                    if s == .approvals, !store.pending.isEmpty {
                        Text("\(store.pending.count)").font(.caption.bold()).padding(.horizontal, 6).padding(.vertical, 1)
                            .background(Capsule().fill(Color.orange)).foregroundStyle(.white)
                    }
                    if s == .servers, !store.drafts.isEmpty {
                        Text("\(store.drafts.count)").font(.caption.bold()).padding(.horizontal, 6).padding(.vertical, 1)
                            .background(Capsule().fill(Color.orange.opacity(0.8))).foregroundStyle(.white)
                    }
                }
                .tag(s)
            }
            .navigationSplitViewColumnWidth(min: 180, ideal: 200)
        } detail: {
            if selection.section == .chats {
                ChatsView().environmentObject(store)
                    .navigationTitle(selection.section.title)
            } else {
            ScrollViewReader { scroller in
            ScrollView {
                VStack(alignment: .leading, spacing: 16) {
                    if !store.online {
                        Card {
                            Label(T("The Ithildin service is not running.", "Служба Ithildin не запущена."), systemImage: "moon.zzz")
                            if Paths.ownsLaunchd {
                                Button(T("Start service", "Запустить службу")) { Task { await store.ensureDaemon() } }
                            } else {
                                SeparateHomeHint()
                            }
                        }
                    }
                    if let err = store.lastError {
                        Card {
                            Label(err, systemImage: "exclamationmark.triangle").foregroundStyle(.red)
                        }
                    }
                    detail
                }
                .padding(20)
                .frame(maxWidth: .infinity, alignment: .leading)
            }
            .navigationTitle(selection.section.title)
            .onAppear { scrollToApproval(scroller) }
            .onChange(of: selection.approval) { _ in scrollToApproval(scroller) }
            }
            }
        }
        .onDisappear { NSApp.setActivationPolicy(.accessory) }
    }

    private func scrollToApproval(_ scroller: ScrollViewProxy) {
        guard selection.section == .approvals, let id = selection.approval else { return }
        withAnimation { scroller.scrollTo(id, anchor: .top) }
    }

    @ViewBuilder private var detail: some View {
        switch selection.section {
        case .overview: OverviewView()
            .onAppear { Store.shared.watchSessions(true) }
            .onDisappear { Store.shared.watchSessions(false) }
        case .chats: EmptyView()
        case .approvals: ApprovalsView()
        case .servers: ServersView()
        case .secrets: SecretsView()
        case .agents: AgentsView()
        case .activity: ActivityView()
        case .masking: MaskingView()
        case .settings: SettingsView()
        }
    }
}

// MARK: - Overview

struct OverviewView: View {
    @EnvironmentObject var store: Store
    @ObservedObject var selection = MainSelection.shared
    @State private var showStale = false

    @ViewBuilder private func sessionGroup(_ title: String, _ ss: [LiveSession], _ now: Date) -> some View {
        if !ss.isEmpty {
            Text(title).font(.caption.bold()).foregroundStyle(.secondary)
            ForEach(ss) { SessionRow(s: $0, now: now) }
        }
    }

    var body: some View {
        let box = store.status?.box
        Card {
            HStack(spacing: 16) {
                Metric(value: "\(store.readyServers)/\(store.servers.count)", label: plural(store.servers.count, "server connected", "servers connected",
                                                                                     "сервер подключён", "сервера подключены", "серверов подключено"))
                Metric(value: "\(store.toolCount)", label: plural(store.toolCount, "tool for agents", "tools for agents", "инструмент для агентов", "инструмента для агентов", "инструментов для агентов"))
                Metric(value: "\(store.secrets.count)", label: plural(store.secrets.count, "key in the vault", "keys in the vault", "ключ в хранилище", "ключа в хранилище", "ключей в хранилище"))
                Metric(value: "\(store.agents.count)", label: plural(store.agents.count, "agent", "agents", "агент", "агента", "агентов"))
            }
        }
        if !store.sessions.isEmpty {
            // Sessions may not change for hours: tick so idle times and groups move on.
            TimelineView(.periodic(from: .now, by: 60)) { tl in
                Card(title: T("Now", "Сейчас")) {
                    let now = tl.date
                    let asks = store.sessions.filter { $0.state == "waiting" || $0.approval != nil }
                    let paused = store.sessions.filter { $0.state == "paused" && $0.approval == nil }
                        .sorted { $0.idleSince > $1.idleSince }
                    let working = store.sessions.filter { $0.state != "waiting" && $0.state != "paused" && $0.approval == nil }
                    let idle = paused.filter { now.timeIntervalSince($0.idleSince) < staleIdle }
                    let stale = paused.filter { now.timeIntervalSince($0.idleSince) >= staleIdle }
                    // Typed steps: as one expression it times out the CI type checker.
                    let counts: [(Int, String)] = [(working.count, T("working", "работают")),
                                                   (asks.count, T("waiting for you", "ждут вас")),
                                                   (paused.count, T("idle", "простаивают"))]
                    let parts: [String] = counts.filter { $0.0 > 0 }.map { "\($0.1): \($0.0)" }
                    let open: String = T("Open: \(store.sessions.count)", "Открыто: \(store.sessions.count)")
                    Text(([open] + parts).joined(separator: " · "))
                        .font(.callout).foregroundStyle(.secondary)
                    sessionGroup(T("Waiting for you", "Ждут вас"), asks, now)
                    sessionGroup(T("Working", "Работают"), working, now)
                    sessionGroup(T("Waiting for a task", "Ждут задачи"), idle, now)
                    if !stale.isEmpty {
                        DisclosureGroup(isExpanded: $showStale) {
                            Text(T("The session is open in a terminal or in the agent's app. Close it there if you no longer need it.",
                                   "Сессия открыта в терминале или приложении агента. Закройте её там, если она больше не нужна."))
                                .font(.caption).foregroundStyle(.secondary)
                            ForEach(stale) { SessionRow(s: $0, now: now) }
                        } label: {
                            Text(T("Idle for a long time (\(stale.count))", "Давно простаивают (\(stale.count))"))
                                .font(.caption.bold()).foregroundStyle(.secondary)
                        }
                    }
                }
            }
        }
        Card(title: T("Chat archive", "Архив чатов")) {
            ChatImportButton()
        }
        Card(title: T("Protection", "Защита")) {
            TunlockBadge(box: box)
            if let m = box?.mask {
                Label(m.enabled
                      ? T("Personal data and secrets are masked before they reach the model", "ПД и секреты маскируются до отправки в модель")
                      : T("Masking is off: model requests go out as they are", "Маскирование выключено: запросы уходят как есть"),
                      systemImage: m.enabled ? "eye.slash" : "eye")
                    .foregroundStyle(m.enabled ? Color.primary : Color.orange)
                Text(T("\(box?.maskEntries ?? 0) values replaced by placeholders so far", "Значений заменено метками: \(box?.maskEntries ?? 0)"))
                    .font(.caption).foregroundStyle(.secondary)
            }
            let ap = approvalOverviewSummary(store.servers.map(\.approvalSpec), ru: Lang.ru)
            Label(ap.text, systemImage: ap.warns ? "hand.raised.slash" : "hand.raised")
                .foregroundStyle(ap.warns ? Color.orange : Color.primary)
            if let detail = ap.detail {
                Text(detail).font(.caption).foregroundStyle(.secondary)
            }
        }
        if !store.pending.isEmpty {
            Card(title: T("Waiting for you", "Ждут решения")) {
                ForEach(store.pending) { ApprovalRow(p: $0) }
            }
        }
        Card(title: T("Agents", "Агенты")) {
            ForEach(store.integrations.filter { $0.installed }) { it in
                IntegrationRow(it: it)
            }
            HStack {
                Text("MCP").foregroundStyle(.secondary)
                Text(API.shared.mcpURL).font(.system(.body, design: .monospaced)).textSelection(.enabled)
            }
            .font(.callout)
        }
        Card(title: T("Servers", "Серверы")) {
            ForEach(store.servers) { s in
                HStack {
                    StatusDot(color: stateColor(s.state), label: stateLabel(s.state))
                    Text(s.name)
                    Spacer()
                    Text(s.state == "ready" ? "\(s.tools ?? 0) " + T("tools", "инстр.") : stateLabel(s.state)).foregroundStyle(.secondary)
                }
                .font(.callout)
            }
            Button(T("Manage servers", "Управлять серверами")) { selection.section = .servers }.buttonStyle(.link)
        }
    }
}

struct ConnectButtons: View {
    @EnvironmentObject var store: Store
    @State private var result: String?

    var body: some View {
        VStack(alignment: .leading, spacing: 8) {
            HStack {
                ForEach(["claude", "codex", "cursor", "qwen", "opencode", "dsh", "antigravity"], id: \.self) { a in
                    Button(a == "opencode" ? "OpenCode" : a == "dsh" ? "DeepSeek Harness" : a.capitalized) { connect(a) }
                }
            }
            .disabled(store.busy || !store.online)
            if let result {
                Text(result).font(.caption).foregroundStyle(.secondary).textSelection(.enabled)
            }
        }
    }

    private func connect(_ agent: String) {
        store.busy = true
        Task {
            let r = await CLI.run(["connect", agent])
            result = r.output
            store.busy = false
            await store.refresh()
        }
    }
}

struct SessionRow: View {
    let s: LiveSession
    let now: Date
    @ObservedObject var selection = MainSelection.shared

    var body: some View {
        HStack(alignment: .firstTextBaseline) {
            if s.approval != nil {
                StatusDot(color: .orange, label: T("Waiting for approval", "Ждёт одобрения"))
            } else if s.state == "paused" {
                StatusDot(color: .secondary, label: T("Paused", "На паузе"))
            } else {
                StatusDot(color: .green, label: T("Active", "Активна"))
            }
            VStack(alignment: .leading, spacing: 2) {
                let head = s.title ?? s.project ?? agentLabel(s.source)
                Text(head).lineLimit(1)
                Text([agentLabel(s.source), s.profile, s.host, s.project].compactMap { $0 }.filter { !$0.isEmpty && $0 != head }.joined(separator: " · "))
                    .font(.caption).foregroundStyle(.secondary)
            }
            Spacer()
            if s.approval != nil {
                Button(T("Waiting for approval", "Ждёт одобрения")) { selection.section = .approvals }
                    .buttonStyle(.link).foregroundStyle(.orange)
            } else {
                Text(doing).foregroundStyle(.secondary).lineLimit(1)
            }
            // A session idle since an earlier day needs the date, not just the time.
            let at = s.state == "paused" ? s.idleSince : s.last
            Text(at, format: Calendar.current.isDateInToday(at) ? .dateTime.hour().minute() : .dateTime.day().month().hour().minute())
                .font(.caption.monospacedDigit()).foregroundStyle(.tertiary)
            if let t = s.thread, t > 0 {
                Button { selection.thread = t; selection.section = .chats } label: {
                    Label(T("Open in the chat archive", "Открыть в архиве чатов"), systemImage: "text.bubble").labelStyle(.iconOnly)
                }
                .buttonStyle(.borderless).help(T("Open in the chat archive", "Открыть в архиве чатов"))
            }
        }
        .font(.callout)
    }

    private var doing: String {
        if s.state == "paused" {
            let d = idleText(now.timeIntervalSince(s.idleSince), ru: Lang.ru)
            return T("idle for \(d)", "простаивает \(d)")
        }
        switch s.activity {
        case "model": return T("thinking", "думает")
        case "tool": return s.tool ?? T("running a tool", "выполняет инструмент")
        case "user": return T("waiting for you", "ждёт вас")
        default: return s.state == "waiting" ? T("waiting", "ждёт") : T("working", "работает")
        }
    }
}

// MARK: - Approvals

struct ApprovalsView: View {
    @EnvironmentObject var store: Store
    @ObservedObject var selection = MainSelection.shared
    var body: some View {
        if let id = selection.approval, store.pendingLoaded, !store.pending.contains(where: { $0.id == id }) {
            Card {
                if let e = store.activity.first(where: { $0.kind == "approval" && $0.approval == id }) {
                    Label(T("\(e.agent ?? "An agent") → \(e.server ?? "").\(e.tool ?? ""): no longer waits",
                            "\(e.agent ?? "Агент") → \(e.server ?? "").\(e.tool ?? ""): запрос больше не ждёт"), systemImage: "clock")
                        .font(.callout.weight(.semibold))
                    Text(ended(e)).font(.callout).foregroundStyle(.secondary)
                } else {
                    // The activity list keeps only recent events.
                    Label(T("This request no longer waits: it was decided or it expired.",
                            "Этот запрос больше не ждёт: его уже решили или истёк срок ожидания."), systemImage: "clock")
                }
            }
        }
        if store.pending.isEmpty {
            EmptyHint(symbol: "hand.raised", text: approvalsEmptyHint(store.servers.map(\.approvalSpec), ru: Lang.ru))
        } else {
            ForEach(store.pending) { ApprovalRow(p: $0) }
        }
    }

    private func ended(_ e: Event) -> String {
        let at = e.time.formatted(date: .omitted, time: .shortened)
        switch e.outcome {
        case "ok": return T("Allowed at \(at).", "Разрешён в \(at).")
        case "denied": return T("Denied at \(at).", "Отклонён в \(at).")
        case "timeout": return T("Expired at \(at) without a decision: denied as a timeout.", "Истёк в \(at) без решения: отклонён по таймауту.")
        case "interrupted": return T("Interrupted at \(at): the connection closed or the daemon restarted. This request can no longer be allowed.",
                                     "Прерван в \(at): соединение разорвалось или демон перезапустился. Этот запрос больше нельзя разрешить.")
        default: return T("Cancelled at \(at): the agent stopped waiting.", "Отменён в \(at): агент перестал ждать.")
        }
    }
}

// MARK: - Servers

struct ServersView: View {
    @EnvironmentObject var store: Store
    @State private var adding = false
    @State private var expanded: String?
    @State private var expandedAccess: Set<String> = []
    @State private var deleting: ServerInfo?

    private var mcpRootAgents: [AgentScopeSpec] {
        rootAgents(from: store.agents.map(\.scopeSpec)).filter { !isProxyOnlyAgent($0) }
    }

    var body: some View {
        HStack {
            Text(T("Agents see every connected server's tools as <server>__<tool>.", "Агенты видят инструменты каждого сервера как <сервер>__<инструмент>."))
                .foregroundStyle(.secondary)
            Spacer()
            Button { adding = true } label: { Label(T("Add server", "Добавить сервер"), systemImage: "plus") }
        }
        ForEach(store.servers) { s in
            Card {
                HStack(alignment: .top) {
                    StatusDot(color: stateColor(s.state), label: stateLabel(s.state)).padding(.top, 5)
                    VStack(alignment: .leading, spacing: 4) {
                        HStack {
                            Text(s.name).font(.headline)
                            Text(s.kind).font(.caption).padding(.horizontal, 5).background(Capsule().fill(Color.secondary.opacity(0.15)))
                            if s.draft == true {
                                Text(T("Draft from an agent", "Черновик от агента")).font(.caption.bold()).foregroundStyle(.orange)
                            }
                        }
                        Text(target(s)).font(.system(.caption, design: .monospaced)).foregroundStyle(.secondary).lineLimit(2).textSelection(.enabled)
                        if let e = s.error, !e.isEmpty {
                            Text(e).font(.caption).foregroundStyle(.red).lineLimit(3).textSelection(.enabled)
                        }
                        if let n = s.note, !n.isEmpty {
                            Text(n).font(.caption).foregroundStyle(.secondary)
                        }
                        if s.kind != "builtin", s.draft != true {
                            Text(approvalServerExplanation(s.approvalSpec, ru: Lang.ru))
                                .font(.caption).foregroundStyle(.secondary)
                        }
                        if expanded == s.name, let names = s.toolNames {
                            Text(names.joined(separator: ", ")).font(.caption).foregroundStyle(.secondary).textSelection(.enabled)
                        }
                    }
                    Spacer()
                    VStack(alignment: .trailing, spacing: 6) {
                        if s.state == "ready" {
                            Button("\(s.tools ?? 0) " + T("tools", "инстр.")) { expanded = expanded == s.name ? nil : s.name }.buttonStyle(.link)
                        } else {
                            Text(stateLabel(s.state)).foregroundStyle(.secondary)
                        }
                        if s.kind != "builtin" { controls(s) }
                    }
                }
                if s.draft != true {
                    Divider()
                    ServerAgentAccessSection(
                        server: s,
                        roots: mcpRootAgents,
                        isExpanded: expandedAccess.contains(s.name),
                        onToggleExpand: {
                            if expandedAccess.contains(s.name) {
                                expandedAccess.remove(s.name)
                            } else {
                                expandedAccess.insert(s.name)
                            }
                        }
                    )
                }
            }
        }
        .sheet(isPresented: $adding) { AddServerSheet().environmentObject(store) }
        .confirmationDialog(T("Delete server \(deleting?.name ?? "")?", "Удалить сервер \(deleting?.name ?? "")?"),
                            isPresented: isSet($deleting), presenting: deleting) { s in
            Button(T("Delete", "Удалить"), role: .destructive) {
                store.act { try await API.shared.send("DELETE", "/api/servers/\(API.segment(s.name))") }
            }
            Button(T("Cancel", "Отмена"), role: .cancel) {}
        } message: { _ in
            Text(T("Agents lose this server's tools. Keys stay in Ithildin.", "Агенты потеряют инструменты этого сервера. Ключи останутся в Ithildin."))
        }
    }

    private func target(_ s: ServerInfo) -> String {
        if s.kind == "builtin" { return T("Built into Ithildin", "Встроен в Ithildin") }
        if s.kind == "http" { return s.url ?? "" }
        return ([s.command ?? ""] + (s.args ?? [])).joined(separator: " ")
    }

    @ViewBuilder private func controls(_ s: ServerInfo) -> some View {
        HStack(spacing: 6) {
            if s.draft != true {
                Picker(T("Ask", "Спрашивать"), selection: Binding(
                    get: { s.approval?.isEmpty == false ? s.approval! : "none" },
                    set: { mode in store.act { try await API.shared.send("POST", "/api/servers/\(API.segment(s.name))/approval", body: ["mode": mode]) } }
                )) {
                    Text(T("Before changes", "Перед изменениями")).tag("writes")
                    Text(T("Before every call", "Перед каждым вызовом")).tag("all")
                    Text(T("Never", "Никогда")).tag("none")
                }
                .pickerStyle(.menu)
                .fixedSize()
                .help(approvalPickerHelp(ru: Lang.ru))
            }
            if s.draft == true {
                Button(T("Confirm", "Подтвердить")) { store.act { try await API.shared.send("POST", "/api/servers/\(API.segment(s.name))/confirm") } }
                    .buttonStyle(.borderedProminent)
            } else if s.enabled == true {
                Button(T("Reconnect", "Переподключить")) { store.act { try await API.shared.send("POST", "/api/servers/\(API.segment(s.name))/reconnect") } }
                Button(T("Turn off", "Выключить")) { store.act { try await API.shared.send("POST", "/api/servers/\(API.segment(s.name))/disable") } }
            } else {
                Button(T("Turn on", "Включить")) { store.act { try await API.shared.send("POST", "/api/servers/\(API.segment(s.name))/enable") } }
            }
            Button(role: .destructive) { deleting = s } label: {
                Label(T("Delete server", "Удалить сервер"), systemImage: "trash").labelStyle(.iconOnly)
            }
            .help(T("Delete server", "Удалить сервер"))
        }
        .controlSize(.small)
    }
}

struct ServerAgentAccessSection: View {
    @EnvironmentObject var store: Store
    var server: ServerInfo
    var roots: [AgentScopeSpec]
    var isExpanded: Bool
    var onToggleExpand: () -> Void

    private var allSpecs: [AgentScopeSpec] { store.agents.map(\.scopeSpec) }
    private var integrationTitles: [(name: String, title: String)] { store.integrations.map { ($0.name, $0.title) } }

    private var summaryText: String {
        if roots.isEmpty {
            return T("Agent access: no connected tokens", "Доступ агентов: нет подключённых токенов")
        }
        let tools = server.toolNames ?? []
        let states = roots.map { ($0, effectiveServerAccess(scopes: $0.scopes, server: server.name, toolNames: tools)) }
        let allowed = states.filter(\.1.isAllowed).count
        let deniedNames = states.filter { !$0.1.isAllowed }.map(\.0.name)
        let partialCount = states.filter(\.1.isPartial).count
        if allowed == roots.count && partialCount == 0 {
            return T("Agent access: all (\(roots.count))", "Доступ агентов: все (\(roots.count))")
        }
        var parts = [T("Agent access: \(allowed) of \(roots.count)", "Доступ агентов: \(allowed) из \(roots.count)")]
        if !deniedNames.isEmpty {
            parts.append(T("off: ", "отключён: ") + deniedNames.joined(separator: ", "))
        } else if partialCount > 0 {
            parts.append(T("\(partialCount) partial", "частично: \(partialCount)"))
        }
        return parts.joined(separator: " · ")
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 8) {
            Button(action: onToggleExpand) {
                HStack(spacing: 6) {
                    Image(systemName: isExpanded ? "chevron.down" : "chevron.right")
                        .font(.caption.weight(.semibold))
                        .foregroundStyle(.secondary)
                        .frame(width: 12)
                    Text(summaryText)
                        .font(.caption)
                        .foregroundStyle(.secondary)
                    Spacer()
                }
                .contentShape(Rectangle())
            }
            .buttonStyle(.plain)
            .accessibilityLabel(T("Agent access for \(server.name): \(summaryText)", "Доступ агентов к серверу \(server.name): \(summaryText)"))

            if isExpanded {
                Text(accessHintText(ru: Lang.ru))
                    .font(.caption)
                    .foregroundStyle(.secondary)
                if roots.isEmpty {
                    Text(T("Enable an integration or issue a token in Agents to manage access.",
                           "Включите интеграцию или выпустите токен в разделе «Агенты», чтобы управлять доступом."))
                        .font(.caption)
                        .foregroundStyle(.tertiary)
                } else {
                    VStack(alignment: .leading, spacing: 6) {
                        ForEach(roots, id: \.id) { ag in
                            let tools = server.toolNames ?? []
                            let access = effectiveServerAccess(scopes: ag.scopes, server: server.name, toolNames: tools)
                            let children = childAgents(of: ag.id, in: allSpecs)
                            HStack(spacing: 10) {
                                VStack(alignment: .leading, spacing: 2) {
                                    HStack(spacing: 6) {
                                        Text(agentDisplayTitle(ag.name, integrations: integrationTitles))
                                            .font(.callout.weight(.medium))
                                        if !children.isEmpty {
                                            Text(T("+\(children.count) child", "+\(children.count) дочерн."))
                                                .font(.caption2)
                                                .padding(.horizontal, 5).padding(.vertical, 1)
                                                .background(Capsule().fill(Color.secondary.opacity(0.15)))
                                                .foregroundStyle(.secondary)
                                                .help(T("Child tokens inherit parent restrictions.", "Дочерние токены наследуют запреты родителя."))
                                        }
                                    }
                                    Text(serverAccessCaption(access, ru: Lang.ru))
                                        .font(.caption)
                                        .foregroundStyle(access.isAllowed ? Color.secondary : Color.orange)
                                }
                                Spacer()
                                Toggle(isOn: Binding(
                                    get: { access.isAllowed },
                                    set: { on in
                                        let next = togglingServer(ag.scopes, server: server.name, allow: on, knownTools: tools)
                                        store.setAgentScopes(ag.id, next)
                                    }
                                )) {
                                    Text(serverToggleAccessibilityLabel(agent: ag.name, server: server.name, ru: Lang.ru))
                                }
                                .toggleStyle(.switch)
                                .labelsHidden()
                                .controlSize(.small)
                                .disabled(store.busy || !store.online)
                                .accessibilityLabel(serverToggleAccessibilityLabel(agent: ag.name, server: server.name, ru: Lang.ru))
                                .help(accessHintText(ru: Lang.ru))
                            }
                            if ag.id != roots.last?.id { Divider() }
                        }
                    }
                    .padding(.top, 2)
                }
            }
        }
    }
}

struct AddServerSheet: View {
    @EnvironmentObject var store: Store
    @Environment(\.dismiss) private var dismiss
    @State private var name = ""
    @State private var kind = "stdio"
    @State private var command = ""
    @State private var url = ""
    @State private var pairs = ""

    var body: some View {
        VStack(alignment: .leading, spacing: 12) {
            Text(T("Add MCP server", "Добавить MCP-сервер")).font(.title3.bold())
            TextField(T("Name", "Имя"), text: $name)
            Picker(T("Type", "Тип"), selection: $kind) {
                Text(T("Local command (stdio)", "Локальная команда (stdio)")).tag("stdio")
                Text("HTTP").tag("http")
            }
            .pickerStyle(.segmented)
            if kind == "stdio" {
                TextField(T("Command and arguments, e.g. npx -y @sentry/mcp-server", "Команда и аргументы, например npx -y @sentry/mcp-server"), text: $command)
            } else {
                TextField("https://…/mcp", text: $url)
            }
            Text(kind == "stdio" ? T("Environment, one per line: KEY=ref:secret-name", "Окружение, по строке: KEY=ref:имя-ключа")
                                 : T("Headers, one per line: Authorization=ref:secret-name", "Заголовки, по строке: Authorization=ref:имя-ключа"))
                .font(.caption).foregroundStyle(.secondary)
            TextEditor(text: $pairs).font(.system(.body, design: .monospaced)).frame(height: 80)
                .overlay(RoundedRectangle(cornerRadius: 4).strokeBorder(Color.secondary.opacity(0.3)))
            Text(T("Keys: ", "Ключи: ") + store.secrets.map { "ref:" + $0.name }.joined(separator: "  "))
                .font(.caption).foregroundStyle(.secondary).lineLimit(3).textSelection(.enabled)
            HStack {
                Spacer()
                Button(T("Cancel", "Отмена")) { dismiss() }
                Button(T("Add", "Добавить")) { save() }.buttonStyle(.borderedProminent).disabled(name.isEmpty)
            }
        }
        .padding(20)
        .frame(width: 520)
    }

    private func save() {
        var map: [String: String] = [:]
        for line in pairs.split(separator: "\n") {
            let parts = line.split(separator: "=", maxSplits: 1).map { $0.trimmingCharacters(in: .whitespaces) }
            if parts.count == 2 { map[parts[0]] = parts[1] }
        }
        var s = ServerInfo(name: name, kind: kind)
        s.enabled = true
        if kind == "stdio" {
            let words = command.split(separator: " ").map(String.init)
            s.command = words.first
            s.args = Array(words.dropFirst())
            s.env = map.isEmpty ? nil : map
        } else {
            s.url = url
            s.headers = map.isEmpty ? nil : map
        }
        store.act { try await API.shared.send("POST", "/api/servers", body: s) }
        dismiss()
    }
}

// MARK: - Secrets

private func secretFingerprint(of value: String) -> String {
    let digest = SHA256.hash(data: Data(value.utf8))
    return digest.prefix(4).map { String(format: "%02x", $0) }.joined()
}

private func secretLengthText(_ n: Int) -> String {
    "\(n) \(plural(n, "char", "chars", "символ", "символа", "символов"))"
}

private func secretCheckSummary(_ fingerprint: String?, _ length: Int?) -> String? {
    var parts: [String] = []
    if let fp = fingerprint, !fp.isEmpty { parts.append("sha256:\(fp)") }
    if let n = length { parts.append(secretLengthText(n)) }
    return parts.isEmpty ? nil : parts.joined(separator: " · ")
}

struct SecretsView: View {
    @EnvironmentObject var store: Store
    @State private var adding = false
    @State private var editing: SecretInfo?
    @State private var deleting: SecretInfo?

    var body: some View {
        HStack {
            Text(T("Values never leave Ithildin. Servers reference them as ref:<name>.", "Значения не покидают Ithildin. Серверы ссылаются на них как ref:<имя>."))
                .foregroundStyle(.secondary)
            Spacer()
            Button { adding = true } label: { Label(T("Add key", "Добавить ключ"), systemImage: "plus") }
        }
        if store.secrets.isEmpty {
            EmptyHint(symbol: "key", text: T("No keys yet. Add one, or import Claude Code servers with `ithil import claude --apply`.",
                                             "Ключей пока нет. Добавьте ключ или импортируйте серверы Claude Code: `ithil import claude --apply`."))
        }
        Card {
            ForEach(store.secrets) { s in
                HStack {
                    Image(systemName: "key.fill").foregroundStyle(.secondary)
                    VStack(alignment: .leading, spacing: 2) {
                        HStack(alignment: .firstTextBaseline, spacing: 8) {
                            Text(s.name).font(.system(.body, design: .monospaced))
                            if let check = secretCheckSummary(s.fingerprint, s.length) {
                                Text(check)
                                    .font(.system(.caption, design: .monospaced))
                                    .foregroundStyle(.secondary)
                                    .textSelection(.enabled)
                                    .help(T("SHA-256 fingerprint and length for verifying the saved value without revealing it.",
                                            "Отпечаток SHA-256 и длина для сверки сохранённого значения без его показа."))
                            }
                        }
                        let meta = [s.usedBy.map { T("used by ", "используют: ") + $0.joined(separator: ", ") }, s.note].compactMap { $0 }.joined(separator: " · ")
                        if !meta.isEmpty {
                            Text(meta)
                                .font(.caption).foregroundStyle(.secondary).lineLimit(1)
                        }
                    }
                    Spacer()
                    if let u = s.updated { Text(u.short).font(.caption).foregroundStyle(.tertiary) }
                    Button { editing = s } label: {
                        Label(T("Update value", "Заменить значение"), systemImage: "arrow.triangle.2.circlepath").labelStyle(.iconOnly)
                    }
                    .buttonStyle(.borderless)
                    .help(T("Update value", "Заменить значение"))
                    Button(role: .destructive) { deleting = s } label: {
                        Label(T("Delete key", "Удалить ключ"), systemImage: "trash").labelStyle(.iconOnly)
                    }
                    .buttonStyle(.borderless)
                    .help(T("Delete key", "Удалить ключ"))
                }
                if s.id != store.secrets.last?.id { Divider() }
            }
        }
        .sheet(isPresented: $adding) { SecretSheet().environmentObject(store) }
        .sheet(item: $editing) { s in SecretSheet(editing: s).environmentObject(store) }
        .confirmationDialog(T("Delete key \(deleting?.name ?? "")?", "Удалить ключ \(deleting?.name ?? "")?"),
                            isPresented: isSet($deleting), presenting: deleting) { s in
            Button(T("Delete", "Удалить"), role: .destructive) {
                store.act { try await API.shared.send("DELETE", "/api/secrets/\(API.segment(s.name))") }
            }
            Button(T("Cancel", "Отмена"), role: .cancel) {}
        } message: { _ in
            Text(T("The key value will be deleted permanently. Servers that use it stop working.",
                   "Значение ключа будет удалено без возможности восстановления. Серверы, которые его используют, перестанут работать."))
        }
    }
}

struct SecretSheet: View {
    @EnvironmentObject var store: Store
    @Environment(\.dismiss) private var dismiss
    let editing: SecretInfo?
    @State private var name: String
    @State private var value = ""
    @State private var note: String

    init(editing: SecretInfo? = nil) {
        self.editing = editing
        _name = State(initialValue: editing?.name ?? "")
        _note = State(initialValue: editing?.note ?? "")
    }

    private var effectiveName: String {
        editing?.name ?? name.trimmingCharacters(in: .whitespacesAndNewlines)
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 12) {
            Text(editing == nil ? T("Add key", "Добавить ключ") : T("Update value", "Заменить значение"))
                .font(.title3.bold())
            if let s = editing {
                VStack(alignment: .leading, spacing: 4) {
                    Text(s.name).font(.system(.body, design: .monospaced))
                    if let check = secretCheckSummary(s.fingerprint, s.length) {
                        Text(T("Current: ", "Сейчас: ") + check)
                            .font(.system(.caption, design: .monospaced))
                            .foregroundStyle(.secondary)
                    }
                }
            } else {
                TextField(T("Name, e.g. telegram/bot", "Имя, например telegram/bot"), text: $name)
            }
            SecureField(editing == nil ? T("Value", "Значение") : T("New value", "Новое значение"), text: $value)
            if let s = editing, !value.isEmpty, let currentFP = s.fingerprint {
                let enteredFP = secretFingerprint(of: value)
                let enteredLen = value.unicodeScalars.count
                let matches = enteredFP == currentFP && (s.length == nil || enteredLen == s.length)
                HStack(spacing: 6) {
                    Image(systemName: matches ? "checkmark.circle.fill" : "arrow.triangle.2.circlepath.circle")
                        .foregroundStyle(matches ? .green : .secondary)
                    Text(matches
                         ? T("Matches the current value.", "Совпадает с текущим значением.")
                         : T("Differs from current: sha256:\(enteredFP) · \(secretLengthText(enteredLen))",
                             "Отличается от текущего: sha256:\(enteredFP) · \(secretLengthText(enteredLen))"))
                        .font(.caption)
                        .foregroundStyle(matches ? .primary : .secondary)
                }
            }
            TextField(T("Note (optional)", "Заметка (необязательно)"), text: $note)
            if editing == nil {
                Text(T("For the Telegram connector use the name telegram/bot.", "Для коннектора Telegram используйте имя telegram/bot."))
                    .font(.caption).foregroundStyle(.secondary)
            }
            HStack {
                Spacer()
                Button(T("Cancel", "Отмена")) { dismiss() }
                Button(editing == nil ? T("Save", "Сохранить") : T("Update", "Заменить")) {
                    let n = effectiveName, v = value, t = note
                    store.act { try await API.shared.send("PUT", "/api/secrets/\(API.segment(n))", body: ["value": v, "note": t]) }
                    dismiss()
                }
                .buttonStyle(.borderedProminent)
                .disabled(effectiveName.isEmpty || value.isEmpty)
            }
        }
        .padding(20)
        .frame(width: 440)
    }
}

// MARK: - Agents

struct AgentsView: View {
    private enum Tab: String, CaseIterable {
        case agents, instructions, clients
    }

    @EnvironmentObject var store: Store
    @State private var tab: Tab = .agents
    @State private var adding = false
    @State private var revoking: AgentInfo?
    @State private var editingAccess: AgentInfo?
    @State private var showSystemTokens = false

    private var allSpecs: [AgentScopeSpec] { store.agents.map(\.scopeSpec) }
    private var integrationNames: Set<String> { Set(store.integrations.map(\.name)) }
    private var activeServerSpecs: [(name: String, tools: [String])] {
        store.servers.filter { $0.draft != true }.map { ($0.name, $0.toolNames ?? []) }
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 16) {
            Picker("", selection: $tab) {
                Text(T("Agents", "Агенты")).tag(Tab.agents)
                Text(T("Instructions", "Инструкции")).tag(Tab.instructions)
                Text(T("External clients", "Внешние клиенты")).tag(Tab.clients)
            }
            .pickerStyle(.segmented)
            .labelsHidden()

            switch tab {
            case .agents:
                agentsTab
            case .instructions:
                InstructionsCard()
            case .clients:
                clientsTab
            }
        }
        .sheet(isPresented: $adding) { AddAgentSheet().environmentObject(store) }
        .sheet(item: $editingAccess) { agent in AgentAccessSheet(agent: agent).environmentObject(store) }
        .confirmationDialog(T("Revoke the token of \(revoking?.name ?? "")?", "Отозвать токен \(revoking?.name ?? "")?"),
                            isPresented: isSet($revoking), presenting: revoking) { a in
            Button(T("Revoke", "Отозвать"), role: .destructive) {
                store.act { try await API.shared.send("DELETE", "/api/agents/\(API.segment(a.id))") }
            }
            Button(T("Cancel", "Отмена"), role: .cancel) {}
        } message: { _ in
            Text(T("The client and every token it issued lose access. A new token will be needed to reconnect it.",
                   "Клиент и все выпущенные им токены потеряют доступ. Чтобы подключить его снова, понадобится новый токен."))
        }
    }

    @ViewBuilder
    private var agentsTab: some View {
        let specs = allSpecs
        let byID = Dictionary(uniqueKeysWithValues: store.agents.map { ($0.id, $0) })
        let byName = Dictionary(store.agents.filter { ($0.parent ?? "").isEmpty }.map { ($0.name, $0) }, uniquingKeysWith: { first, _ in first })
        let profiles = claudeProfileAgents(from: specs).compactMap { byID[$0.id] }

        Card(title: T("Connected agents", "Подключённые агенты")) {
            Text(T("Turn an agent on to connect its MCP servers, model masking and chat archive through Ithildin. Use Access to limit which servers, projects or chat sources it can reach.",
                   "Включите агента, чтобы подключить его к MCP-серверам, маскированию и архиву чатов через Ithildin. Кнопкой «Доступ» можно ограничить его серверы, проекты и источники чатов."))
                .font(.caption).foregroundStyle(.secondary)
            ForEach(store.integrations) { it in
                let ag = it.enabled ? byName[it.name] : nil
                let summary = ag.map { unifiedAccessSummary(for: $0.scopeSpec, in: specs, activeServers: activeServerSpecs, ru: Lang.ru) }
                IntegrationRow(
                    it: it,
                    accessSummary: summary,
                    onConfigureAccess: ag.map { agent in { editingAccess = agent } }
                )
                if it.id != store.integrations.last?.id { Divider() }
            }
        }

        if !profiles.isEmpty {
            Card(title: T("Claude Code profiles", "Профили Claude Code")) {
                Text(T("Separate Claude accounts each have their own access settings.",
                       "У каждого отдельного профиля Claude Code свои настройки доступа."))
                    .font(.caption).foregroundStyle(.secondary)
                ForEach(profiles) { a in
                    let summary = unifiedAccessSummary(for: a.scopeSpec, in: specs, activeServers: activeServerSpecs, ru: Lang.ru)
                    HStack(alignment: .center, spacing: 10) {
                        Image(systemName: "person.crop.circle")
                            .foregroundStyle(.secondary)
                        VStack(alignment: .leading, spacing: 2) {
                            Text(agentDisplayTitle(a.name, integrations: []))
                                .font(.body.weight(.medium))
                            Text(summary.text)
                                .font(.caption)
                                .foregroundStyle(summary.isConflict ? Color.red : (summary.isRestricted ? Color.orange : Color.secondary))
                                .help(summary.tooltip)
                        }
                        Spacer()
                        Button {
                            editingAccess = a
                        } label: {
                            Label(T("Access", "Доступ"), systemImage: "slider.horizontal.3")
                        }
                        .controlSize(.small)
                        .disabled(!store.online)
                        .accessibilityLabel(T("Configure access for \(a.name)", "Настроить доступ для \(a.name)"))
                    }
                    if a.id != profiles.last?.id { Divider() }
                }
            }
        }
    }

    @ViewBuilder
    private var clientsTab: some View {
        let specs = allSpecs
        let byID = Dictionary(uniqueKeysWithValues: store.agents.map { ($0.id, $0) })
        let clients = externalClientAgents(from: specs, integrationNames: integrationNames)
        let proxies = proxyOnlyAgents(from: specs).compactMap { byID[$0.id] }

        HStack {
            Text(T("Custom tokens for scripts, dashboards and agent orchestrators.",
                   "Отдельные токены для скриптов, дашбордов и оркестраторов агентов."))
                .font(.caption).foregroundStyle(.secondary)
            Spacer()
            Button { adding = true } label: { Label(T("New client", "Новый клиент"), systemImage: "plus") }
        }

        Card {
            if clients.isEmpty {
                EmptyHint(symbol: "key.horizontal", text: T("No external clients yet.", "Внешних клиентов пока нет."))
            }
            ForEach(clients, id: \.id) { spec in
                if let a = byID[spec.id] {
                    let children = childAgents(of: spec.id, in: specs).compactMap { byID[$0.id] }
                    let summary = unifiedAccessSummary(for: spec, in: specs, activeServers: activeServerSpecs, ru: Lang.ru)
                    VStack(alignment: .leading, spacing: 8) {
                        HStack(alignment: .top, spacing: 10) {
                            Image(systemName: "key.horizontal")
                                .foregroundStyle(.secondary)
                                .padding(.top, 2)
                            VStack(alignment: .leading, spacing: 2) {
                                Text(a.name).font(.body.weight(.medium))
                                Text(summary.text)
                                    .font(.caption)
                                    .foregroundStyle(summary.isConflict ? Color.red : (summary.isRestricted ? Color.orange : Color.secondary))
                                    .textSelection(.enabled)
                                    .help(summary.tooltip)
                            }
                            Spacer()
                            if let e = a.expires, e.timeIntervalSince1970 > 0 {
                                Text((e < Date() ? T("expired ", "истёк ") : T("until ", "до ")) + e.short)
                                    .font(.caption)
                                    .foregroundStyle(e < Date() ? .red : .secondary)
                            }
                            Button {
                                editingAccess = a
                            } label: {
                                Label(T("Access", "Доступ"), systemImage: "slider.horizontal.3")
                            }
                            .controlSize(.small)
                            .disabled(!store.online)
                            .accessibilityLabel(T("Configure access for \(a.name)", "Настроить доступ для \(a.name)"))
                            Button(T("Revoke", "Отозвать"), role: .destructive) { revoking = a }
                                .controlSize(.small)
                        }

                        if !children.isEmpty {
                            VStack(alignment: .leading, spacing: 6) {
                                ForEach(children) { child in
                                    let childSummary = unifiedAccessSummary(for: child.scopeSpec, in: specs, activeServers: activeServerSpecs, ru: Lang.ru)
                                    HStack(alignment: .top, spacing: 8) {
                                        Image(systemName: "arrow.turn.down.right")
                                            .font(.caption)
                                            .foregroundStyle(.tertiary)
                                            .padding(.top, 3)
                                        VStack(alignment: .leading, spacing: 2) {
                                            Text(child.name).font(.callout.weight(.medium))
                                            Text(childSummary.text)
                                                .font(.caption)
                                                .foregroundStyle(childSummary.isConflict ? Color.red : (childSummary.isRestricted ? Color.orange : Color.secondary))
                                                .textSelection(.enabled)
                                                .help(childSummary.tooltip)
                                            Text(T("Inherited restrictions from \(a.name) apply automatically.",
                                                   "Ограничения родителя \(a.name) действуют автоматически."))
                                                .font(.caption2).foregroundStyle(.tertiary)
                                        }
                                        Spacer()
                                        if let e = child.expires, e.timeIntervalSince1970 > 0 {
                                            Text((e < Date() ? T("expired ", "истёк ") : T("until ", "до ")) + e.short)
                                                .font(.caption)
                                                .foregroundStyle(e < Date() ? .red : .secondary)
                                        }
                                        Button {
                                            editingAccess = child
                                        } label: {
                                            Label(T("Access", "Доступ"), systemImage: "slider.horizontal.3")
                                        }
                                        .controlSize(.small)
                                        .disabled(!store.online)
                                        .accessibilityLabel(T("Configure access for \(child.name)", "Настроить доступ для \(child.name)"))
                                        Button(T("Revoke", "Отозвать"), role: .destructive) { revoking = child }
                                            .controlSize(.small)
                                    }
                                }
                            }
                            .padding(.leading, 24)
                            .padding(.top, 2)
                        }
                    }
                    if spec.id != clients.last?.id { Divider() }
                }
            }
        }

        if !proxies.isEmpty {
            DisclosureGroup(
                T("System masking tokens (\(proxies.count))", "Системные токены маскирования (\(proxies.count))"),
                isExpanded: $showSystemTokens
            ) {
                Card {
                    Text(T("Internal tokens used only by the model traffic masking proxy (no MCP or chat archive access).",
                           "Внутренние токены, которые используются только прокси маскирования трафика (без доступа к MCP и архиву чатов)."))
                        .font(.caption).foregroundStyle(.secondary)
                    ForEach(proxies) { p in
                        HStack {
                            Image(systemName: "eye.slash").foregroundStyle(.secondary)
                            Text(p.name).font(.callout)
                            Spacer()
                            Button(T("Revoke", "Отозвать"), role: .destructive) { revoking = p }
                                .controlSize(.small)
                        }
                        if p.id != proxies.last?.id { Divider() }
                    }
                }
                .padding(.top, 6)
            }
            .font(.caption)
            .foregroundStyle(.secondary)
        }
    }
}

struct AgentServerAccessSection: View {
    @EnvironmentObject var store: Store
    var agent: AgentInfo
    @State private var expandedServers: Set<String> = []

    private var activeServers: [ServerInfo] {
        store.servers.filter { $0.draft != true }
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 8) {
            Text(accessHintText(ru: Lang.ru))
                .font(.caption)
                .foregroundStyle(.secondary)
            if activeServers.isEmpty {
                Text(T("No MCP servers configured yet.", "MCP-серверы ещё не добавлены."))
                    .font(.caption)
                    .foregroundStyle(.tertiary)
            } else {
                VStack(alignment: .leading, spacing: 6) {
                    ForEach(activeServers) { s in
                        let liveTools = s.toolNames ?? []
                        let allTools = mergedServerTools(server: s.name, toolNames: liveTools, scopes: agent.scopes)
                        let access = effectiveServerAccess(scopes: agent.scopes, server: s.name, toolNames: liveTools)
                        let toolsExpanded = expandedServers.contains(s.name)

                        VStack(alignment: .leading, spacing: 6) {
                            // Server-level toggle first, then per-tool detail below.
                            HStack(spacing: 10) {
                                StatusDot(color: stateColor(s.state), label: stateLabel(s.state))
                                VStack(alignment: .leading, spacing: 2) {
                                    HStack(spacing: 6) {
                                        Text(s.name).font(.callout.weight(.medium))
                                        Text(s.kind)
                                            .font(.caption2)
                                            .padding(.horizontal, 5).padding(.vertical, 1)
                                            .background(Capsule().fill(Color.secondary.opacity(0.15)))
                                            .foregroundStyle(.secondary)
                                    }
                                    Text(serverAccessCaption(access, ru: Lang.ru))
                                        .font(.caption)
                                        .foregroundStyle(access.isAllowed ? Color.secondary : Color.orange)
                                }
                                Spacer()
                                Button {
                                    if toolsExpanded {
                                        expandedServers.remove(s.name)
                                    } else {
                                        expandedServers.insert(s.name)
                                    }
                                } label: {
                                    HStack(spacing: 4) {
                                        Text(allTools.isEmpty
                                             ? T("Tools", "Инструменты")
                                             : T("Tools (\(allTools.count))", "Инструменты (\(allTools.count))"))
                                        Image(systemName: toolsExpanded ? "chevron.up" : "chevron.down")
                                    }
                                    .font(.caption)
                                }
                                .buttonStyle(.link)
                                .accessibilityLabel(T("Tools of \(s.name) for \(agent.name)", "Инструменты сервера \(s.name) для \(agent.name)"))

                                Toggle(isOn: Binding(
                                    get: { access.isAllowed },
                                    set: { on in
                                        let next = togglingServer(agent.scopes, server: s.name, allow: on, knownTools: liveTools)
                                        store.setAgentScopes(agent.id, next)
                                    }
                                )) {
                                    Text(serverToggleAccessibilityLabel(agent: agent.name, server: s.name, ru: Lang.ru))
                                }
                                .toggleStyle(.switch)
                                .labelsHidden()
                                .controlSize(.small)
                                .disabled(store.busy || !store.online)
                                .accessibilityLabel(serverToggleAccessibilityLabel(agent: agent.name, server: s.name, ru: Lang.ru))
                                .help(accessHintText(ru: Lang.ru))
                            }

                            if toolsExpanded {
                                VStack(alignment: .leading, spacing: 4) {
                                    if allTools.isEmpty {
                                        Text(T("Tools appear once the server connects.", "Инструменты появятся после подключения сервера."))
                                            .font(.caption)
                                            .foregroundStyle(.tertiary)
                                    } else {
                                        ForEach(allTools, id: \.self) { tool in
                                            let toolState = effectiveToolAccess(scopes: agent.scopes, server: s.name, tool: tool)
                                            let caption = toolAccessCaption(toolState, ru: Lang.ru)
                                            HStack(spacing: 10) {
                                                VStack(alignment: .leading, spacing: 1) {
                                                    Text(tool)
                                                        .font(.system(.caption, design: .monospaced))
                                                        .foregroundStyle(toolState.isAllowed ? Color.primary : Color.secondary)
                                                    if let caption {
                                                        Text(caption)
                                                            .font(.caption2)
                                                            .foregroundStyle(toolState.canToggle ? Color.secondary : Color.orange)
                                                    }
                                                }
                                                Spacer()
                                                Toggle(isOn: Binding(
                                                    get: { toolState.isAllowed },
                                                    set: { on in
                                                        let next = togglingTool(agent.scopes, server: s.name, tool: tool, allow: on)
                                                        store.setAgentScopes(agent.id, next)
                                                    }
                                                )) {
                                                    Text(toolToggleAccessibilityLabel(agent: agent.name, server: s.name, tool: tool, ru: Lang.ru))
                                                }
                                                .toggleStyle(.switch)
                                                .labelsHidden()
                                                .controlSize(.mini)
                                                .disabled(store.busy || !store.online || !toolState.canToggle)
                                                .accessibilityLabel(toolToggleAccessibilityLabel(agent: agent.name, server: s.name, tool: tool, ru: Lang.ru))
                                                .help(caption ?? accessHintText(ru: Lang.ru))
                                            }
                                            .padding(.vertical, 1)
                                        }
                                    }
                                }
                                .padding(.leading, 18)
                                .padding(.vertical, 4)
                            }
                        }
                        if s.id != activeServers.last?.id { Divider() }
                    }
                }
            }
        }
        .padding(10)
        .background(RoundedRectangle(cornerRadius: 8, style: .continuous).fill(Color.primary.opacity(0.03)))
    }
}

struct ProjectPickerSection: View {
    @Binding var restricted: Bool
    @Binding var selected: [String]
    var candidates: [ProjectCandidate]
    var canClear: Bool
    var canAddCustom: Bool
    var restrictingAncestor: String?
    var ancestorDenyAll: Bool
    var blockedByParent: [String]
    var loadingArchive: Bool
    var archiveUnavailable: Bool
    var onAddCustomPath: (String) -> Void

    @State private var customPath = ""
    @State private var pathError: String?

    private var allCandidates: [ProjectCandidate] {
        var existing = Set(candidates.map(\.path))
        var out = candidates
        let extra = selected.filter { !existing.contains($0) }
        if !extra.isEmpty {
            let labels = shortProjectLabels(for: extra)
            for path in extra {
                existing.insert(path)
                out.insert(ProjectCandidate(path: path, label: labels[path] ?? path, threads: nil, fromArchive: false), at: 0)
            }
        }
        return out
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 8) {
            Text(T("Allowed projects", "Разрешённые проекты"))
                .font(.subheadline.weight(.medium))

            if canClear {
                Picker("", selection: $restricted) {
                    Text(T("All projects", "Все проекты")).tag(false)
                    Text(T("Selected projects", "Выбранные проекты")).tag(true)
                }
                .pickerStyle(.segmented)
                .labelsHidden()
            } else if let src = restrictingAncestor {
                HStack(spacing: 6) {
                    Image(systemName: "lock.fill").foregroundStyle(.orange)
                    Text(T("Restricted by parent \(src): access can only be narrowed, not cleared or widened.",
                           "Ограничено родителем \(src): доступ можно только сузить, но не снять или расширить."))
                        .font(.caption).foregroundStyle(.secondary)
                }
                .padding(8)
                .frame(maxWidth: .infinity, alignment: .leading)
                .background(RoundedRectangle(cornerRadius: 6).fill(Color.orange.opacity(0.08)))
            }

            if ancestorDenyAll {
                Text(T("Parent has no allowed projects. Update the parent token first.",
                       "У родителя нет доступных проектов. Сначала измените родительский токен."))
                    .font(.caption).foregroundStyle(.red)
            } else if restricted {
                let list = allCandidates
                if list.isEmpty {
                    HStack(spacing: 6) {
                        if loadingArchive {
                            ProgressView().controlSize(.small)
                            Text(T("Loading projects from archive…", "Загружаю проекты из архива…"))
                                .font(.caption).foregroundStyle(.secondary)
                        } else if archiveUnavailable {
                            Text(T("Chat archive is disabled. Choose a folder below.",
                                   "Архив чатов выключен. Выберите папку ниже."))
                                .font(.caption).foregroundStyle(.secondary)
                        } else {
                            Text(T("No archived projects yet. Choose a folder below.",
                                   "В архиве пока нет проектов. Выберите папку ниже."))
                                .font(.caption).foregroundStyle(.secondary)
                        }
                    }
                    .padding(.vertical, 4)
                } else {
                    ScrollView {
                        VStack(alignment: .leading, spacing: 6) {
                            ForEach(list) { c in
                                let isOn = selected.contains(c.path)
                                Toggle(isOn: Binding(
                                    get: { isOn },
                                    set: { checked in
                                        if checked {
                                            if !selected.contains(c.path) { selected.append(c.path) }
                                        } else {
                                            selected.removeAll { $0 == c.path }
                                        }
                                    }
                                )) {
                                    HStack(spacing: 8) {
                                        VStack(alignment: .leading, spacing: 1) {
                                            Text(c.label).font(.callout.weight(.medium))
                                            Text(c.path)
                                                .font(.system(.caption2, design: .monospaced))
                                                .foregroundStyle(.secondary)
                                                .lineLimit(1)
                                                .truncationMode(.middle)
                                                .help(c.path)
                                        }
                                        Spacer()
                                        if let threads = c.threads {
                                            Text("\(threads) " + plural(threads, "chat", "chats", "чат", "чата", "чатов"))
                                                .font(.caption2)
                                                .foregroundStyle(.tertiary)
                                        } else {
                                            Text(T("Folder", "Папка"))
                                                .font(.caption2)
                                                .padding(.horizontal, 5).padding(.vertical, 1)
                                                .background(Capsule().fill(Color.secondary.opacity(0.15)))
                                                .foregroundStyle(.secondary)
                                        }
                                    }
                                }
                                .toggleStyle(.checkbox)
                            }
                        }
                        .padding(8)
                    }
                    .frame(maxHeight: 190)
                    .background(RoundedRectangle(cornerRadius: 6).fill(Color.primary.opacity(0.03)))
                    .overlay(RoundedRectangle(cornerRadius: 6).strokeBorder(Color.primary.opacity(0.08)))
                }

                if canAddCustom {
                    HStack(spacing: 6) {
                        TextField(T("Folder path (e.g. ~/code/app)", "Путь к папке (например, ~/code/app)"), text: $customPath)
                            .textFieldStyle(.roundedBorder)
                            .onSubmit { addTypedPath() }
                        Button(T("Add", "Добавить")) { addTypedPath() }
                            .disabled(customPath.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty)
                        Button {
                            chooseFolders()
                        } label: {
                            Label(T("Choose…", "Выбрать…"), systemImage: "folder")
                        }
                    }
                    if let pathError {
                        Text(pathError).font(.caption).foregroundStyle(.red)
                    }
                }

                if selected.isEmpty {
                    Text(T("Select at least one project.", "Выберите хотя бы один проект."))
                        .font(.caption).foregroundStyle(.orange)
                }
            }

            if !blockedByParent.isEmpty {
                Text(T("Previously set projects blocked by parent (will be removed on save): ",
                       "Ранее заданные проекты, заблокированные родителем (будут убраны при сохранении): ")
                     + blockedByParent.joined(separator: ", "))
                    .font(.caption2).foregroundStyle(.orange)
            }

            Text(projectRestrictionHint(ru: Lang.ru))
                .font(.caption2).foregroundStyle(.secondary)
        }
    }

    private func addTypedPath() {
        let home = FileManager.default.homeDirectoryForCurrentUser.path
        guard let norm = normalizeInputProjectPath(customPath, home: home) else {
            pathError = T("Enter an absolute folder path (starting with / or ~/).",
                          "Укажите абсолютный путь к папке (начинается с / или ~/).")
            return
        }
        pathError = nil
        customPath = ""
        onAddCustomPath(norm)
    }

    private func chooseFolders() {
        let panel = NSOpenPanel()
        panel.canChooseFiles = false
        panel.canChooseDirectories = true
        panel.allowsMultipleSelection = true
        if panel.runModal() == .OK {
            pathError = nil
            for url in panel.urls {
                onAddCustomPath(url.standardizedFileURL.path)
            }
        }
    }
}

struct ChatSourcesPickerSection: View {
    var agentTitle: String
    @Binding var mode: ChatSourceEditMode
    @Binding var enabled: Set<String>
    var canUseDenylist: Bool
    var restrictingAncestor: String?
    var ancestorScope: AgentChatSourceScope
    var ancestorDenyAll: Bool
    var chatsServerDisabled: Bool

    var body: some View {
        VStack(alignment: .leading, spacing: 10) {
            Text(T("Visible chat sources", "Видимые источники чатов"))
                .font(.headline)

            if chatsServerDisabled {
                Text(T("The chats MCP server is currently turned off for this agent in the MCP servers tab.",
                       "MCP-сервер chats сейчас отключён для этого агента во вкладке «MCP-серверы»."))
                    .font(.caption)
                    .foregroundStyle(.orange)
            }

            if let anc = restrictingAncestor {
                Text(T("Limited by parent token \(anc): you can only narrow the visible sources further.",
                       "Ограничено родительским токеном \(anc): можно только дополнительно сузить видимые источники."))
                    .font(.caption)
                    .foregroundStyle(.secondary)
            }

            Picker("", selection: $mode) {
                if canUseDenylist {
                    Text(T("All except turned off", "Все, кроме выключенных")).tag(ChatSourceEditMode.denylist)
                }
                Text(T("Only selected", "Только выбранные")).tag(ChatSourceEditMode.allowlist)
            }
            .pickerStyle(.segmented)
            .labelsHidden()
            .disabled(!canUseDenylist || ancestorDenyAll)

            if ancestorDenyAll {
                Text(T("Parent has no allowed chat sources. Update the parent token first.",
                       "У родительского токена нет разрешённых источников чатов. Сначала обновите родителя."))
                    .font(.callout)
                    .foregroundStyle(.red)
            } else {
                VStack(alignment: .leading, spacing: 6) {
                    ForEach(knownChatSources) { src in
                        let allowedByParent = ancestorScope.allows(src.id)
                        let binding = Binding<Bool>(
                            get: { allowedByParent && enabled.contains(src.id) },
                            set: { on in
                                if on {
                                    enabled.insert(src.id)
                                } else {
                                    enabled.remove(src.id)
                                }
                            }
                        )
                        HStack {
                            Toggle(isOn: binding) {
                                HStack(spacing: 6) {
                                    Text(src.title)
                                    Text(src.id)
                                        .font(.caption.monospaced())
                                        .foregroundStyle(.secondary)
                                }
                            }
                            .toggleStyle(.switch)
                            .controlSize(.small)
                            .disabled(!allowedByParent)
                            .accessibilityLabel(chatSourceToggleAccessibilityLabel(agent: agentTitle, source: src.title, ru: Lang.ru))
                            Spacer()
                            if !allowedByParent, let anc = restrictingAncestor {
                                Text(T("blocked by \(anc)", "запрещено в \(anc)"))
                                    .font(.caption2)
                                    .foregroundStyle(.secondary)
                            }
                        }
                    }
                }
                .padding(10)
                .background(RoundedRectangle(cornerRadius: 8).fill(Color.primary.opacity(0.03)))

                if enabled.isEmpty {
                    Text(T("Keep at least one source enabled, or disable the chats server in the MCP servers tab to hide all chats.",
                           "Оставьте хотя бы один источник включённым, или отключите сервер chats во вкладке «MCP-серверы», чтобы скрыть все чаты."))
                        .font(.caption)
                        .foregroundStyle(.orange)
                }
            }

            Text(T("Restriction applies to the token — for example, to all sessions and profiles of Claude Code. In \"All except turned off\" mode, future chat sources stay visible.",
                   "Ограничение действует на токен — например, на все сессии и профили Claude Code. В режиме «Все, кроме выключенных» новые источники чатов будут видны автоматически."))
                .font(.caption)
                .foregroundStyle(.secondary)
        }
    }
}

struct AgentAccessSheet: View {
    private enum AccessTab: String, CaseIterable {
        case servers, projects, chatSources
    }

    @EnvironmentObject var store: Store
    @Environment(\.dismiss) private var dismiss
    var agent: AgentInfo

    @State private var tab: AccessTab = .servers
    @State private var archiveProjects: [ArchiveProjectSpec] = []
    @State private var loadingArchive = true
    @State private var archiveUnavailable = false
    @State private var restricted = false
    @State private var selected: [String] = []
    @State private var sourceMode: ChatSourceEditMode = .denylist
    @State private var enabledSources: Set<String> = Set(knownChatSources.map(\.id))
    @State private var initialized = false
    @State private var saving = false
    @State private var error: String?

    private var allSpecs: [AgentScopeSpec] { store.agents.map(\.scopeSpec) }
    private var integrationTitles: [(name: String, title: String)] { store.integrations.map { ($0.name, $0.title) } }
    private var currentAgent: AgentInfo { store.agents.first(where: { $0.id == agent.id }) ?? agent }
    private var isChild: Bool { !(currentAgent.parent ?? "").isEmpty }
    private var displayTitle: String { agentDisplayTitle(currentAgent.name, integrations: integrationTitles) }
    private var editorState: ProjectEditorState {
        buildProjectEditorState(for: currentAgent.scopeSpec, in: allSpecs, archiveProjects: archiveProjects)
    }
    private var sourceEditorState: ChatSourceEditorState {
        buildChatSourceEditorState(for: currentAgent.scopeSpec, in: allSpecs)
    }
    private var chatsServerDisabled: Bool {
        !effectiveServerAccess(scopes: currentAgent.scopes, server: "chats", toolNames: ["search", "list_threads", "get_thread", "list_projects", "resume", "status", "active"]).isAllowed
    }
    private var canSaveProjects: Bool {
        if saving || editorState.ancestorDenyAll { return false }
        return restricted ? !selected.isEmpty : editorState.canClear
    }
    private var canSaveChatSources: Bool {
        if saving || sourceEditorState.ancestorDenyAll { return false }
        return !enabledSources.isEmpty
    }

    var body: some View {
        let state = editorState
        let srcState = sourceEditorState
        VStack(alignment: .leading, spacing: 12) {
            Text(T("Access for \(displayTitle)", "Доступ для \(displayTitle)"))
                .font(.title3.bold())

            Picker("", selection: $tab) {
                Text(T("MCP servers", "MCP-серверы")).tag(AccessTab.servers)
                Text(T("Projects", "Проекты")).tag(AccessTab.projects)
                Text(T("Chat sources", "Источники чатов")).tag(AccessTab.chatSources)
            }
            .pickerStyle(.segmented)
            .labelsHidden()

            if tab == .servers {
                if isChild {
                    VStack(alignment: .leading, spacing: 8) {
                        Text(T("Child token MCP scopes are inherited from its parent.",
                               "Права дочернего токена на MCP-серверы наследуются от родителя."))
                            .font(.callout)
                        Text(agentEffectiveScopesSummary(currentAgent.scopeSpec, in: allSpecs, ru: Lang.ru))
                            .font(.caption).foregroundStyle(.secondary)
                            .textSelection(.enabled)
                    }
                    .padding(10)
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .background(RoundedRectangle(cornerRadius: 8).fill(Color.primary.opacity(0.03)))
                } else {
                    ScrollView {
                        AgentServerAccessSection(agent: currentAgent)
                    }
                    .frame(maxHeight: 380)
                }

                HStack {
                    Spacer()
                    Button(T("Done", "Готово")) { dismiss() }
                        .buttonStyle(.borderedProminent)
                }
            } else if tab == .projects {
                ProjectPickerSection(
                    restricted: $restricted,
                    selected: $selected,
                    candidates: state.candidates,
                    canClear: state.canClear,
                    canAddCustom: state.canAddCustom,
                    restrictingAncestor: state.restrictingAncestor,
                    ancestorDenyAll: state.ancestorDenyAll,
                    blockedByParent: state.blockedByParent,
                    loadingArchive: loadingArchive,
                    archiveUnavailable: archiveUnavailable,
                    onAddCustomPath: { path in
                        restricted = true
                        if !selected.contains(path) { selected.append(path) }
                    }
                )

                if let error {
                    Text(error).foregroundStyle(.red).font(.caption)
                }

                HStack {
                    Spacer()
                    Button(T("Cancel", "Отмена")) { dismiss() }
                        .disabled(saving)
                    Button(T("Save", "Сохранить")) { saveProjects() }
                        .buttonStyle(.borderedProminent)
                        .disabled(!canSaveProjects)
                }
            } else {
                ChatSourcesPickerSection(
                    agentTitle: displayTitle,
                    mode: $sourceMode,
                    enabled: $enabledSources,
                    canUseDenylist: srcState.canUseDenylist,
                    restrictingAncestor: srcState.restrictingAncestor,
                    ancestorScope: srcState.ancestorScope,
                    ancestorDenyAll: srcState.ancestorDenyAll,
                    chatsServerDisabled: chatsServerDisabled
                )

                if let error {
                    Text(error).foregroundStyle(.red).font(.caption)
                }

                HStack {
                    Spacer()
                    Button(T("Cancel", "Отмена")) { dismiss() }
                        .disabled(saving)
                    Button(T("Save", "Сохранить")) { saveChatSources() }
                        .buttonStyle(.borderedProminent)
                        .disabled(!canSaveChatSources)
                }
            }
        }
        .padding(20)
        .frame(width: 540)
        .onAppear {
            guard !initialized else { return }
            initialized = true
            if isChild { tab = .projects }
            let st = editorState
            restricted = st.initialRestricted
            selected = st.initialSelected
            let sst = sourceEditorState
            sourceMode = sst.initialMode
            enabledSources = sst.initialEnabled
        }
        .task {
            loadingArchive = true
            defer { loadingArchive = false }
            do {
                let list: [ChatProject] = try await API.shared.call("GET", "/api/chats/projects")
                archiveProjects = list.map { ArchiveProjectSpec(name: $0.name, path: $0.path, threads: $0.threads) }
                archiveUnavailable = false
            } catch {
                archiveProjects = []
                archiveUnavailable = true
            }
        }
    }

    private func saveProjects() {
        saving = true
        error = nil
        let payload = restricted ? selected : []
        Task {
            defer { saving = false }
            do {
                _ = try await store.updateAgentProjects(currentAgent.id, payload)
                dismiss()
            } catch {
                self.error = error.localizedDescription
            }
        }
    }

    private func saveChatSources() {
        saving = true
        error = nil
        let payload = buildChatSourceRules(
            mode: sourceMode,
            enabled: enabledSources,
            ancestor: sourceEditorState.ancestorScope
        )
        Task {
            defer { saving = false }
            do {
                _ = try await store.updateAgentChatSources(currentAgent.id, payload)
                dismiss()
            } catch {
                self.error = error.localizedDescription
            }
        }
    }
}

struct AddAgentSheet: View {
    @EnvironmentObject var store: Store
    @Environment(\.dismiss) private var dismiss
    @State private var name = ""
    @State private var scopes = "*"
    @State private var days = 30.0
    @State private var restrictProjects = false
    @State private var selectedProjects: [String] = []
    @State private var archiveProjects: [ArchiveProjectSpec] = []
    @State private var loadingArchive = true
    @State private var archiveUnavailable = false
    @State private var token: String?
    @State private var error: String?

    private var candidates: [ProjectCandidate] {
        let valid = validArchiveProjects(archiveProjects)
        let labels = shortProjectLabels(for: valid.map(\.path))
        return valid.map { arch in
            ProjectCandidate(
                path: arch.path,
                label: arch.name.isEmpty ? (labels[arch.path] ?? arch.path) : arch.name,
                threads: arch.threads,
                fromArchive: true
            )
        }
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 12) {
            Text(T("New agent token", "Новый токен агента")).font(.title3.bold())
            if let token {
                Text(T("Copy it now: it is shown once.", "Скопируйте сейчас: токен показывается один раз.")).foregroundStyle(.orange)
                Text(token).font(.system(.body, design: .monospaced)).textSelection(.enabled)
                Text("MCP: \(API.shared.mcpURL)\nAuthorization: Bearer <token>").font(.caption.monospaced()).foregroundStyle(.secondary)
                HStack {
                    Button(T("Copy", "Скопировать")) {
                        NSPasteboard.general.clearContents()
                        NSPasteboard.general.setString(token, forType: .string)
                    }
                    Spacer()
                    Button(T("Done", "Готово")) { dismiss() }.buttonStyle(.borderedProminent)
                }
            } else {
                TextField(T("Name", "Имя"), text: $name)
                TextField(T("Scopes: * or server, server:tool, comma-separated", "Права: * или сервер, сервер:инструмент через запятую"), text: $scopes)
                Stepper(T("Valid for \(Int(days)) days", "Действует \(Int(days)) дн."), value: $days, in: 1...365)
                Divider()
                ProjectPickerSection(
                    restricted: $restrictProjects,
                    selected: $selectedProjects,
                    candidates: candidates,
                    canClear: true,
                    canAddCustom: true,
                    restrictingAncestor: nil,
                    ancestorDenyAll: false,
                    blockedByParent: [],
                    loadingArchive: loadingArchive,
                    archiveUnavailable: archiveUnavailable,
                    onAddCustomPath: { path in
                        restrictProjects = true
                        if !selectedProjects.contains(path) { selectedProjects.append(path) }
                    }
                )
                if let error { Text(error).foregroundStyle(.red).font(.caption) }
                HStack {
                    Spacer()
                    Button(T("Cancel", "Отмена")) { dismiss() }
                    Button(T("Create", "Создать")) { create() }
                        .buttonStyle(.borderedProminent)
                        .disabled(name.isEmpty || (restrictProjects && selectedProjects.isEmpty))
                }
            }
        }
        .padding(20)
        .frame(width: 520)
        .task {
            loadingArchive = true
            defer { loadingArchive = false }
            do {
                let list: [ChatProject] = try await API.shared.call("GET", "/api/chats/projects")
                archiveProjects = list.map { ArchiveProjectSpec(name: $0.name, path: $0.path, threads: $0.threads) }
                archiveUnavailable = false
            } catch {
                archiveProjects = []
                archiveUnavailable = true
            }
        }
    }

    private func create() {
        let list = scopes.split(separator: ",").map { $0.trimmingCharacters(in: .whitespaces) }.filter { !$0.isEmpty }
        struct Body: Encodable { var name: String; var scopes: [String]; var projects: [String]?; var ttlHours: Double }
        let projectsPayload: [String]? = restrictProjects ? selectedProjects : nil
        Task {
            do {
                let r: NewAgent = try await API.shared.call(
                    "POST",
                    "/api/agents",
                    body: Body(name: name, scopes: list, projects: projectsPayload, ttlHours: days * 24)
                )
                token = r.token
                await store.refresh()
            } catch { self.error = error.localizedDescription }
        }
    }
}

// MARK: - Activity

struct ActivityView: View {
    @EnvironmentObject var store: Store
    @State private var filter = "all"

    var body: some View {
        Picker("", selection: $filter) {
            Text(T("All", "Все")).tag("all")
            Text(T("Tools", "Инструменты")).tag("tool")
            Text(T("Model requests", "Запросы к модели")).tag("proxy")
            Text(T("Approvals", "Подтверждения")).tag("approval")
            Text(T("Problems", "Проблемы")).tag("problems")
        }
        .pickerStyle(.segmented)
        Text(T("Only names, sizes and counts are logged, never values.", "В журнал пишутся только имена, размеры и счётчики, без значений."))
            .font(.caption).foregroundStyle(.secondary)
        if let err = store.status?.box.audit?.lastError, !err.isEmpty {
            Card {
                Label(T("Activity log write error", "Ошибка записи журнала активности"), systemImage: "exclamationmark.triangle")
                    .font(.callout.weight(.semibold)).foregroundStyle(.orange)
                Text(err).font(.caption).foregroundStyle(.secondary).textSelection(.enabled)
            }
        }
        Card {
            let list = store.activity.filter { e in
                switch filter {
                case "all": return true
                case "problems": return e.outcome != "ok" && e.outcome != "pending"
                default: return e.kind == filter
                }
            }
            if list.isEmpty { EmptyHint(symbol: "list.bullet", text: T("No events yet.", "Событий пока нет.")) }
            ForEach(list) { e in
                HStack(alignment: .firstTextBaseline, spacing: 10) {
                    eventDot(e.outcome)
                    Text(e.time.short).font(.caption.monospacedDigit()).foregroundStyle(.secondary).frame(width: 64, alignment: .leading)
                    VStack(alignment: .leading, spacing: 2) {
                        Text(title(e)).font(.callout)
                        if let d = detail(e) { Text(d).font(.caption).foregroundStyle(.secondary).lineLimit(2).textSelection(.enabled) }
                    }
                    Spacer()
                    Text(String(format: "%.0f ms", e.ms)).font(.caption.monospacedDigit()).foregroundStyle(.tertiary)
                }
            }
        }
    }

    private func title(_ e: Event) -> String {
        let who = e.agent.map { $0 + " · " } ?? ""
        switch e.kind {
        case "proxy": return who + (e.model ?? T("model request", "запрос к модели"))
        case "system": return T("Ithildin", "Ithildin") + (e.server.map { " · " + $0 } ?? "") + " · " + (e.tool ?? "")
        default: return who + "\(e.server ?? "").\(e.tool ?? "")"
        }
    }

    private func detail(_ e: Event) -> String? {
        var parts: [String] = []
        if let m = e.masked, !m.isEmpty {
            parts.append(T("masked: ", "замаскировано: ") + m.sorted { $0.key < $1.key }.map { "\($0.key) \($0.value)" }.joined(separator: ", "))
        }
        if e.outcome != "ok" { parts.append(e.outcome) }
        if let err = e.error, !err.isEmpty { parts.append(err) }
        return parts.isEmpty ? nil : parts.joined(separator: " · ")
    }
}

// MARK: - Masking playground

struct MaskingView: View {
    @EnvironmentObject var store: Store
    @State private var input = "Клиент Иванов Иван Иванович, паспорт 4509 123456, тел. +7 (916) 123-45-67, почта ivan.petrov@mail.ru.\nКлюч: sk-ant-api03-AbCdEfGhIjKlMnOpQrStUvWxYz0123456789"
    @State private var result: MaskResult?

    var body: some View {
        Text(T("Try what the model would see. The same value always gets the same placeholder.",
               "Проверьте, что увидит модель. Одно и то же значение всегда получает одну и ту же метку."))
            .foregroundStyle(.secondary)
        Card(title: T("Your text", "Ваш текст")) {
            TextEditor(text: $input).font(.system(.body, design: .monospaced)).frame(minHeight: 110)
            HStack {
                Spacer()
                Button(T("Mask", "Замаскировать")) {
                    let text = input
                    Task { result = try? await API.shared.call("POST", "/api/mask", body: ["text": text]) }
                }
                .buttonStyle(.borderedProminent)
                .keyboardShortcut(.return, modifiers: .command)
            }
        }
        if let r = result {
            Card(title: T("What leaves your Mac", "Что уходит с вашего Mac")) {
                Text(r.masked).font(.system(.body, design: .monospaced)).textSelection(.enabled)
                HStack {
                    Text((r.found ?? [:]).sorted { $0.key < $1.key }.map { "\($0.key) \($0.value)" }.joined(separator: " · "))
                    Spacer()
                    Text(String(format: "%.2f ms", r.ms)).monospacedDigit()
                }
                .font(.caption).foregroundStyle(.secondary)
            }
            Card(title: T("What you get back", "Что возвращается вам")) {
                Text(r.restored).font(.system(.body, design: .monospaced)).textSelection(.enabled)
                Text(T("Secrets stay as placeholders unless “Restore secrets in answers” is on.",
                       "Секреты остаются метками, если не включено «Восстанавливать секреты в ответах»."))
                    .font(.caption).foregroundStyle(.secondary)
            }
        }
    }
}

// MARK: - Settings

struct NotificationsCard: View {
    @State private var status: UNAuthorizationStatus?
    @State private var error: String?

    var body: some View {
        Card(title: T("Approval notifications", "Уведомления о подтверждениях")) {
            HStack {
                switch status {
                case .notDetermined:
                    Text(T("Not set up yet", "Ещё не настроены"))
                    Spacer()
                    Button(T("Turn on notifications", "Включить уведомления")) { Task { error = await Notifier.requestPermission(); await load() } }
                case .denied:
                    Text(T("Off", "Выключены")).foregroundStyle(.orange)
                    Spacer()
                    Button(T("Open System Settings", "Открыть Системные настройки")) { Notifier.openSystemSettings() }
                case nil:
                    Text("…")
                default:
                    Text(T("On", "Включены"))
                }
            }
            if let error {
                Label(T("macOS refused: \(error)", "macOS отказала: \(error)"), systemImage: "exclamationmark.triangle")
                    .font(.caption).foregroundStyle(.orange)
            }
            Text(T("When an agent waits for your approval, a notification lets you open the request or deny it.",
                   "Когда агент ждёт одобрения, уведомление позволяет открыть запрос или отклонить его."))
                .font(.caption).foregroundStyle(.secondary)
        }
        .task { await load() }
        // Picks up changes made in System Settings.
        .onReceive(NotificationCenter.default.publisher(for: NSApplication.didBecomeActiveNotification)) { _ in Task { await load() } }
    }

    private func load() async { status = await Notifier.status() }
}

struct SettingsView: View {
    @EnvironmentObject var store: Store
    @State private var draft: Settings?

    var body: some View {
        if let s = draft ?? store.settings {
            NotificationsCard()
            TelegramSettingsCard()
            Card(title: T("Masking", "Маскирование")) {
                Toggle(T("Mask personal data and secrets in model requests", "Маскировать ПД и секреты в запросах к модели"), isOn: bind(s, \.mask.enabled))
                Toggle(T("Restore secrets in answers (lets the agent use a key the model wrote)", "Восстанавливать секреты в ответах (агент сможет использовать ключ, который написала модель)"),
                       isOn: bind(s, \.mask.demaskSecrets))
                Text(T("Off by default: a prompt-injected command then carries a placeholder, not your key.",
                       "По умолчанию выключено: тогда команда из внедрённой инструкции получит метку, а не ваш ключ."))
                    .font(.caption).foregroundStyle(.secondary)
            }
            Card(title: T("If Ithildin is not running", "Если Ithildin не запущен")) {
                Picker(T("Agents with masking", "Агенты с маскированием"), selection: Binding(
                    get: { (draft ?? s).fallback ?? "block" },
                    set: { v in var d = draft ?? s; d.fallback = v; draft = d })) {
                    Text(T("Wait: no model calls until Ithildin is back", "Ждать: без Ithildin запросы к модели не уходят")).tag("block")
                    Text(T("Go direct, unmasked", "Работать напрямую, без маскирования")).tag("direct")
                }
                Text(T("“Go direct” switches masking off when Ithildin stops normally and back on when it starts. After a crash agents wait until launchd restarts it (seconds).",
                       "«Напрямую» выключает маскирование при штатной остановке Ithildin и включает при запуске. После сбоя агенты ждут, пока launchd перезапустит службу (секунды)."))
                    .font(.caption).foregroundStyle(.secondary)
            }
            ClaudeProfilesView()
            Card(title: "Tunlock") {
                Picker(T("When the exit is not verified", "Когда выход не подтверждён"), selection: bind(s, \.tunlockGate)) {
                    Text(T("Wait for Tunlock", "Ждать Tunlock")).tag("wait")
                    Text(T("Refuse at once", "Сразу отказывать")).tag("block")
                    Text(T("Ignore Tunlock", "Не учитывать Tunlock")).tag("off")
                }
                Text(T("“Wait” holds agent requests until Tunlock confirms the exit (up to 3 minutes), so agents see a pause, not an error. Without Tunlock, model requests wait out a lost network the same way. Ithildin only reads Tunlock's status and never turns it on or off.",
                       "«Ждать» задерживает запросы агентов, пока Tunlock не подтвердит выход (до 3 минут): агент видит паузу, а не ошибку. Без Tunlock запросы к модели так же пережидают пропавшую сеть. Ithildin только читает состояние Tunlock и никогда его не включает и не выключает."))
                    .font(.caption).foregroundStyle(.secondary)
            }
            UpdatesCard()
            Card(title: T("Service", "Служба")) {
                LabeledContent(T("Address", "Адрес"), value: s.listen)
                LabeledContent(T("Model API", "API модели"), value: s.upstream)
                LabeledContent(T("Vault", "Хранилище"), value: store.status?.box.vault ?? "—")
                HStack {
                    Button(T("Restart at login: install", "Запуск при входе: установить")) { Task { _ = await CLI.run(["install"], using: Paths.bundledCLI?.path); await store.refresh() } }
                    Button(T("Remove login item", "Убрать из автозапуска")) { Task { _ = await CLI.run(["uninstall"]); await store.refresh() } }
                }
            }
            if draft != nil && draft != store.settings {
                HStack {
                    Spacer()
                    Button(T("Revert", "Отменить")) { draft = nil }
                    Button(T("Save", "Сохранить")) {
                        let d = draft!
                        store.act { try await API.shared.send("PUT", "/api/settings", body: d) }
                        draft = nil
                    }
                    .buttonStyle(.borderedProminent)
                }
            }
        }
    }

    private func bind<V>(_ base: Settings, _ kp: WritableKeyPath<Settings, V>) -> Binding<V> {
        Binding(get: { (draft ?? base)[keyPath: kp] }, set: { v in
            var d = draft ?? base
            d[keyPath: kp] = v
            draft = d
        })
    }
}

struct IntegrationRow: View {
    @EnvironmentObject var store: Store
    var it: IntegrationInfo
    var accessSummary: UnifiedAccessSummary? = nil
    var onConfigureAccess: (() -> Void)? = nil

    var body: some View {
        HStack(alignment: .top, spacing: 12) {
            VStack(alignment: .leading, spacing: 6) {
                HStack(spacing: 8) {
                    Text(it.title).font(.body.weight(.semibold))
                    if !it.installed {
                        Text(T("not installed", "не установлен")).font(.caption).foregroundStyle(.secondary)
                    }
                }
                HStack(spacing: 6) {
                    chip(T("MCP and keys", "MCP и ключи"), it.enabled ? (it.mcp ? .on : .broken) : .off)
                    chip(T("Masking", "Маскирование"), !it.canMask ? .unavailable : (it.enabled ? (it.masking ? .on : .broken) : .off))
                    chip(T("Chat archive", "Архив чатов"), it.archive ? .on : .unavailable)
                }
                if let summary = accessSummary {
                    Text(summary.text)
                        .font(.caption)
                        .foregroundStyle(summary.isConflict ? Color.red : (summary.isRestricted ? Color.orange : Color.secondary))
                        .help(summary.tooltip)
                }
                if let e = it.error, !e.isEmpty {
                    Text(e).font(.caption).foregroundStyle(.red).textSelection(.enabled)
                } else if !it.canMask, it.installed, let n = it.maskingNote {
                    Text(maskNote(n)).font(.caption).foregroundStyle(.secondary)
                }
            }
            Spacer()
            HStack(spacing: 10) {
                if let onConfigureAccess {
                    Button {
                        onConfigureAccess()
                    } label: {
                        Label(T("Access", "Доступ"), systemImage: "slider.horizontal.3")
                    }
                    .controlSize(.small)
                    .disabled(!store.online)
                    .accessibilityLabel(T("Configure access for \(it.title)", "Настроить доступ для \(it.title)"))
                }
                Toggle("", isOn: Binding(get: { it.enabled }, set: { store.setIntegration(it.name, $0) }))
                    .toggleStyle(.switch)
                    .labelsHidden()
                    .disabled(!it.installed || store.busy)
            }
        }
        .padding(.vertical, 4)
    }

    enum ChipState { case on, off, broken, unavailable }

    private func chip(_ title: String, _ state: ChipState) -> some View {
        let (icon, color): (String, Color) = {
            switch state {
            case .on: return ("checkmark.circle.fill", .green)
            case .off: return ("circle", .secondary)
            case .broken: return ("exclamationmark.circle.fill", .orange)
            case .unavailable: return ("minus.circle", .secondary)
            }
        }()
        return Label(title, systemImage: icon)
            .font(.caption)
            .foregroundStyle(color)
            .padding(.horizontal, 7).padding(.vertical, 3)
            .background(Capsule().fill(color.opacity(0.1)))
    }

    private func maskNote(_ n: String) -> String {
        if !Lang.ru { return n }
        if n.contains("Cursor") { return "Трафик Cursor к модели идёт через серверы Cursor, локально его не замаскировать" }
        if n.contains("Codex") { return "Маскирование трафика Codex — в работе" }
        if n.contains("Qwen") { return "Маскирование трафика Qwen — в работе" }
        if n.contains("OpenCode") { return "Трафик OpenCode пока не маскируется: прокси понимает только API Anthropic" }
        if n.contains("DeepSeek") { return "Трафик DeepSeek Harness пока не маскируется: прокси понимает только API Anthropic" }
        if n.contains("Antigravity") { return "Трафик Antigravity пока не маскируется: прокси понимает только API Anthropic" }
        return n
    }
}
