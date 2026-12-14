import AppKit
import SwiftUI

// Shared instructions: one set of rules Ithildin hands to Claude Code (every
// account), Codex and Qwen Code. Only Ithildin's part of their files changes.

struct InstructionFile: Codable, Hashable {
    let kind: String
    let path: String
    var real: String?
    var size: Int?
    var count: Int?
    var shared: [String]?
}

struct InstructionTarget: Codable, Hashable {
    let agent: String
    let title: String
    var account: String?
    let files: [InstructionFile]
    let target: String
    let connected: Bool
}

struct InstructionAgent: Codable, Identifiable {
    let name: String
    let title: String
    let installed: Bool
    let enabled: Bool
    let targets: [InstructionTarget]
    var id: String { name }
}

struct InstructionsProposal: Codable, Equatable {
    let text: String
    let by: String
    var note: String?
    let time: Date
}

struct InstructionsVersion: Codable, Identifiable {
    let id: String
    let time: Date
    let text: String
}

struct InstructionsState: Codable {
    let text: String
    let agents: [InstructionAgent]
    let mcp: Bool
    var draft: InstructionsProposal?
    let history: [InstructionsVersion]
    var error: String?
}

struct InstructionsCard: View {
    @State private var state: InstructionsState?
    @State private var draft = ""
    @State private var error: String?
    @State private var busy = false

    var body: some View {
        Card(title: T("Shared instructions", "Общие инструкции")) {
            Text(T("One set of rules for every agent you turn on below. Ithildin adds it to the agent's global instructions as a separate part: a rules file of its own for Claude Code, a marked block for Codex and Qwen Code. The agent's own rules stay as they are; turning an agent off removes only Ithildin's part. Start a new session of the agent afterwards.",
                   "Один набор правил для агентов, включённых ниже. Ithildin добавляет его в глобальные инструкции агента отдельной частью: своим файлом правил у Claude Code, блоком с метками у Codex и Qwen Code. Собственные правила агента не меняются, а выключение убирает только часть Ithildin. После изменения начните новую сессию агента."))
                .font(.caption).foregroundStyle(.secondary)
            if let p = state?.draft { proposal(p) }
            TextEditor(text: $draft)
                .font(.system(.body, design: .monospaced))
                .frame(minHeight: 140)
                .overlay(RoundedRectangle(cornerRadius: 6).strokeBorder(Color.primary.opacity(0.1)))
                .accessibilityLabel(T("Shared instructions", "Общие инструкции"))
            HStack {
                Menu(T("Take from an agent", "Взять у агента")) {
                    ForEach(sources, id: \.file) { src in
                        Button(sourceTitle(src.file) + " — " + src.readers.joined(separator: ", ")) { take(src.file) }
                    }
                }
                .fixedSize()
                .disabled(sources.isEmpty)
                Menu(T("Earlier versions", "Прошлые версии")) {
                    ForEach(state?.history ?? []) { v in
                        Button(v.time.formatted(date: .abbreviated, time: .shortened)) { draft = v.text }
                    }
                }
                .fixedSize()
                .disabled(state?.history.isEmpty ?? true)
                .help(T("Puts an earlier version into the editor; save it to bring it back.",
                        "Подставляет прошлую версию в редактор; сохраните, чтобы вернуть её."))
                Spacer()
                Button(T("Save and apply", "Сохранить и применить")) {
                    run { try await API.shared.call("PUT", "/api/instructions", body: ["text": draft]) }
                }
                .disabled(busy || draft == state?.text)
            }
            if savedEmpty {
                Text(T("The set is empty. Write the rules and save them; agents you turn on get them then.",
                       "Набор пуст. Напишите правила и сохраните — включённые агенты получат их сразу после этого."))
                    .font(.caption).foregroundStyle(.secondary)
            }
            if let error {
                Text(error).font(.caption).foregroundStyle(.red).textSelection(.enabled)
            }
            ForEach(state?.agents ?? []) { a in
                Divider()
                agentRow(a)
            }
            Divider()
            mcpRow
        }
        .task { await load() }
    }

    private var mcpRow: some View {
        HStack(alignment: .top, spacing: 12) {
            VStack(alignment: .leading, spacing: 4) {
                Text(T("Every agent connected to Ithildin", "Все агенты, подключённые к Ithildin")).font(.body.weight(.semibold))
                Text(T("Also hands the rules to any agent connected to the MCP endpoint, in the instructions it gets at the start of a session. A long set is not sent whole: agents are told to read it with ithil__get_instructions. Agents turned on above get the rules only from their own files.",
                       "Отдаёт правила и любому агенту, подключённому к MCP-адресу, в инструкциях, которые он получает в начале сессии. Длинный набор целиком не отправляется: агенту говорят прочитать его через ithil__get_instructions. Агенты, включённые выше, получают правила только из своих файлов."))
                    .font(.caption).foregroundStyle(.secondary)
            }
            Spacer()
            Toggle("", isOn: Binding(get: { state?.mcp ?? false }, set: { on in
                run { try await API.shared.call("PUT", "/api/instructions/mcp", body: ["enabled": on]) }
            }))
            .toggleStyle(.switch)
            .labelsHidden()
            .accessibilityLabel(T("Shared instructions for every connected agent", "Общие инструкции для всех подключённых агентов"))
            .disabled(busy || state == nil)
        }
        .padding(.vertical, 4)
    }

    /// An agent's proposal: the difference with the saved set, and the
    /// user's choice. Nothing changes until Apply.
    private func proposal(_ p: InstructionsProposal) -> some View {
        VStack(alignment: .leading, spacing: 8) {
            Label(T("\(p.by) proposes new rules", "\(p.by) предлагает новые правила"), systemImage: "sparkles")
                .font(.body.weight(.semibold))
            if let note = p.note, !note.isEmpty {
                Text(note).font(.caption).textSelection(.enabled)
            }
            ScrollView {
                VStack(alignment: .leading, spacing: 0) {
                    ForEach(Array(diffLines(state?.text ?? "", p.text).enumerated()), id: \.offset) { _, row in
                        Text(row.mark + " " + row.line)
                            .foregroundStyle(row.mark == "+" ? .green : row.mark == "-" ? .red : .secondary)
                            .frame(maxWidth: .infinity, alignment: .leading)
                    }
                }
                .font(.system(.caption, design: .monospaced))
                .textSelection(.enabled)
            }
            .frame(maxHeight: 240)
            HStack {
                Spacer()
                Button(T("Discard", "Отклонить"), role: .destructive) {
                    run { try await API.shared.call("DELETE", "/api/instructions/draft") }
                }
                Button(T("Apply", "Применить")) {
                    run { try await API.shared.call("POST", "/api/instructions/draft/apply") }
                }
            }
            .disabled(busy)
        }
        .padding(10)
        .background(RoundedRectangle(cornerRadius: 8).fill(Color.accentColor.opacity(0.08)))
    }

    private func agentRow(_ a: InstructionAgent) -> some View {
        HStack(alignment: .top, spacing: 12) {
            VStack(alignment: .leading, spacing: 6) {
                HStack(spacing: 8) {
                    Text(a.title).font(.body.weight(.semibold))
                    if !a.installed {
                        Text(T("not installed", "не установлен")).font(.caption).foregroundStyle(.secondary)
                    }
                }
                ForEach(a.targets, id: \.self) { t in
                    VStack(alignment: .leading, spacing: 3) {
                        if let acc = t.account {
                            Text(acc).font(.caption.weight(.medium))
                        }
                        if a.enabled && savedEmpty {
                            Label(T("Gets the rules once you save them", "Получит правила после сохранения"), systemImage: "clock")
                                .font(.caption).foregroundStyle(.secondary)
                        } else if a.enabled {
                            Label(t.connected ? T("Connected", "Подключено") : T("Not connected yet", "Ещё не подключено"),
                                  systemImage: t.connected ? "checkmark.circle.fill" : "exclamationmark.circle.fill")
                                .font(.caption).foregroundStyle(t.connected ? .green : .orange)
                        }
                        if t.files.isEmpty {
                            Text(T("No global instructions", "Глобальных инструкций нет")).font(.caption).foregroundStyle(.secondary)
                        }
                        ForEach(t.files, id: \.self) { f in fileRow(f) }
                    }
                }
            }
            Spacer()
            Toggle("", isOn: Binding(get: { a.enabled }, set: { on in
                run { try await API.shared.call("POST", "/api/instructions/\(a.name)", body: ["enabled": on]) }
            }))
            .toggleStyle(.switch)
            .labelsHidden()
            .accessibilityLabel(T("Shared instructions for \(a.title)", "Общие инструкции для \(a.title)"))
            .disabled(!a.installed || busy)
        }
        .padding(.vertical, 4)
    }

    private func fileRow(_ f: InstructionFile) -> some View {
        HStack(spacing: 6) {
            Button {
                NSWorkspace.shared.activateFileViewerSelecting([URL(fileURLWithPath: f.path)])
            } label: {
                Text(f.path.replacingOccurrences(of: NSHomeDirectory(), with: "~")).lineLimit(1).truncationMode(.middle)
            }
            .buttonStyle(.link)
            .help(T("Show in Finder", "Показать в Finder"))
            Text(detail(f)).foregroundStyle(.secondary)
        }
        .font(.caption)
    }

    private func detail(_ f: InstructionFile) -> String {
        var parts: [String] = [kindTitle(f.kind)]
        if let n = f.count { parts.append(Lang.ru ? "\(n) \(ruForm(n, "элемент", "элемента", "элементов"))" : "\(n) \(enForm(n, "item", "items"))") }
        if let s = f.size { parts.append(ByteCountFormatter.string(fromByteCount: Int64(s), countStyle: .file)) }
        if let r = f.real { parts.append("→ " + r.replacingOccurrences(of: NSHomeDirectory(), with: "~")) }
        if let sh = f.shared, !sh.isEmpty { parts.append(T("also read by ", "читает и ") + sh.joined(separator: ", ")) }
        return parts.joined(separator: " · ")
    }

    private func kindTitle(_ k: String) -> String {
        switch k {
        case "instructions": return T("instructions", "инструкции")
        case "rules": return T("rules", "правила")
        case "skills": return T("skills", "навыки")
        case "commands": return T("commands", "команды")
        case "agents": return T("subagents", "субагенты")
        case "output-styles": return T("output styles", "стили ответа")
        case "prompts": return T("prompts", "промпты")
        default: return k
        }
    }

    /// A line diff: "-" removed, "+" added, " " kept.
    private func diffLines(_ old: String, _ new: String) -> [(mark: String, line: String)] {
        let a = old.components(separatedBy: "\n"), b = new.components(separatedBy: "\n")
        var removed = Set<Int>(), inserted = Set<Int>()
        for c in b.difference(from: a) {
            switch c {
            case .remove(let o, _, _): removed.insert(o)
            case .insert(let o, _, _): inserted.insert(o)
            }
        }
        var rows: [(String, String)] = [], i = 0, j = 0
        while i < a.count || j < b.count {
            if i < a.count, removed.contains(i) {
                rows.append(("-", a[i])); i += 1
            } else if j < b.count, inserted.contains(j) {
                rows.append(("+", b[j])); j += 1
            } else if i < a.count, j < b.count {
                rows.append((" ", a[i])); i += 1; j += 1
            } else {
                break
            }
        }
        return rows
    }

    private var savedEmpty: Bool {
        (state?.text ?? "").trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
    }

    /// Instructions files a draft can start from, once per real file, with
    /// every agent that reads it (several do through symlinks).
    private var sources: [(file: InstructionFile, readers: [String])] {
        var out: [(file: InstructionFile, readers: [String])] = []
        for a in state?.agents ?? [] {
            for t in a.targets {
                let who = t.account.map { "\(a.title) (\($0))" } ?? a.title
                for f in t.files where f.kind == "instructions" {
                    if let i = out.firstIndex(where: { ($0.file.real ?? $0.file.path) == (f.real ?? f.path) }) {
                        if !out[i].readers.contains(who) { out[i].readers.append(who) }
                    } else {
                        out.append((f, [who]))
                    }
                }
            }
        }
        return out
    }

    private func sourceTitle(_ f: InstructionFile) -> String {
        (f.real ?? f.path).replacingOccurrences(of: NSHomeDirectory(), with: "~")
    }

    /// Fills the editor from an agent's file, without Ithildin's own block.
    /// Nothing is saved until the user presses Save.
    private func take(_ f: InstructionFile) {
        guard var s = try? String(contentsOfFile: f.path, encoding: .utf8) else {
            error = T("Cannot read \(f.path)", "Не удалось прочитать \(f.path)")
            return
        }
        if let re = try? NSRegularExpression(pattern: "<!-- ithildin:begin[^\\n]*-->\\n[\\s\\S]*?<!-- ithildin:end -->", options: []) {
            s = re.stringByReplacingMatches(in: s, range: NSRange(s.startIndex..., in: s), withTemplate: "")
        }
        draft = s.trimmingCharacters(in: .whitespacesAndNewlines)
    }

    private func run(_ fn: @escaping () async throws -> InstructionsState) {
        Task {
            busy = true
            defer { busy = false }
            do {
                apply(try await fn())
            } catch {
                self.error = error.localizedDescription
                await load(keepError: true)
            }
        }
    }

    private func load(keepError: Bool = false) async {
        do {
            let s: InstructionsState = try await API.shared.call("GET", "/api/instructions")
            let saved = state?.text
            state = s
            if draft.isEmpty || draft == saved { draft = s.text }
            if !keepError { error = s.error }
        } catch {
            self.error = error.localizedDescription
        }
    }

    private func apply(_ s: InstructionsState) {
        state = s
        draft = s.text
        error = s.error
    }
}
