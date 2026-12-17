import AppKit
import SwiftUI
import UniformTypeIdentifiers

private struct ClaudeProfile: Codable, Identifiable {
    var id: String { name }
    var name: String
    var email: String
    var displayName: String? = nil
    var title: String { displayName ?? name }
    var tunlockConfig: String?
    var tunlockConfigText: String? = nil
    var useCurrent: Bool? = nil
    var active: Bool? = nil
}

/// What one Claude config holds that a user may carry to another account.
private struct PortableSummary: Decodable {
    let instructions: Bool
    let rules, skills, agents, commands, memory: Int
    let outputStyles, chats: Int

    var isEmpty: Bool { PortableItem.allCases.allSatisfy { count($0) == 0 } }

    func count(_ item: PortableItem) -> Int {
        switch item {
        case .instructions: instructions ? 1 : 0
        case .rules: rules
        case .memory: memory
        case .skills: skills
        case .agents: agents
        case .commands: commands
        case .outputStyles: outputStyles
        case .chats: chats
        }
    }

    var text: String {
        var parts: [String] = []
        if instructions { parts.append(T("global rules", "глобальные правила")) }
        if rules > 0 { parts.append(T("rules: \(rules)", "правила: \(rules)")) }
        if memory > 0 { parts.append(T("memory: \(memory)", "память: \(memory)")) }
        if skills > 0 { parts.append("skills: \(skills)") }
        if agents > 0 { parts.append(T("agents: \(agents)", "агенты: \(agents)")) }
        if commands > 0 { parts.append(T("commands: \(commands)", "команды: \(commands)")) }
        if outputStyles > 0 { parts.append(T("output styles: \(outputStyles)", "стили ответа: \(outputStyles)")) }
        if chats > 0 { parts.append(T("chats: \(chats)", "чаты: \(chats)")) }
        return parts.isEmpty ? T("empty", "пусто") : parts.joined(separator: " · ")
    }
}

/// One part of a Claude config that can be exported on its own.
private enum PortableItem: String, CaseIterable, Identifiable {
    case instructions, rules, memory, skills, agents, commands
    case outputStyles = "output-styles"
    case chats

    var id: String { rawValue }

    /// Chats are exported only when asked for.
    static let defaults = Set(allCases.filter { $0 != .chats })

    var title: String {
        switch self {
        case .instructions: T("Global rules (CLAUDE.md)", "Глобальные правила (CLAUDE.md)")
        case .rules: T("Rules folder (rules/)", "Папка правил (rules/)")
        case .memory: T("Project memory", "Память по проектам")
        case .skills: "Skills"
        case .agents: T("Agents", "Агенты")
        case .commands: T("Slash commands", "Слэш-команды")
        case .outputStyles: T("Output styles", "Стили ответа")
        case .chats: T("Chats (sessions for --resume)", "Чаты (сессии для --resume)")
        }
    }
}

private struct CopyRequest: Encodable {
    let from: String
    let items: [String]
}

private struct ConfigSource: Decodable, Identifiable {
    let id: String
    let title: String
    let profile: Bool
    let saved: Date?
    let summary: PortableSummary

    var displayTitle: String {
        guard !profile else { return title }
        let base = T("Claude Code before accounts", "Claude Code до разделения на аккаунты")
        guard let saved else { return base }
        return base + T(", saved ", ", копия от ") + saved.formatted(date: .abbreviated, time: .shortened)
    }
}

private struct CopyReport: Decodable {
    let copied: Int
    let unchanged: Int
    let kept: [String]?
    let merged: [String]?
}

struct ClaudeProfilesView: View {
    @State private var showingAccounts = false

    var body: some View {
        Card(title: "Claude Code") {
            Button {
                showingAccounts = true
            } label: {
                Label(T("Switch Claude account", "Переключить аккаунт Claude"), systemImage: "person.crop.circle")
            }
        }
        .sheet(isPresented: $showingAccounts) {
            ClaudeAccountsSheet()
        }
    }
}

private struct ClaudeAccountsSheet: View {
    private enum Page { case accounts, add, restore, rules }
    private struct RecoveryStatus: Decodable { let available: Bool }
    private struct StatusLine: Codable { let enabled: Bool }
    private struct NetworkStatus: Decodable {
        let configuredProfiles: [String]
        let verdict: String
    }

    @Environment(\.dismiss) private var dismiss
    @State private var page: Page = .accounts
    @State private var profiles: [ClaudeProfile] = []
    @State private var selected = ""
    @State private var loading = true
    @State private var recoveryAvailable = false
    @State private var recoveryError = false
    @State private var error: String?
    @State private var network: NetworkStatus?
    @State private var confirmingSwitch = false
    @State private var renaming = false
    @State private var titleDraft = ""
    @State private var sources: [ConfigSource] = []
    @State private var copyFrom = ""
    @State private var copying = false
    @State private var copyResult: String?
    @State private var copyItems = PortableItem.defaults
    @State private var statusLine: Bool?

    var body: some View {
        Group {
            switch page {
            case .accounts: accountPicker
            case .add:
                ClaudeAccountForm(cancel: { page = .accounts }) { profile in
                    profiles.removeAll { $0.id == profile.id }
                    profiles.append(profile)
                    sortProfiles()
                    selected = profile.id
                    page = .accounts
                }
            case .restore: restoreOptions
            case .rules: rulesOptions
            }
        }
        .padding(24)
        .frame(width: 520)
        .task { await load() }
        .alert(T("Switch Claude account?", "Переключить аккаунт Claude?"), isPresented: $confirmingSwitch) {
            Button(T("Reinstall and switch", "Переустановить и переключить"), role: .destructive) {
                run("use", argument: selected, reinstall: true)
            }
            Button(T("Switch only", "Только переключить")) { run("use", argument: selected) }
            Button(T("Cancel", "Отмена"), role: .cancel) {}
        } message: {
            Text(T("With reinstall, Ithildin saves sessions, removes Claude Desktop and the CLI, and installs the CLI after Tunlock verifies the selected connection.",
                   "При переустановке Ithildin сохранит сессии, удалит Claude Desktop и CLI, затем установит CLI. Удаление начнется после подтверждения выбранного выхода Tunlock."))
        }
        .alert(T("Rename account", "Переименовать аккаунт"), isPresented: $renaming) {
            TextField(T("Account name", "Название аккаунта"), text: $titleDraft)
            Button(T("Save", "Сохранить")) { Task { await rename() } }
            Button(T("Cancel", "Отмена"), role: .cancel) {}
        }
    }

    private var accountPicker: some View {
        VStack(alignment: .leading, spacing: 16) {
            Text(T("Claude accounts", "Аккаунты Claude")).font(.title2.weight(.semibold))
            if loading {
                ProgressView().controlSize(.small)
                    .accessibilityLabel(T("Loading accounts", "Загружаю аккаунты"))
            } else if let error, profiles.isEmpty {
                VStack(alignment: .leading, spacing: 8) {
                    Text(error).font(.callout).foregroundStyle(.secondary)
                    Button(T("Retry", "Повторить")) { Task { await load() } }
                }
            } else if profiles.isEmpty {
                Text(T("Add an account and choose which Tunlock connection it should use.",
                       "Добавь аккаунт и выбери, какое подключение Tunlock использовать."))
                    .foregroundStyle(.secondary)
            } else {
                ScrollView {
                    VStack(alignment: .leading, spacing: 6) {
                        ForEach(profiles) { profile in
                            Button {
                                selected = profile.id
                            } label: {
                                HStack(spacing: 10) {
                                    Image(systemName: selected == profile.id ? "largecircle.fill.circle" : "circle")
                                        .foregroundStyle(selected == profile.id ? Color.accentColor : Color.secondary)
                                    VStack(alignment: .leading, spacing: 2) {
                                        Text(profile.title).fontWeight(.medium)
                                        Text(profile.email).font(.caption).foregroundStyle(.secondary)
                                    }
                                    Spacer(minLength: 0)
                                    if profile.active == true {
                                        Label(T("Active", "Активен"), systemImage: "circle.fill")
                                            .font(.caption)
                                            .foregroundStyle(.green)
                                    }
                                    // The green dot already marks the live account; only
                                    // flag a Tunlock config that is installed but not running.
                                    if network?.configuredProfiles.contains(profile.id) == true,
                                       network?.verdict != "protected" {
                                        Text(T("Configuration installed", "Конфиг установлен"))
                                            .font(.caption).foregroundStyle(.secondary)
                                    }
                                }
                                .padding(.horizontal, 10)
                                .padding(.vertical, 7)
                                .contentShape(Rectangle())
                                .background(selected == profile.id ? Color.accentColor.opacity(0.10) : .clear,
                                            in: RoundedRectangle(cornerRadius: 6))
                            }
                            .buttonStyle(.plain)
                            .accessibilityAddTraits(selected == profile.id ? .isSelected : [])
                        }
                    }
                }
                .frame(height: min(CGFloat(profiles.count) * 50, 206))
            }

            if let error, !profiles.isEmpty {
                Text(error).font(.callout).foregroundStyle(.red)
            }

            HStack {
                Button {
                    page = .add
                } label: { Label(T("Add account", "Добавить аккаунт"), systemImage: "plus") }
                if let profile = profiles.first(where: { $0.id == selected }) {
                    Button(T("Rename", "Переименовать")) {
                        titleDraft = profile.title
                        renaming = true
                    }
                }
                Spacer()
                Button(T("Cancel", "Отмена")) { dismiss() }
                    .keyboardShortcut(.cancelAction)
                if !profiles.isEmpty {
                    Button(T("Switch", "Переключить")) {
                        confirmingSwitch = true
                    }
                    .buttonStyle(.borderedProminent)
                    .keyboardShortcut(.defaultAction)
                    .disabled(loading || selected.isEmpty)
                }
            }

            Divider()
            statusLineToggle
            rulesHint
            Button(T("Restore sessions", "Восстановить сессии")) { page = .restore }
                .buttonStyle(.link)
                .disabled(!recoveryAvailable)
            if !recoveryAvailable && !loading {
                Text(recoveryError
                     ? T("Could not check whether a session backup exists.", "Не удалось проверить наличие копии сессий.")
                     : T("No session backup yet. It is created during a Claude reinstall. Archived chats are available in Ithildin.",
                         "Копия сессий появится после переустановки Claude. Старые чаты доступны в Ithildin."))
                    .font(.caption).foregroundStyle(.secondary)
            }
        }
    }

    /// Ithildin's status line in every account; on unless the user turns it off.
    @ViewBuilder private var statusLineToggle: some View {
        if let statusLine {
            VStack(alignment: .leading, spacing: 4) {
                Toggle(T("Status line with limits and context", "Строка состояния с лимитами и контекстом"), isOn: Binding(
                    get: { statusLine },
                    set: { on in Task { await setStatusLine(on) } }
                ))
                .toggleStyle(.checkbox)
                Text(T("Shows the model, effort, what is left of the 5-hour and weekly limits, tokens and context use in the Claude CLI. Applied to every account and on each switch; your own status line is kept.",
                       "Показывает в Claude CLI модель, effort, остаток 5-часового и недельного лимитов, токены и заполнение контекста. Ставится во все аккаунты и при каждом переключении; свою строку состояния Ithildin не трогает."))
                    .font(.caption).foregroundStyle(.secondary)
                    .fixedSize(horizontal: false, vertical: true)
            }
        }
    }

    private func setStatusLine(_ on: Bool) async {
        let previous = statusLine
        statusLine = on
        do {
            let r: StatusLine = try await API.shared.call("PUT", "/api/claude-statusline", body: StatusLine(enabled: on))
            statusLine = r.enabled
            error = nil
        } catch {
            statusLine = previous
            self.error = error.localizedDescription
        }
    }

    private var selectedSource: ConfigSource? { sources.first { $0.id == selected } }
    private var copySources: [ConfigSource] { sources.filter { $0.id != selected && !$0.summary.isEmpty } }

    /// Each account keeps its own rules; copying is offered, never done on its own.
    @ViewBuilder private var rulesHint: some View {
        if let target = selectedSource {
            VStack(alignment: .leading, spacing: 4) {
                Button(T("Export…", "Экспорт…")) {
                    copyFrom = copySources.first?.id ?? ""
                    copyResult = nil
                    copyItems = PortableItem.defaults
                    page = .rules
                }
                .buttonStyle(.link)
                .disabled(copySources.isEmpty)
                Text(target.summary.isEmpty && !copySources.isEmpty
                     ? T("\(target.title) has no rules or memory of its own yet. You can copy them from another account.",
                         "У аккаунта \(target.title) пока нет своих правил и памяти. Можно перенести их из другого аккаунта.")
                     : T("\(target.title): \(target.summary.text)", "\(target.title): \(target.summary.text)"))
                    .font(.caption).foregroundStyle(.secondary)
            }
        }
    }

    private var rulesOptions: some View {
        VStack(alignment: .leading, spacing: 14) {
            Text(T("Export", "Экспорт")).font(.title2.weight(.semibold))
            Text(T("Each account keeps its own global rules (CLAUDE.md), memory, skills and chats. Export adds the missing files of the checked parts: existing ones stay as they are, sign-in and settings are never copied.",
                   "У каждого аккаунта свои глобальные правила (CLAUDE.md), память, skills и чаты. Экспорт добавит недостающие файлы отмеченных частей: существующие не перезапишутся, вход и настройки не переносятся."))
                .foregroundStyle(.secondary)
                .fixedSize(horizontal: false, vertical: true)
            if let target = selectedSource {
                Text(T("To \(target.displayTitle): \(target.summary.text)", "В \(target.displayTitle): \(target.summary.text)"))
                    .font(.callout.weight(.medium))
            }
            Text(T("Copy from", "Откуда")).font(.callout.weight(.medium))
            VStack(alignment: .leading, spacing: 6) {
                ForEach(copySources) { source in
                    Button { copyFrom = source.id } label: {
                        HStack(alignment: .top, spacing: 10) {
                            Image(systemName: copyFrom == source.id ? "largecircle.fill.circle" : "circle")
                                .foregroundStyle(copyFrom == source.id ? Color.accentColor : Color.secondary)
                            VStack(alignment: .leading, spacing: 2) {
                                Text(source.displayTitle).fontWeight(.medium)
                                Text(source.summary.text).font(.caption).foregroundStyle(.secondary)
                            }
                            Spacer(minLength: 0)
                        }
                        .contentShape(Rectangle())
                    }
                    .buttonStyle(.plain)
                    .accessibilityAddTraits(copyFrom == source.id ? .isSelected : [])
                }
            }
            Text(T("What to export", "Что переносить")).font(.callout.weight(.medium))
            VStack(alignment: .leading, spacing: 4) {
                ForEach(PortableItem.allCases) { item in
                    let count = copySource?.summary.count(item) ?? 0
                    Toggle(isOn: Binding(
                        get: { copyItems.contains(item) && count > 0 },
                        set: { on in if on { copyItems.insert(item) } else { copyItems.remove(item) } }
                    )) {
                        HStack(spacing: 6) {
                            Text(item.title)
                            Text(count > 0 ? "\(count)" : T("none", "нет"))
                                .font(.caption).foregroundStyle(.secondary)
                        }
                    }
                    .toggleStyle(.checkbox)
                    .disabled(count == 0)
                }
            }
            if let copyResult {
                Text(copyResult).font(.callout).foregroundStyle(.secondary).textSelection(.enabled)
            }
            if let error { Text(error).font(.callout).foregroundStyle(.red) }
            HStack {
                Spacer()
                Button(T("Back", "Назад")) { page = .accounts }.keyboardShortcut(.cancelAction)
                Button(copying ? T("Exporting…", "Переношу…") : T("Export", "Экспортировать")) { Task { await copyRules() } }
                    .buttonStyle(.borderedProminent)
                    .disabled(copying || copyFrom.isEmpty || chosenItems.isEmpty)
            }
        }
    }

    private var copySource: ConfigSource? { sources.first { $0.id == copyFrom } }

    /// Checked parts the chosen source actually has.
    private var chosenItems: [String] {
        PortableItem.allCases
            .filter { copyItems.contains($0) && (copySource?.summary.count($0) ?? 0) > 0 }
            .map(\.rawValue)
    }

    private func copyRules() async {
        copying = true
        defer { copying = false }
        do {
            let r: CopyReport = try await API.shared.call(
                "POST", "/api/claude-profiles/\(selected)/copy-config",
                body: CopyRequest(from: copyFrom, items: chosenItems))
            let kept = r.kept ?? []
            var text = T("Copied: \(r.copied). Already there: \(r.unchanged).", "Скопировано: \(r.copied). Уже были: \(r.unchanged).")
            if !kept.isEmpty {
                text += "\n" + T("Kept the account's own version of: ", "Оставлены свои версии: ") + kept.prefix(5).joined(separator: ", ")
                    + (kept.count > 5 ? "…" : "")
            }
            if let merged = r.merged, !merged.isEmpty {
                text += "\n" + T("Added missing entries to \(merged.count) \(enForm(merged.count, "memory index", "memory indexes")) (MEMORY.md).",
                                  "Дописаны недостающие строки в оглавления памяти (MEMORY.md): \(merged.count).")
            }
            copyResult = text
            error = nil
            sources = (try? await API.shared.call("GET", "/api/claude-profiles/config/sources")) ?? sources
        } catch { self.error = error.localizedDescription }
    }

    private var restoreOptions: some View {
        VStack(alignment: .leading, spacing: 14) {
            Text(T("Restore Claude sessions", "Восстановить сессии Claude")).font(.title2.weight(.semibold))
            Text(T("Old chats are already available in Ithildin. Restore a session only to continue it with /resume. Existing files are preserved.",
                   "Старые чаты уже доступны в Ithildin. Восстанови сессии, только если хочешь продолжить их через /resume. Существующие файлы сохранятся."))
                .foregroundStyle(.secondary)
            Button(T("Restore to ~/.claude", "Восстановить в ~/.claude")) { run("restore") }
            if let profile = profiles.first(where: { $0.id == selected }) {
                Button(T("Restore to \(profile.title)", "Восстановить в профиль \(profile.title)")) {
                    run("restore", argument: profile.id)
                }
            }
            HStack {
                Spacer()
                Button(T("Back", "Назад")) { page = .accounts }.keyboardShortcut(.cancelAction)
            }
        }
    }

    private func load() async {
        loading = true
        defer { loading = false }
        do {
            profiles = try await API.shared.call("GET", "/api/claude-profiles")
            sortProfiles()
            if !profiles.contains(where: { $0.id == selected }) {
                selected = profiles.first(where: { $0.active == true })?.id ?? profiles.first?.id ?? ""
            }
            error = nil
        } catch { self.error = error.localizedDescription }
        do {
            let recovery: RecoveryStatus = try await API.shared.call("GET", "/api/claude-profiles/recovery/status")
            recoveryAvailable = recovery.available
            recoveryError = false
        } catch {
            recoveryAvailable = false
            recoveryError = true
        }
        network = try? await API.shared.call("GET", "/api/claude-profiles/network/status")
        sources = (try? await API.shared.call("GET", "/api/claude-profiles/config/sources")) ?? []
        statusLine = (try? await API.shared.call("GET", "/api/claude-statusline") as StatusLine)?.enabled
    }

    private func sortProfiles() {
        profiles.sort { $0.title.localizedStandardCompare($1.title) == .orderedAscending }
    }

    private func rename() async {
        let name = selected
        let title = titleDraft.trimmingCharacters(in: .whitespacesAndNewlines)
        do {
            let updated: ClaudeProfile = try await API.shared.call(
                "PATCH", "/api/claude-profiles/\(name)", body: ["display_name": title])
            if let index = profiles.firstIndex(where: { $0.id == updated.id }) {
                profiles[index] = updated
                sortProfiles()
            }
            error = nil
        } catch { self.error = error.localizedDescription }
    }

    private func run(_ action: String, argument: String? = nil, reinstall: Bool = false) {
        let installed = Paths.installedCLI
        let cli = Paths.bundledCLI ?? (FileManager.default.isExecutableFile(atPath: installed.path) ? installed : nil)
        let command = cli.map { quoted($0.path) } ?? "ithil"
        let suffix = argument.map { " " + quoted($0) } ?? ""
        let options = reinstall ? " --reinstall" : ""
        continueInTerminal("\(command) claude \(action)\(suffix)\(options)")
        dismiss()
    }

    private func quoted(_ value: String) -> String {
        "'" + value.replacingOccurrences(of: "'", with: "'\\''") + "'"
    }
}

private struct ClaudeAccountForm: View {
    private enum Source: Hashable { case none, file, current, manual }
    /// Tunlock's CLI; without it the account runs on the Mac's own network.
    private static let tunlockInstalled = FileManager.default.isExecutableFile(atPath: "/usr/local/bin/tunlock")
    private struct ConfigPreview: Decodable { let text: String }

    var cancel: () -> Void
    var didSave: (ClaudeProfile) -> Void

    @State private var source: Source = Self.tunlockInstalled ? .file : .none
    @State private var name = ""
    @State private var email = ""
    @State private var config = ""
    @State private var configText = ""
    @State private var currentConfig: String?
    @State private var loadingCurrent = false
    @State private var saving = false
    @State private var error: String?

    var body: some View {
        VStack(alignment: .leading, spacing: 14) {
            Text(T("Add Claude account", "Добавить аккаунт Claude")).font(.title2.weight(.semibold))
            VStack(alignment: .leading, spacing: 5) {
                Text(T("Profile name", "Название профиля")).font(.callout.weight(.medium))
                TextField(T("For example, Netherlands", "Например, Нидерланды"), text: $name)
                    .textFieldStyle(.roundedBorder)
                    .accessibilityLabel(T("Profile name", "Название профиля"))
            }
            VStack(alignment: .leading, spacing: 5) {
                Text(T("Claude sign-in email", "Почта для входа в Claude")).font(.callout.weight(.medium))
                TextField("name@example.com", text: $email)
                    .textFieldStyle(.roundedBorder)
                    .accessibilityLabel(T("Claude sign-in email", "Почта для входа в Claude"))
            }

            Divider()
            Text(T("Tunlock connection (optional)", "Подключение Tunlock (необязательно)")).font(.headline)
            Picker(T("Configuration source", "Источник конфига"), selection: $source) {
                Text(T("No Tunlock", "Без Tunlock")).tag(Source.none)
                Text(T("File", "Файл")).tag(Source.file)
                Text(T("Current", "Текущий")).tag(Source.current)
                Text(T("Manual", "Вручную")).tag(Source.manual)
            }
            .pickerStyle(.segmented)
            .labelsHidden()
            .onChange(of: source) { value in
                error = nil
                if value == .current { Task { await loadCurrentConfig() } }
            }
            configOptions

            if let error { Text(error).font(.callout).foregroundStyle(.red).textSelection(.enabled) }
            HStack {
                Spacer()
                Button(T("Cancel", "Отмена"), action: cancel)
                    .keyboardShortcut(.cancelAction)
                    .disabled(saving)
                Button(T("Save account", "Сохранить аккаунт")) { Task { await save() } }
                    .buttonStyle(.borderedProminent)
                    .keyboardShortcut(.defaultAction)
                    .disabled(saving || !canSave)
            }
        }
    }

    @ViewBuilder private var configOptions: some View {
        switch source {
        case .none:
            Text(Self.tunlockInstalled
                 ? T("Claude will use this Mac's normal network connection.",
                     "Claude будет работать через обычное подключение этого Mac.")
                 : T("Tunlock is not installed, so Claude will use this Mac's normal network connection. You can add a Tunlock configuration later.",
                     "Tunlock не установлен, поэтому Claude будет работать через обычное подключение этого Mac. Конфиг Tunlock можно добавить позже."))
                .font(.callout).foregroundStyle(.secondary)
                .fixedSize(horizontal: false, vertical: true)
        case .file:
            HStack {
                Button(T("Choose .conf file", "Выбрать файл .conf"), action: chooseConfig)
                if !config.isEmpty {
                    Text(URL(fileURLWithPath: config).lastPathComponent)
                        .lineLimit(1).truncationMode(.middle).help(config)
                }
            }
        case .current:
            if loadingCurrent {
                ProgressView().controlSize(.small)
            } else if let currentConfig {
                ScrollView([.vertical, .horizontal]) {
                    Text(currentConfig)
                        .font(.system(.caption, design: .monospaced))
                        .textSelection(.enabled)
                        .padding(8)
                }
                .frame(height: 145)
                .background(.quaternary.opacity(0.35), in: RoundedRectangle(cornerRadius: 4))
            } else {
                Button(T("Load current configuration", "Загрузить текущий конфиг")) {
                    Task { await loadCurrentConfig() }
                }
            }
        case .manual:
            HStack {
                Button(T("Use current as a starting point", "Взять текущий за основу")) {
                    Task { await loadCurrentConfig(intoEditor: true) }
                }
                Button(T("SSH cascade template", "Шаблон SSH-каскада")) {
                    configText = Self.cascadeTemplate
                    error = nil
                }
            }
            TextEditor(text: $configText)
                .font(.system(.body, design: .monospaced))
                .frame(height: 145)
                .overlay(RoundedRectangle(cornerRadius: 4).strokeBorder(.quaternary))
                .accessibilityLabel(T("Tunlock configuration text", "Текст конфига Tunlock"))
        }
    }

    private var canSave: Bool {
        guard !name.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty,
              !email.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty else { return false }
        switch source {
        case .none: return true
        case .file: return !config.isEmpty
        case .current: return currentConfig != nil && !loadingCurrent
        case .manual: return !configText.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
        }
    }

    private func save() async {
        saving = true
        defer { saving = false }
        let input = ClaudeProfile(name: "", email: email, displayName: name,
                                  tunlockConfig: source == .file ? config : nil,
                                  tunlockConfigText: source == .current ? currentConfig : (source == .manual ? configText : nil))
        do {
            let profile: ClaudeProfile = try await API.shared.call("PUT", "/api/claude-profiles", body: input)
            didSave(profile)
        } catch { self.error = error.localizedDescription }
    }

    private func loadCurrentConfig(intoEditor: Bool = false) async {
        loadingCurrent = true
        defer { loadingCurrent = false }
        do {
            let current: ConfigPreview = try await API.shared.call("GET", "/api/claude-profiles/config/current")
            if intoEditor { configText = current.text } else { currentConfig = current.text }
            error = nil
        } catch {
            if !intoEditor { currentConfig = nil }
            self.error = error.localizedDescription
        }
    }

    private func chooseConfig() {
        let panel = NSOpenPanel()
        panel.canChooseDirectories = false
        panel.allowsMultipleSelection = false
        if let confType = UTType(filenameExtension: "conf") { panel.allowedContentTypes = [confType] }
        if panel.runModal() == .OK, let url = panel.url { config = url.path }
    }

    private static let cascadeTemplate = """
    UPSTREAM=ssh
    VPS_IP=<FINAL_SERVER_IP>
    SSH_USER=<FINAL_SERVER_USER>
    SSH_PORT=22
    SSH_FORWARD="-D 127.0.0.1:1080"
    JUMP_HOST=<RELAY_IP>
    JUMP_USER=<RELAY_USER>
    JUMP_PORT=22
    EXPECTED_EGRESS=<PUBLIC_EXIT_IP>
    TUN_ENGINE=sing-box
    TUN_ADDR=172.19.0.1
    """
}
