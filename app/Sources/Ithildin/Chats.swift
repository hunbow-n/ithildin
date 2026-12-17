import AppKit
import SwiftUI

// MARK: - Models

struct ChatProject: Codable, Identifiable, Hashable {
    var id: Int64
    var name: String
    var path: String
    var threads: Int
    var updatedMs: Int64
}

struct ChatThread: Codable, Identifiable, Hashable {
    var id: Int64
    var source: String
    var sourceId: String
    var title: String
    var cwd: String?
    var model: String?
    var createdMs: Int64
    var updatedMs: Int64
    var messages: Int
    var project: String?
    var resume: String?
}

struct ChatMessage: Codable, Identifiable, Hashable {
    var id: Int { seq }
    var seq: Int
    var role: String
    var kind: String
    var tsMs: Int64
    var model: String?
    var text: String
    var name: String?
}

struct ChatHit: Codable, Identifiable, Hashable {
    var id: String { "\(thread.id)-\(seq)" }
    var thread: ChatThread
    var seq: Int
    var role: String
    var tsMs: Int64
    var snippet: String
    var partial: Bool?
}

struct ChatImportReport: Decodable {
    let imported: [String: Int]
    let unchanged: Int
    let errors: [String]?
}

struct ChatImportButton: View {
    @EnvironmentObject var store: Store
    var didImport: () async -> Void = {}
    @State private var importing = false
    @State private var result: String?
    @State private var warning = false

    var body: some View {
        VStack(alignment: .leading, spacing: 6) {
            Button {
                Task { await run() }
            } label: {
                Label(importing ? T("Importing chats…", "Импортирую чаты…")
                    : T("Import chats from this Mac", "Импортировать чаты с компьютера"),
                    systemImage: "square.and.arrow.down")
            }
            .disabled(importing)
            Text("Claude Code · Codex · Qwen Code · OpenCode · DeepSeek Harness · Antigravity").font(.caption).foregroundStyle(.secondary)
            if let result {
                Text(result).font(.caption).foregroundStyle(warning ? Color.orange : Color.secondary)
                    .textSelection(.enabled)
            }
        }
        .frame(maxWidth: .infinity, alignment: .leading)
    }

    private func run() async {
        importing = true
        result = nil
        defer { importing = false }
        do {
            let report: ChatImportReport = try await API.shared.call("POST", "/api/chats/sync", timeout: 180)
            let count = chatAgents.reduce(0) { $0 + (report.imported[$1] ?? 0) }
            let errors = report.errors ?? []
            warning = !errors.isEmpty
            let summary = T("Imported: \(count). Already up to date: \(report.unchanged).",
                            "Импортировано: \(count). Уже в архиве: \(report.unchanged).")
            result = errors.isEmpty ? summary : summary + "\n" + errors.prefix(3).joined(separator: "\n")
            await didImport()
            await store.refresh()
        } catch {
            warning = true
            result = error.localizedDescription
        }
    }
}

struct ChatSearch: Codable { var hits: [ChatHit]; var ms: Double }
struct ThreadDetail: Codable { var thread: ChatThread; var resume: String; var messages: [ChatMessage] }

extension Int64 {
    var date: Date { Date(timeIntervalSince1970: Double(self) / 1000) }
}

func agentLabel(_ s: String) -> String {
    switch s {
    case "claude": return "Claude Code"
    case "codex": return "Codex"
    case "qwen": return "Qwen"
    case "opencode": return "OpenCode"
    case "dsh": return "DeepSeek Harness"
    case "antigravity": return "Antigravity"
    default: return s
    }
}

/// The agents the archive knows, in the order the filter shows them.
let chatAgents = ["claude", "codex", "qwen", "opencode", "dsh", "antigravity"]

func agentShortLabel(_ s: String) -> String {
    switch s {
    case "claude": return "Claude"
    case "codex": return "Codex"
    case "qwen": return "Qwen"
    case "opencode": return "OpenCode"
    case "dsh": return "DeepSeek"
    case "antigravity": return "Antigravity"
    default: return s
    }
}

func agentColor(_ s: String) -> Color {
    switch s {
    case "claude": return .orange
    case "codex": return .teal
    case "qwen": return .purple
    case "opencode": return .indigo
    case "dsh": return .blue
    case "antigravity": return .cyan
    default: return .gray
    }
}

/// A small agent badge for chat rows.
struct AgentTag: View {
    var source: String

    var body: some View {
        Text(agentShortLabel(source))
            .font(.caption2.weight(.semibold))
            .foregroundStyle(agentColor(source))
            .padding(.horizontal, 5).padding(.vertical, 1)
            .background(Capsule().fill(agentColor(source).opacity(0.15)))
            .fixedSize()
    }
}

/// A toggle chip for the agent filter.
struct FilterChip: View {
    var title: String
    var count: Int?
    var color: Color = .accentColor
    var on: Bool
    var action: () -> Void

    var body: some View {
        Button(action: action) {
            HStack(spacing: 3) {
                Text(title)
                if let count { Text("\(count)").foregroundStyle(on ? color.opacity(0.8) : Color.secondary.opacity(0.7)) }
            }
            .font(.caption.weight(on ? .semibold : .regular))
            .foregroundStyle(on ? color : .secondary)
            .padding(.horizontal, 7).padding(.vertical, 3)
            .background(Capsule().fill(on ? color.opacity(0.16) : Color.primary.opacity(0.05)))
            .contentShape(Capsule())
        }
        .buttonStyle(.plain)
    }
}

enum ChatLayout: String {
    case folders, flat
}

// MARK: - View

@MainActor
final class ChatsModel: ObservableObject {
    private static let layoutKey = "chatsLayout"
    private static let page = 200

    /// Folders (newest active first) or one list of every chat, newest first.
    @Published private(set) var layout: ChatLayout
    /// Only this agent's chats (claude, codex, qwen); nil for all.
    @Published private(set) var agent: String?
    @Published var flat: [ChatThread] = []
    @Published var flatHasMore = false
    private var flatLimit = ChatsModel.page
    @Published var projects: [ChatProject] = []
    @Published var threads: [Int64: [ChatThread]] = [:]
    @Published var expanded: Set<Int64> = []
    @Published var query = ""
    @Published var hits: [ChatHit]? = nil
    @Published var searchMs: Double = 0
    @Published var selected: ChatThread?
    @Published var detail: ThreadDetail?
    @Published var focusSeq: Int?
    @Published var showTools = false
    @Published var loading = false

    /// layout nil: the one the user picked last time.
    init(layout: ChatLayout? = nil) {
        self.layout = layout
            ?? UserDefaults.standard.string(forKey: Self.layoutKey).flatMap(ChatLayout.init(rawValue:))
            ?? .folders
    }

    private var sourceParam: String {
        agent.map { "source=" + ($0.addingPercentEncoding(withAllowedCharacters: .urlQueryAllowed) ?? $0) } ?? ""
    }

    private func path(_ base: String, _ params: String...) -> String {
        let q = (params + [sourceParam]).filter { !$0.isEmpty }.joined(separator: "&")
        return q.isEmpty ? base : base + "?" + q
    }

    func load() async {
        switch layout {
        case .folders:
            projects = (try? await API.shared.call("GET", path("/api/chats/projects"))) ?? projects
            if expanded.isEmpty, let first = projects.first { await toggle(first) }
        case .flat:
            await loadFlat()
        }
    }

    private func loadFlat() async {
        // One extra row tells whether there is more to show.
        guard let list: [ChatThread] = try? await API.shared.call("GET", path("/api/chats/threads", "limit=\(flatLimit + 1)")) else { return }
        flatHasMore = list.count > flatLimit
        flat = Array(list.prefix(flatLimit))
    }

    func showMore() async {
        flatLimit += Self.page
        await loadFlat()
    }

    func setLayout(_ l: ChatLayout) async {
        guard l != layout else { return }
        layout = l
        UserDefaults.standard.set(l.rawValue, forKey: Self.layoutKey)
        await load()
    }

    /// Filters the folders, the flat list and the search by agent.
    func setAgent(_ a: String?) async {
        guard a != agent else { return }
        agent = a
        projects = []
        threads = [:]
        expanded = []
        flat = []
        flatLimit = Self.page
        await load()
        if hits != nil { await search() }
    }

    func toggle(_ p: ChatProject) async {
        if expanded.contains(p.id) {
            expanded.remove(p.id)
            return
        }
        expanded.insert(p.id)
        if threads[p.id] == nil {
            threads[p.id] = (try? await API.shared.call("GET", path("/api/chats/threads", "project=\(p.id)", "limit=\(Self.page)"))) ?? []
        }
    }

    func search() async {
        let q = query.trimmingCharacters(in: .whitespaces)
        guard !q.isEmpty else { hits = nil; return }
        let enc = q.addingPercentEncoding(withAllowedCharacters: .urlQueryAllowed) ?? q
        if let r: ChatSearch = try? await API.shared.call("GET", path("/api/chats/search", "limit=30", "q=\(enc)")) {
            hits = r.hits
            searchMs = r.ms
        }
    }

    func open(_ t: ChatThread, seq: Int? = nil) async {
        selected = t
        focusSeq = seq
        loading = true
        defer { loading = false }
        detail = try? await API.shared.call("GET", "/api/chats/threads/\(t.id)?tools=\(showTools ? 1 : 0)")
    }

    func reloadAfterImport() async {
        threads = [:]
        let open = expanded
        expanded = []
        await load()
        guard layout == .folders else { return }
        for p in projects where open.contains(p.id) && !expanded.contains(p.id) { await toggle(p) }
    }
}

/// Opens Terminal with an interactive Ithildin command.
func continueInTerminal(_ cmd: String) {
    let url = FileManager.default.temporaryDirectory.appendingPathComponent("ithildin-resume-\(UUID().uuidString.prefix(8)).command")
    let script = "#!/bin/zsh -l\n\(cmd)\nexec zsh -l\n"
    do {
        try script.write(to: url, atomically: true, encoding: .utf8)
        try FileManager.default.setAttributes([.posixPermissions: 0o700], ofItemAtPath: url.path)
        NSWorkspace.shared.open(url)
    } catch {
        NSPasteboard.general.clearContents()
        NSPasteboard.general.setString(cmd, forType: .string)
    }
}

struct ChatsView: View {
    @EnvironmentObject var store: Store
    @StateObject private var m: ChatsModel

    init(model: ChatsModel? = nil) {
        _m = StateObject(wrappedValue: model ?? ChatsModel())
    }

    var body: some View {
        HStack(spacing: 0) {
            VStack(spacing: 0) {
                searchBar
                controls
                Divider()
                if let hits = m.hits {
                    hitList(hits)
                } else if m.layout == .folders {
                    projectList
                } else {
                    flatList
                }
                Divider()
                footer
            }
            .frame(width: 330)
            Divider()
            viewer.frame(maxWidth: .infinity, maxHeight: .infinity)
        }
        .task { if m.projects.isEmpty && m.flat.isEmpty { await m.load() } }
        .task {
            // The Chats section is rebuilt on every visit, so a thread picked on Overview is read once here.
            guard let id = MainSelection.shared.thread else { return }
            MainSelection.shared.thread = nil
            if let d: ThreadDetail = try? await API.shared.call("GET", "/api/chats/threads/\(id)?tools=0") { await m.open(d.thread) }
        }
    }

    private var searchBar: some View {
        HStack(spacing: 6) {
            Image(systemName: "magnifyingglass").foregroundStyle(.secondary)
            TextField(T("Search all chats", "Поиск по всем чатам"), text: $m.query)
                .textFieldStyle(.plain)
                .onSubmit { Task { await m.search() } }
            if m.hits != nil {
                Button { m.query = ""; m.hits = nil } label: {
                    Label(T("Clear search", "Очистить поиск"), systemImage: "xmark.circle.fill").labelStyle(.iconOnly)
                }
                .buttonStyle(.borderless).foregroundStyle(.secondary).help(T("Clear search", "Очистить поиск"))
            }
        }
        .padding(10)
    }

    /// The view switch and the agent filter.
    private var controls: some View {
        let counts = store.status?.box.chats?.bySource ?? [:]
        let agents = chatAgents.filter { counts.isEmpty || (counts[$0] ?? 0) > 0 }
        return HStack(spacing: 8) {
            Picker("", selection: Binding(get: { m.layout }, set: { l in Task { await m.setLayout(l) } })) {
                Image(systemName: "folder").help(T("By folder", "По папкам")).tag(ChatLayout.folders)
                Image(systemName: "list.bullet").help(T("All chats, newest first", "Все чаты, сначала новые")).tag(ChatLayout.flat)
            }
            .pickerStyle(.segmented).labelsHidden().fixedSize()
            ScrollView(.horizontal, showsIndicators: false) {
                HStack(spacing: 4) {
                    FilterChip(title: T("All", "Все"), on: m.agent == nil) { Task { await m.setAgent(nil) } }
                    ForEach(agents, id: \.self) { a in
                        FilterChip(title: agentShortLabel(a), count: counts[a], color: agentColor(a), on: m.agent == a) {
                            Task { await m.setAgent(m.agent == a ? nil : a) }
                        }
                    }
                }
            }
        }
        .padding(.horizontal, 10).padding(.bottom, 8)
    }

    private var emptyFilter: some View {
        Text(m.agent.map { T("No \(agentLabel($0)) chats yet.", "Чатов \(agentLabel($0)) пока нет.") }
             ?? T("No chats yet. Import them below.", "Чатов пока нет. Импортируйте их ниже."))
            .foregroundStyle(.secondary)
    }

    private var flatList: some View {
        List {
            if m.flat.isEmpty { emptyFilter }
            ForEach(m.flat) { t in threadRow(t, showFolder: true) }
            if m.flatHasMore {
                Button(T("Show more", "Показать ещё")) { Task { await m.showMore() } }
                    .buttonStyle(.link).font(.caption)
            }
        }
        .listStyle(.sidebar)
    }

    private var projectList: some View {
        List {
            if m.projects.isEmpty { emptyFilter }
            ForEach(m.projects) { p in
                Button { Task { await m.toggle(p) } } label: {
                    HStack(spacing: 6) {
                        Image(systemName: m.expanded.contains(p.id) ? "folder.fill" : "folder")
                            .foregroundStyle(.secondary)
                        Text(p.name).font(.body.weight(.medium)).lineLimit(1)
                        Spacer()
                        Text("\(p.threads)").font(.caption).foregroundStyle(.tertiary)
                    }
                    .contentShape(Rectangle())
                }
                .buttonStyle(.plain)
                if m.expanded.contains(p.id) {
                    ForEach(m.threads[p.id] ?? []) { t in
                        threadRow(t, showFolder: false).padding(.leading, 20)
                    }
                }
            }
        }
        .listStyle(.sidebar)
    }

    /// showFolder: in the flat list, the chat's folder, faint, after the agent tag.
    private func threadRow(_ t: ChatThread, showFolder: Bool) -> some View {
        Button { Task { await m.open(t) } } label: {
            VStack(alignment: .leading, spacing: 3) {
                Text(t.title).lineLimit(1)
                tags(source: t.source, project: showFolder ? t.project : nil, cwd: t.cwd, date: t.updatedMs)
            }
            .frame(maxWidth: .infinity, alignment: .leading)
            .padding(.vertical, 3).padding(.horizontal, 6)
            .background(RoundedRectangle(cornerRadius: 6).fill(m.selected?.id == t.id ? Color.accentColor.opacity(0.18) : .clear))
            .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
    }

    private func tags(source: String, project: String?, cwd: String?, date: Int64) -> some View {
        HStack(spacing: 5) {
            AgentTag(source: source)
            if let project, !project.isEmpty {
                Label(project, systemImage: "folder")
                    .labelStyle(.titleAndIcon)
                    .font(.caption)
                    .foregroundStyle(.secondary.opacity(0.6))
                    .lineLimit(1).truncationMode(.middle)
                    .help(cwd ?? project)
            }
            Spacer(minLength: 4)
            Text(date.date.short).font(.caption).foregroundStyle(.secondary).fixedSize()
        }
    }

    private func hitList(_ hits: [ChatHit]) -> some View {
        List {
            Text(T("\(hits.count) \(enForm(hits.count, "result", "results")) · \(String(format: "%.0f", m.searchMs)) ms", "Найдено: \(hits.count) · \(String(format: "%.0f", m.searchMs)) мс"))
                .font(.caption).foregroundStyle(.secondary)
            if hits.isEmpty {
                Text(T("Nothing found. Try other words or a synonym.", "Ничего не нашлось. Попробуйте другие слова или синоним."))
                    .foregroundStyle(.secondary)
            }
            ForEach(hits) { h in
                Button { Task { await m.open(h.thread, seq: h.seq) } } label: {
                    VStack(alignment: .leading, spacing: 4) {
                        Text(h.thread.title).font(.body.weight(.medium)).lineLimit(2)
                        tags(source: h.thread.source, project: h.thread.project, cwd: h.thread.cwd, date: h.tsMs)
                        Text(highlight(h.snippet)).font(.caption).lineLimit(4)
                        if h.partial == true {
                            Text(T("some words matched", "совпали не все слова")).font(.caption2).foregroundStyle(.orange)
                        }
                    }
                    .padding(.vertical, 4)
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .contentShape(Rectangle())
                }
                .buttonStyle(.plain)
            }
        }
        .listStyle(.sidebar)
    }

    private var footer: some View {
        VStack(alignment: .leading, spacing: 6) {
            ChatImportButton(didImport: { await m.reloadAfterImport() })
            if let c = store.status?.box.chats {
                Text(T("\(c.threads ?? 0) chats · \(c.projects ?? 0) projects",
                       "Чатов: \(c.threads ?? 0) · проектов: \(c.projects ?? 0)"))
                    .font(.caption).foregroundStyle(.secondary)
            }
        }
        .padding(8)
    }

    @ViewBuilder private var viewer: some View {
        if let d = m.detail, m.selected?.id == d.thread.id {
            VStack(alignment: .leading, spacing: 0) {
                VStack(alignment: .leading, spacing: 6) {
                    Text(d.thread.title).font(.title3.weight(.semibold)).lineLimit(2).textSelection(.enabled)
                    Text([agentLabel(d.thread.source), d.thread.model, d.thread.project, d.thread.cwd].compactMap { $0 }.filter { !$0.isEmpty }.joined(separator: " · "))
                        .font(.caption).foregroundStyle(.secondary).lineLimit(1).textSelection(.enabled)
                    HStack {
                        if d.thread.source == "dsh" && !d.resume.isEmpty {
                            // dsh sessions continue in the app; the daemon sends no command without it.
                            Button {
                                // dsh://open also shows a hidden window; sent only to this app.
                                if let app = NSWorkspace.shared.urlForApplication(withBundleIdentifier: "com.deepseek.dsh"),
                                   let url = URL(string: "dsh://open") {
                                    NSWorkspace.shared.open([url], withApplicationAt: app, configuration: NSWorkspace.OpenConfiguration())
                                }
                            } label: { Label(T("Open DeepSeek Harness", "Открыть DeepSeek Harness"), systemImage: "arrow.up.forward.app") }
                                .buttonStyle(.borderedProminent)
                                .help(T("Find this session in the app by its title", "Найдите сессию в приложении по названию"))
                        } else if !d.resume.isEmpty {
                            Button {
                                continueInTerminal(d.resume)
                            } label: { Label(T("Continue in Terminal", "Продолжить в Терминале"), systemImage: "terminal") }
                                .buttonStyle(.borderedProminent)
                            Button(T("Copy command", "Скопировать команду")) {
                                NSPasteboard.general.clearContents()
                                NSPasteboard.general.setString(d.resume, forType: .string)
                            }
                        } else {
                            Text(T("Archived copy", "Архивная копия")).foregroundStyle(.secondary)
                        }
                        Spacer()
                        Toggle(T("Tools", "Инструменты"), isOn: $m.showTools)
                            .toggleStyle(.switch).controlSize(.small)
                            .onChange(of: m.showTools) { _ in
                                if let t = m.selected { Task { await m.open(t, seq: m.focusSeq) } }
                            }
                    }
                }
                .padding(16)
                Divider()
                ScrollViewReader { proxy in
                    ScrollView {
                        LazyVStack(alignment: .leading, spacing: 12) {
                            ForEach(d.messages) { msg in
                                MessageRow(msg: msg, focused: msg.seq == m.focusSeq).id(msg.seq)
                            }
                        }
                        .padding(16)
                    }
                    .onAppear { scroll(proxy) }
                    .onChange(of: m.detail?.thread.id) { _ in scroll(proxy) }
                }
            }
        } else if m.loading {
            ProgressView().frame(maxWidth: .infinity, maxHeight: .infinity)
        } else {
            EmptyHint(symbol: "bubble.left.and.bubble.right",
                      text: T("Pick a chat on the left or search across every agent's history.\nAgents can search it too: chats__search over MCP.",
                              "Выберите чат слева или ищите по истории всех агентов.\nАгенты тоже могут искать: chats__search через MCP."))
                .frame(maxWidth: .infinity, maxHeight: .infinity)
        }
    }

    private func scroll(_ proxy: ScrollViewProxy) {
        guard let seq = m.focusSeq else { return }
        let target = m.detail?.messages.min(by: { abs($0.seq - seq) < abs($1.seq - seq) })?.seq ?? seq
        DispatchQueue.main.asyncAfter(deadline: .now() + 0.1) { proxy.scrollTo(target, anchor: .center) }
    }
}

/// Turns «word» markers from search snippets into bold text.
func highlight(_ s: String) -> AttributedString {
    var out = AttributedString()
    var rest = Substring(s)
    while let open = rest.firstIndex(of: "«"), let close = rest[open...].firstIndex(of: "»") {
        out += AttributedString(String(rest[..<open]))
        var hit = AttributedString(String(rest[rest.index(after: open)..<close]))
        hit.font = .caption.bold()
        hit.backgroundColor = Color.yellow.opacity(0.25)
        out += hit
        rest = rest[rest.index(after: close)...]
    }
    out += AttributedString(String(rest))
    return out
}

struct MessageRow: View {
    var msg: ChatMessage
    var focused: Bool
    @State private var expanded = false

    var body: some View {
        let isUser = msg.role == "user"
        let isTool = msg.kind == "tool_call" || msg.kind == "tool_output"
        VStack(alignment: .leading, spacing: 4) {
            HStack(spacing: 6) {
                Text(roleTitle).font(.caption.weight(.semibold)).foregroundStyle(isUser ? Color.accentColor : .secondary)
                if let n = msg.name, !n.isEmpty { Text(n).font(.caption.monospaced()).foregroundStyle(.secondary) }
                Spacer()
                Text(msg.tsMs.date.short).font(.caption2).foregroundStyle(.tertiary)
            }
            if msg.kind == "image" {
                Label(T("Image", "Изображение"), systemImage: "photo").foregroundStyle(.secondary)
            } else {
                let long = msg.text.count > 1800
                let shown = long && !expanded ? String(msg.text.prefix(1800)) + "…" : msg.text
                Text(isTool ? AttributedString(shown) : markdown(shown))
                    .font(isTool ? .system(.caption, design: .monospaced) : .body)
                    .foregroundStyle(isTool ? .secondary : .primary)
                    .textSelection(.enabled)
                if long {
                    Button(expanded ? T("Show less", "Свернуть") : T("Show all", "Показать полностью")) { expanded.toggle() }
                        .buttonStyle(.link).font(.caption)
                }
            }
        }
        .padding(10)
        .background(RoundedRectangle(cornerRadius: 8).fill(
            focused ? Color.yellow.opacity(0.16) : (isUser ? Color.accentColor.opacity(0.08) : Color.primary.opacity(isTool ? 0.03 : 0.0))))
    }

    private var roleTitle: String {
        switch (msg.role, msg.kind) {
        case ("user", _): return T("You", "Вы")
        case (_, "tool_call"): return T("Tool call", "Вызов инструмента")
        case (_, "tool_output"): return T("Tool output", "Результат инструмента")
        case ("assistant", _): return msg.model.map { $0.isEmpty ? T("Agent", "Агент") : $0 } ?? T("Agent", "Агент")
        default: return msg.role
        }
    }
}

/// Inline Markdown (bold, italics, code, links) with line breaks kept.
func markdown(_ s: String) -> AttributedString {
    (try? AttributedString(markdown: s, options: .init(interpretedSyntax: .inlineOnlyPreservingWhitespace))) ?? AttributedString(s)
}
