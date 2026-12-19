import SwiftUI

struct TelegramSettingsCard: View {
    @EnvironmentObject var store: Store

    @State private var chatIdText = ""
    @State private var ownerIdText = ""
    @State private var approvals = true
    @State private var dirty = false
    @State private var initialized = false

    @State private var botTokenInput = ""
    @State private var editingToken = false

    @State private var savingToken = false
    @State private var savingSettings = false
    @State private var detecting = false
    @State private var detectResult: TelegramDetectResponse?
    @State private var errorMessage: String?
    @State private var statusMessage: String?

    private var botSecret: SecretInfo? {
        store.secrets.first { $0.name == "telegram/bot" }
    }

    private var hasBotToken: Bool {
        botSecret != nil
    }

    private var current: TelegramSettings {
        store.telegram ?? TelegramSettings(chatId: 0, ownerId: 0, approvals: false)
    }

    private var isEnabled: Bool {
        current.enabled
    }

    private var busy: Bool {
        savingToken || savingSettings || detecting
    }

    var body: some View {
        Card(title: T("Telegram control chat", "Telegram-чат управления")) {
            statusHeader

            if !hasBotToken || !isEnabled {
                setupHint
            }

            Divider()
            tokenSection
            Divider()
            chatSection

            if let errorMessage {
                Label(errorMessage, systemImage: "exclamationmark.triangle")
                    .font(.caption)
                    .foregroundStyle(.red)
                    .textSelection(.enabled)
            } else if let statusMessage {
                Label(statusMessage, systemImage: "checkmark.circle.fill")
                    .font(.caption)
                    .foregroundStyle(.green)
            }

            actionsRow
        }
        .onAppear {
            if !initialized {
                syncFromStore()
                initialized = true
            }
        }
        .onChange(of: store.telegram) { _ in
            if !dirty {
                syncFromStore()
            }
        }
    }

    private var statusHeader: some View {
        VStack(alignment: .leading, spacing: 4) {
            HStack(spacing: 8) {
                if isEnabled && hasBotToken {
                    StatusDot(color: .green)
                    Text(T("Connected", "Подключён")).fontWeight(.medium)
                } else if isEnabled && !hasBotToken {
                    StatusDot(color: .orange)
                    Text(T("Bot token telegram/bot is missing", "Отсутствует токен telegram/bot"))
                        .fontWeight(.medium)
                        .foregroundStyle(.orange)
                } else if hasBotToken {
                    StatusDot(color: .secondary.opacity(0.5))
                    Text(T("Off · bot token saved", "Выключен · токен бота сохранён"))
                        .foregroundStyle(.secondary)
                } else {
                    StatusDot(color: .secondary.opacity(0.5))
                    Text(T("Not configured", "Не настроен"))
                        .foregroundStyle(.secondary)
                }
                Spacer()
                if isEnabled {
                    Text(current.approvals
                         ? T("Approvals in Telegram: on", "Одобрения в Telegram: вкл")
                         : T("Approvals in Telegram: off", "Одобрения в Telegram: выкл"))
                        .font(.caption)
                        .foregroundStyle(.secondary)
                }
            }
            if isEnabled {
                Text("chat_id: \(current.chatId) · owner_id: \(current.ownerId)")
                    .font(.system(.caption, design: .monospaced))
                    .foregroundStyle(.secondary)
                    .textSelection(.enabled)
            }
        }
    }

    private var setupHint: some View {
        VStack(alignment: .leading, spacing: 3) {
            Text(T("Quick setup:", "Быстрая настройка:"))
                .font(.caption.weight(.semibold))
                .foregroundStyle(.secondary)
            Text(T("1. Create a bot in @BotFather and save its token below.",
                   "1. Создайте бота в @BotFather и сохраните его токен ниже."))
                .font(.caption)
                .foregroundStyle(.secondary)
            Text(T("2. Send /start to the bot (in a private chat or in your group).",
                   "2. Отправьте боту /start (в личном чате или в нужной группе)."))
                .font(.caption)
                .foregroundStyle(.secondary)
            Text(T("3. Click “Detect chat”, verify your chat and user ID, then save.",
                   "3. Нажмите «Найти чат», проверьте свой чат и ID пользователя и сохраните."))
                .font(.caption)
                .foregroundStyle(.secondary)
        }
    }

    private var tokenSection: some View {
        VStack(alignment: .leading, spacing: 8) {
            HStack {
                Text(T("Bot token (telegram/bot)", "Токен бота (telegram/bot)"))
                    .font(.callout.weight(.medium))
                Spacer()
                if hasBotToken && !editingToken {
                    if let updated = botSecret?.updated {
                        Text(T("Saved · ", "Сохранён · ") + updated.short)
                            .font(.caption)
                            .foregroundStyle(.secondary)
                    } else {
                        Text(T("Saved", "Сохранён"))
                            .font(.caption)
                            .foregroundStyle(.secondary)
                    }
                    Button(T("Update token", "Обновить токен")) {
                        botTokenInput = ""
                        editingToken = true
                        errorMessage = nil
                        statusMessage = nil
                    }
                    .controlSize(.small)
                    .disabled(busy || !store.online)
                }
            }

            if !hasBotToken || editingToken {
                HStack(spacing: 8) {
                    SecureField(T("Paste token from @BotFather", "Вставьте токен из @BotFather"), text: $botTokenInput)
                        .textFieldStyle(.roundedBorder)
                        .disabled(busy || !store.online)
                    Button(T("Save token", "Сохранить токен")) {
                        Task { await saveTokenOnly() }
                    }
                    .disabled(busy || !store.online)
                    if editingToken {
                        Button(T("Cancel", "Отмена")) {
                            botTokenInput = ""
                            editingToken = false
                            errorMessage = nil
                        }
                        .disabled(busy)
                    }
                }
            }
        }
    }

    private var chatSection: some View {
        VStack(alignment: .leading, spacing: 10) {
            HStack {
                Text(T("Control chat", "Чат управления"))
                    .font(.callout.weight(.medium))
                Spacer()
                Button {
                    Task { await detectChat() }
                } label: {
                    if detecting {
                        HStack(spacing: 6) {
                            ProgressView().controlSize(.small)
                            Text(T("Checking…", "Проверяю…"))
                        }
                    } else {
                        Label(T("Detect chat", "Найти чат"), systemImage: "magnifyingglass")
                    }
                }
                .controlSize(.small)
                .disabled(busy || !store.online)
            }

            if let res = detectResult {
                detectedCandidatesBox(res)
            }

            HStack(spacing: 12) {
                VStack(alignment: .leading, spacing: 4) {
                    Text(T("Chat ID (negative for groups)", "Chat ID (отрицательный для групп)"))
                        .font(.caption)
                        .foregroundStyle(.secondary)
                    TextField(T("e.g. -1001234567890 or 123456789", "например, -1001234567890 или 123456789"), text: Binding(
                        get: { chatIdText },
                        set: { chatIdText = $0; dirty = true; errorMessage = nil; statusMessage = nil }
                    ))
                    .textFieldStyle(.roundedBorder)
                    .disabled(busy || !store.online)
                }
                VStack(alignment: .leading, spacing: 4) {
                    Text(T("Owner ID (your Telegram user ID)", "Owner ID (ваш ID пользователя Telegram)"))
                        .font(.caption)
                        .foregroundStyle(.secondary)
                    TextField(T("e.g. 123456789", "например, 123456789"), text: Binding(
                        get: { ownerIdText },
                        set: { ownerIdText = $0; dirty = true; errorMessage = nil; statusMessage = nil }
                    ))
                    .textFieldStyle(.roundedBorder)
                    .disabled(busy || !store.online)
                }
            }

            Toggle(T("Approve tool calls in Telegram", "Одобрения вызовов в Telegram"), isOn: Binding(
                get: { approvals },
                set: { approvals = $0; dirty = true; errorMessage = nil; statusMessage = nil }
            ))
            .disabled(busy || !store.online)

            Text(T("Only this user ID in this chat can approve calls or answer agent questions.",
                   "Только этот пользователь в этом чате сможет одобрять вызовы и отвечать агентам."))
                .font(.caption)
                .foregroundStyle(.secondary)
        }
    }

    private func detectedCandidatesBox(_ res: TelegramDetectResponse) -> some View {
        let botHandle = res.bot.username.map { "@\($0)" } ?? res.bot.firstName ?? T("the bot", "боту")
        return VStack(alignment: .leading, spacing: 6) {
            HStack {
                Text(T("Bot: \(botHandle)", "Бот: \(botHandle)"))
                    .font(.caption.weight(.semibold))
                    .foregroundStyle(.secondary)
                Spacer()
                Button(T("Hide", "Скрыть")) { detectResult = nil }
                    .buttonStyle(.borderless)
                    .font(.caption)
            }
            if res.candidates.isEmpty {
                Text(T("No recent messages found. Send /start to \(botHandle) in Telegram (private chat or group) and click “Detect chat” again.",
                       "Недавних сообщений не найдено. Отправьте /start боту \(botHandle) в Telegram (в личку или в группу) и снова нажмите «Найти чат»."))
                    .font(.caption)
                    .foregroundStyle(.secondary)
            } else {
                Text(T("Choose your message to fill Chat ID and Owner ID, then click Save:",
                       "Выберите своё сообщение, чтобы подставить Chat ID и Owner ID, затем нажмите «Сохранить»:"))
                    .font(.caption)
                    .foregroundStyle(.secondary)
                ForEach(res.candidates) { c in
                    HStack(alignment: .center, spacing: 8) {
                        VStack(alignment: .leading, spacing: 2) {
                            Text(candidateTitle(c))
                                .font(.caption.weight(.medium))
                            Text(candidateSubtitle(c))
                                .font(.system(.caption2, design: .monospaced))
                                .foregroundStyle(.secondary)
                            if let text = c.text, !text.isEmpty {
                                Text("“\(text)”")
                                    .font(.caption2)
                                    .foregroundStyle(.secondary)
                                    .lineLimit(1)
                            }
                        }
                        Spacer()
                        Button(T("Use", "Подставить")) {
                            chatIdText = String(c.chatId)
                            ownerIdText = String(c.ownerId)
                            dirty = true
                            errorMessage = nil
                            statusMessage = T("IDs filled in. Verify and click Save.",
                                              "ID подставлены. Проверьте и нажмите «Сохранить».")
                        }
                        .controlSize(.small)
                    }
                    .padding(8)
                    .background(RoundedRectangle(cornerRadius: 6).fill(Color.primary.opacity(0.04)))
                }
            }
        }
        .padding(10)
        .background(RoundedRectangle(cornerRadius: 8).fill(Color.primary.opacity(0.03)))
    }

    private func candidateTitle(_ c: TelegramDetectedChat) -> String {
        let sender: String = {
            let name = c.from ?? ""
            if let user = c.fromUsername, !user.isEmpty {
                return name.isEmpty ? "@\(user)" : "\(name) (@\(user))"
            }
            return name.isEmpty ? "ID \(c.ownerId)" : name
        }()
        if c.chatType == "private" {
            return T("Private chat · \(sender)", "Личный чат · \(sender)")
        }
        let title = (c.chatTitle?.isEmpty == false) ? c.chatTitle! : T("Group", "Группа")
        return "\(title) · \(sender)"
    }

    private func candidateSubtitle(_ c: TelegramDetectedChat) -> String {
        "chat_id: \(c.chatId) · owner_id: \(c.ownerId)"
    }

    private var actionsRow: some View {
        HStack {
            if isEnabled {
                Button(T("Turn off", "Отключить чат"), role: .destructive) {
                    Task { await turnOff() }
                }
                .disabled(busy || !store.online)
            }
            Spacer()
            if dirty {
                Button(T("Revert", "Отменить")) {
                    syncFromStore()
                    errorMessage = nil
                    statusMessage = nil
                }
                .disabled(busy)
            }
            Button(T("Save", "Сохранить")) {
                Task { await saveSettings() }
            }
            .buttonStyle(.borderedProminent)
            .disabled(busy || !store.online)
        }
    }

    private func syncFromStore() {
        let s = current
        chatIdText = s.chatId == 0 ? "" : String(s.chatId)
        ownerIdText = s.ownerId == 0 ? "" : String(s.ownerId)
        approvals = s.enabled ? s.approvals : true
        dirty = false
    }

    private func putBotSecret(_ token: String) async throws {
        let note = botSecret?.note ?? ""
        try await API.shared.send("PUT", "/api/secrets/telegram/bot", body: ["value": token, "note": note])
    }

    private func saveTokenOnly() async {
        errorMessage = nil
        statusMessage = nil
        switch validateTelegramBotToken(botTokenInput) {
        case .failure(let err):
            errorMessage = err.message(ru: Lang.ru)
            return
        case .success(let token):
            savingToken = true
            defer { savingToken = false }
            do {
                try await putBotSecret(token)
                botTokenInput = ""
                editingToken = false
                detectResult = nil
                await store.refresh()
                statusMessage = T("Bot token saved.", "Токен бота сохранён.")
            } catch {
                errorMessage = error.localizedDescription
            }
        }
    }

    private func detectChat() async {
        errorMessage = nil
        statusMessage = nil
        let pendingToken = botTokenInput.trimmingCharacters(in: .whitespacesAndNewlines)
        if !pendingToken.isEmpty {
            switch validateTelegramBotToken(botTokenInput) {
            case .failure(let err):
                errorMessage = err.message(ru: Lang.ru)
                return
            case .success(let token):
                detecting = true
                do {
                    try await putBotSecret(token)
                    botTokenInput = ""
                    editingToken = false
                    await store.refresh()
                } catch {
                    detecting = false
                    errorMessage = error.localizedDescription
                    return
                }
            }
        } else if !hasBotToken {
            errorMessage = TelegramValidationError.missingBotToken.message(ru: Lang.ru)
            return
        }

        detecting = true
        defer { detecting = false }
        do {
            let res: TelegramDetectResponse = try await API.shared.call("POST", "/api/telegram/detect", timeout: 25)
            detectResult = res
        } catch {
            errorMessage = error.localizedDescription
        }
    }

    private func saveSettings() async {
        errorMessage = nil
        statusMessage = nil
        switch validateTelegramForm(
            chatIdText: chatIdText,
            ownerIdText: ownerIdText,
            approvals: approvals,
            hasBotToken: hasBotToken,
            pendingBotToken: botTokenInput
        ) {
        case .failure(let err):
            errorMessage = err.message(ru: Lang.ru)
            return
        case .success(let form):
            savingSettings = true
            defer { savingSettings = false }
            do {
                if let token = form.tokenToSave {
                    try await putBotSecret(token)
                    botTokenInput = ""
                    editingToken = false
                }
                let payload = TelegramSettings(chatId: form.chatId, ownerId: form.ownerId, approvals: form.approvals)
                try await API.shared.send("PUT", "/api/telegram", body: payload)
                dirty = false
                await store.refresh()
                syncFromStore()
                statusMessage = T("Telegram control chat saved.", "Настройки Telegram-чата сохранены.")
            } catch {
                errorMessage = error.localizedDescription
            }
        }
    }

    private func turnOff() async {
        errorMessage = nil
        statusMessage = nil
        savingSettings = true
        defer { savingSettings = false }
        do {
            let off = TelegramSettings(chatId: 0, ownerId: 0, approvals: false)
            try await API.shared.send("PUT", "/api/telegram", body: off)
            dirty = false
            await store.refresh()
            syncFromStore()
            statusMessage = T("Telegram control chat turned off.", "Telegram-чат управления отключён.")
        } catch {
            errorMessage = error.localizedDescription
        }
    }
}
