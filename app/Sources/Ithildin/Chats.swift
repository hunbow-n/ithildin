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
    default: return s
    }
}

// MARK: - View

@MainActor
final class ChatsModel: ObservableObject {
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
    @Published var syncing = false

    func load() async {
        projects = (try? await API.shared.call("GET", "/api/chats/projects")) ?? projects
        if expanded.isEmpty, let first = projects.first { await toggle(first) }
    }

    func toggle(_ p: ChatProject) async {
        if expanded.contains(p.id) {
            expanded.remove(p.id)
            return
        }
        expanded.insert(p.id)
        if threads[p.id] == nil {
            threads[p.id] = (try? await API.shared.call("GET", "/api/chats/threads?project=\(p.id)&limit=200")) ?? []
        }
    }

    func search() async {
        let q = query.trimmingCharacters(in: .whitespaces)
        guard !q.isEmpty else { hits = nil; return }
        let enc = q.addingPercentEncoding(withAllowedCharacters: .urlQueryAllowed) ?? q
        if let r: ChatSearch = try? await API.shared.call("GET", "/api/chats/search?limit=30&q=\(enc)") {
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

    func sync() async {
        syncing = true
        defer { syncing = false }
        try? await API.shared.send("POST", "/api/chats/sync")
        threads = [:]
        let open = expanded
        expanded = []
        await load()
        for p in projects where open.contains(p.id) { await toggle(p) }
    }

    /// Opens Terminal with the resume command.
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
                Divider()
                if let hits = m.hits { hitList(hits) } else { projectList }
                Divider()
                footer
            }
            .frame(width: 330)
            Divider()
            viewer.frame(maxWidth: .infinity, maxHeight: .infinity)
        }
        .task { if m.projects.isEmpty { await m.load() } }
    }

    private var searchBar: some View {
        HStack(spacing: 6) {
            Image(systemName: "magnifyingglass").foregroundStyle(.secondary)
            TextField(T("Search all chats", "Поиск по всем чатам"), text: $m.query)
                .textFieldStyle(.plain)
                .onSubmit { Task { await m.search() } }
            if m.hits != nil {
                Button { m.query = ""; m.hits = nil } label: { Image(systemName: "xmark.circle.fill") }
                    .buttonStyle(.borderless).foregroundStyle(.secondary)
            }
        }
        .padding(10)
    }

    private var projectList: some View {
        List {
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
                        threadRow(t).padding(.leading, 20)
                    }
                }
            }
        }
        .listStyle(.sidebar)
    }

    private func threadRow(_ t: ChatThread) -> some View {
        Button { Task { await m.open(t) } } label: {
            VStack(alignment: .leading, spacing: 2) {
                Text(t.title).lineLimit(1)
                Text("\(agentLabel(t.source)) · \(t.updatedMs.date.short)").font(.caption).foregroundStyle(.secondary)
            }
            .frame(maxWidth: .infinity, alignment: .leading)
            .padding(.vertical, 3).padding(.horizontal, 6)
            .background(RoundedRectangle(cornerRadius: 6).fill(m.selected?.id == t.id ? Color.accentColor.opacity(0.18) : .clear))
            .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
    }

    private func hitList(_ hits: [ChatHit]) -> some View {
        List {
            Text(T("\(hits.count) results · \(String(format: "%.0f", m.searchMs)) ms", "Найдено: \(hits.count) · \(String(format: "%.0f", m.searchMs)) мс"))
                .font(.caption).foregroundStyle(.secondary)
            if hits.isEmpty {
                Text(T("Nothing found. Try other words or a synonym.", "Ничего не нашлось. Попробуйте другие слова или синоним."))
                    .foregroundStyle(.secondary)
            }
            ForEach(hits) { h in
                Button { Task { await m.open(h.thread, seq: h.seq) } } label: {
                    VStack(alignment: .leading, spacing: 4) {
                        Text(h.thread.title).font(.body.weight(.medium)).lineLimit(2)
                        Text("\(h.thread.project ?? "") · \(agentLabel(h.thread.source)) · \(h.tsMs.date.short)")
                            .font(.caption).foregroundStyle(.secondary)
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
        HStack {
            if let c = store.status?.box.chats {
                Text(T("\(c.threads ?? 0) chats · \(c.projects ?? 0) projects", "Чатов: \(c.threads ?? 0) · проектов: \(c.projects ?? 0)"))
                    .font(.caption).foregroundStyle(.secondary)
            }
            Spacer()
            Button {
                Task { await m.sync() }
            } label: {
                if m.syncing { ProgressView().controlSize(.small) } else { Image(systemName: "arrow.triangle.2.circlepath") }
            }
            .buttonStyle(.borderless)
            .help(T("Import new chats now", "Импортировать новые чаты сейчас"))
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
                        Button {
                            m.continueInTerminal(d.resume)
                        } label: { Label(T("Continue in Terminal", "Продолжить в Терминале"), systemImage: "terminal") }
                            .buttonStyle(.borderedProminent)
                        Button(T("Copy command", "Скопировать команду")) {
                            NSPasteboard.general.clearContents()
                            NSPasteboard.general.setString(d.resume, forType: .string)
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
