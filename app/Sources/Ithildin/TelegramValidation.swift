import Foundation

enum TelegramValidationError: Error, Equatable {
    case emptyToken
    case tokenHasWhitespace
    case missingBotToken
    case emptyIDs
    case incompleteIDs
    case invalidChatID
    case zeroChatID
    case invalidOwnerID
    case nonPositiveOwnerID

    func message(ru: Bool) -> String {
        switch self {
        case .emptyToken:
            return ru ? "Введите токен бота из @BotFather." : "Enter the bot token from @BotFather."
        case .tokenHasWhitespace:
            return ru ? "Токен бота не должен содержать пробелы или переносы строк." : "Bot token must not contain spaces or line breaks."
        case .missingBotToken:
            return ru ? "Сначала сохраните токен бота (telegram/bot)." : "Save the bot token (telegram/bot) first."
        case .emptyIDs:
            return ru ? "Укажите Chat ID и Owner ID (или нажмите «Отключить чат»)." : "Enter Chat ID and Owner ID (or use “Turn off”)."
        case .incompleteIDs:
            return ru ? "Нужно заполнить оба поля: Chat ID и Owner ID." : "Both Chat ID and Owner ID are required."
        case .invalidChatID:
            return ru ? "Chat ID должен быть целым числом (ID группы начинается с «-»)." : "Chat ID must be an integer (group IDs start with “-”)."
        case .zeroChatID:
            return ru ? "Chat ID не может быть равен 0." : "Chat ID cannot be 0."
        case .invalidOwnerID:
            return ru ? "Owner ID должен быть целым положительным числом." : "Owner ID must be a positive integer."
        case .nonPositiveOwnerID:
            return ru ? "Owner ID должен быть положительным числом (ID пользователя Telegram)." : "Owner ID must be a positive Telegram user ID."
        }
    }
}

struct ValidatedTelegramForm: Equatable {
    var chatId: Int64
    var ownerId: Int64
    var approvals: Bool
    var tokenToSave: String?
}

func validateTelegramBotToken(_ raw: String) -> Result<String, TelegramValidationError> {
    let trimmed = raw.trimmingCharacters(in: .whitespacesAndNewlines)
    if trimmed.isEmpty {
        return .failure(.emptyToken)
    }
    if trimmed.rangeOfCharacter(from: .whitespacesAndNewlines) != nil {
        return .failure(.tokenHasWhitespace)
    }
    return .success(trimmed)
}

func validateTelegramForm(
    chatIdText: String,
    ownerIdText: String,
    approvals: Bool,
    hasBotToken: Bool,
    pendingBotToken: String
) -> Result<ValidatedTelegramForm, TelegramValidationError> {
    let tokenTrimmed = pendingBotToken.trimmingCharacters(in: .whitespacesAndNewlines)
    var tokenToSave: String? = nil
    if !tokenTrimmed.isEmpty {
        switch validateTelegramBotToken(pendingBotToken) {
        case .success(let t):
            tokenToSave = t
        case .failure(let err):
            return .failure(err)
        }
    } else if !hasBotToken {
        return .failure(.missingBotToken)
    }

    let cText = chatIdText.trimmingCharacters(in: .whitespacesAndNewlines)
    let oText = ownerIdText.trimmingCharacters(in: .whitespacesAndNewlines)

    if cText.isEmpty && oText.isEmpty {
        return .failure(.emptyIDs)
    }
    if cText.isEmpty || oText.isEmpty {
        return .failure(.incompleteIDs)
    }
    guard let chatId = Int64(cText) else {
        return .failure(.invalidChatID)
    }
    if chatId == 0 {
        return .failure(.zeroChatID)
    }
    guard let ownerId = Int64(oText) else {
        return .failure(.invalidOwnerID)
    }
    if ownerId <= 0 {
        return .failure(.nonPositiveOwnerID)
    }

    return .success(ValidatedTelegramForm(
        chatId: chatId,
        ownerId: ownerId,
        approvals: approvals,
        tokenToSave: tokenToSave
    ))
}
