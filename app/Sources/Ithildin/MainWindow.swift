import AppKit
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
            Card(title: T("Now", "Сейчас")) {
                let active = store.sessions.filter { $0.state != "paused" }
                let paused = store.sessions.filter { $0.state == "paused" }
                if !active.isEmpty {
                    Text(T("Active", "Активна")).font(.caption.bold()).foregroundStyle(.secondary)
                    ForEach(active) { SessionRow(s: $0) }
                }
                if !paused.isEmpty {
                    Text(T("Paused", "На паузе")).font(.caption.bold()).foregroundStyle(.secondary)
                    ForEach(paused) { SessionRow(s: $0) }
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
                Text([agentLabel(s.source), s.profile, s.project].compactMap { $0 }.filter { !$0.isEmpty && $0 != head }.joined(separator: " · "))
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
            Text(s.last, format: Calendar.current.isDateInToday(s.last) ? .dateTime.hour().minute() : .dateTime.day().month().hour().minute())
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
        if s.state == "paused" { return T("paused", "на паузе") }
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
    @State private var deleting: ServerInfo?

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

struct SecretsView: View {
    @EnvironmentObject var store: Store
    @State private var adding = false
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
                        Text(s.name).font(.system(.body, design: .monospaced))
                        Text([s.usedBy.map { T("used by ", "используют: ") + $0.joined(separator: ", ") }, s.note].compactMap { $0 }.joined(separator: " · "))
                            .font(.caption).foregroundStyle(.secondary).lineLimit(1)
                    }
                    Spacer()
                    if let u = s.updated { Text(u.short).font(.caption).foregroundStyle(.tertiary) }
                    Button(role: .destructive) { deleting = s } label: {
                        Label(T("Delete key", "Удалить ключ"), systemImage: "trash").labelStyle(.iconOnly)
                    }
                    .buttonStyle(.borderless)
                    .help(T("Delete key", "Удалить ключ"))
                }
                if s.id != store.secrets.last?.id { Divider() }
            }
        }
        .sheet(isPresented: $adding) { AddSecretSheet().environmentObject(store) }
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

struct AddSecretSheet: View {
    @EnvironmentObject var store: Store
    @Environment(\.dismiss) private var dismiss
    @State private var name = ""
    @State private var value = ""
    @State private var note = ""

    var body: some View {
        VStack(alignment: .leading, spacing: 12) {
            Text(T("Add key", "Добавить ключ")).font(.title3.bold())
            TextField(T("Name, e.g. telegram/bot", "Имя, например telegram/bot"), text: $name)
            SecureField(T("Value", "Значение"), text: $value)
            TextField(T("Note (optional)", "Заметка (необязательно)"), text: $note)
            Text(T("For the Telegram connector use the name telegram/bot.", "Для коннектора Telegram используйте имя telegram/bot."))
                .font(.caption).foregroundStyle(.secondary)
            HStack {
                Spacer()
                Button(T("Cancel", "Отмена")) { dismiss() }
                Button(T("Save", "Сохранить")) {
                    let n = name, v = value, t = note
                    store.act { try await API.shared.send("PUT", "/api/secrets/\(n)", body: ["value": v, "note": t]) }
                    dismiss()
                }
                .buttonStyle(.borderedProminent)
                .disabled(name.isEmpty || value.isEmpty)
            }
        }
        .padding(20)
        .frame(width: 440)
    }
}

// MARK: - Agents

struct AgentsView: View {
    @EnvironmentObject var store: Store
    @State private var adding = false
    @State private var revoking: AgentInfo?

    var body: some View {
        Card(title: T("Agents that work through Ithildin", "Агенты, которые работают через Ithildin")) {
            Text(T("Turn an agent on and it gets everything: all MCP servers and keys, masking of its model traffic, and search across your chat archive. Start a new session of the agent afterwards.",
                   "Включите агента — и он получит всё: все MCP-серверы и ключи, маскирование трафика к модели и поиск по архиву чатов. После включения начните новую сессию агента."))
                .font(.caption).foregroundStyle(.secondary)
            ForEach(store.integrations) { it in
                IntegrationRow(it: it)
                if it.id != store.integrations.last?.id { Divider() }
            }
        }
        InstructionsCard()
        Text(T("Tokens", "Токены")).font(.headline).padding(.top, 6)
        HStack {
            Spacer()
            Button { adding = true } label: { Label(T("New token", "Новый токен"), systemImage: "plus") }
        }
        Card {
            if store.agents.isEmpty {
                EmptyHint(symbol: "person.crop.circle", text: T("No agents yet.", "Агентов пока нет."))
            }
            ForEach(store.agents) { a in
                HStack {
                    Image(systemName: "person.crop.circle").foregroundStyle(.secondary)
                    VStack(alignment: .leading, spacing: 2) {
                        Text(a.name).font(.body.weight(.medium))
                        Text(T("scopes: ", "права: ") + a.scopes.joined(separator: ", ")).font(.caption).foregroundStyle(.secondary)
                    }
                    Spacer()
                    if let e = a.expires, e.timeIntervalSince1970 > 0 {
                        Text((e < Date() ? T("expired ", "истёк ") : T("until ", "до ")) + e.short).font(.caption).foregroundStyle(e < Date() ? .red : .secondary)
                    }
                    Button(T("Revoke", "Отозвать"), role: .destructive) { revoking = a }
                    .controlSize(.small)
                }
                if a.id != store.agents.last?.id { Divider() }
            }
        }
        .sheet(isPresented: $adding) { AddAgentSheet().environmentObject(store) }
        .confirmationDialog(T("Revoke the token of \(revoking?.name ?? "")?", "Отозвать токен агента \(revoking?.name ?? "")?"),
                            isPresented: isSet($revoking), presenting: revoking) { a in
            Button(T("Revoke", "Отозвать"), role: .destructive) {
                store.act { try await API.shared.send("DELETE", "/api/agents/\(a.id)") }
            }
            Button(T("Cancel", "Отмена"), role: .cancel) {}
        } message: { _ in
            Text(T("The agent and every token it issued lose access. A new token will be needed to reconnect it.",
                   "Агент и все выпущенные им токены потеряют доступ. Чтобы подключить агента снова, понадобится новый токен."))
        }
    }
}

struct AddAgentSheet: View {
    @EnvironmentObject var store: Store
    @Environment(\.dismiss) private var dismiss
    @State private var name = ""
    @State private var scopes = "*"
    @State private var days = 30.0
    @State private var token: String?
    @State private var error: String?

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
                if let error { Text(error).foregroundStyle(.red).font(.caption) }
                HStack {
                    Spacer()
                    Button(T("Cancel", "Отмена")) { dismiss() }
                    Button(T("Create", "Создать")) { create() }.buttonStyle(.borderedProminent).disabled(name.isEmpty)
                }
            }
        }
        .padding(20)
        .frame(width: 480)
    }

    private func create() {
        let list = scopes.split(separator: ",").map { $0.trimmingCharacters(in: .whitespaces) }.filter { !$0.isEmpty }
        struct Body: Encodable { var name: String; var scopes: [String]; var ttlHours: Double }
        Task {
            do {
                let r: NewAgent = try await API.shared.call("POST", "/api/agents", body: Body(name: name, scopes: list, ttlHours: days * 24))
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
                if let e = it.error, !e.isEmpty {
                    Text(e).font(.caption).foregroundStyle(.red).textSelection(.enabled)
                } else if !it.canMask, it.installed, let n = it.maskingNote {
                    Text(maskNote(n)).font(.caption).foregroundStyle(.secondary)
                }
            }
            Spacer()
            Toggle("", isOn: Binding(get: { it.enabled }, set: { store.setIntegration(it.name, $0) }))
                .toggleStyle(.switch)
                .labelsHidden()
                .disabled(!it.installed || store.busy)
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
