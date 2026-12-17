import Foundation

/// Minimal approval policy of one server, decoupled from SwiftUI so Checks can test it directly.
struct ApprovalSpec {
    var kind: String
    var enabled: Bool
    var draft: Bool
    var approval: String?
    var writeTools: [String]
    var readTools: [String]
}

/// Effective approval mode matching vault.Server.ApprovalMode().
func effectiveApprovalMode(_ raw: String?) -> String {
    switch raw {
    case "writes", "all": return raw!
    default: return "none"
    }
}

/// Effective per-tool overrides matching hub.NeedsApproval precedence (read_tools before write_tools).
func effectiveOverrides(writeTools: [String], readTools: [String]) -> (ask: [String], skip: [String]) {
    let skipSet = Set(readTools)
    let skip = skipSet.sorted()
    let ask = Set(writeTools).subtracting(skipSet).sorted()
    return (ask, skip)
}

/// Bilingual explanation of one upstream server's effective approval mode and overrides.
func approvalServerExplanation(_ spec: ApprovalSpec, ru: Bool) -> String {
    let mode = effectiveApprovalMode(spec.approval)
    let base: String
    switch mode {
    case "all":
        base = ru
            ? "Фактический режим: all — каждый вызов ждёт вашего подтверждения."
            : "Effective mode: all — every tool call waits for your approval."
    case "writes":
        base = ru
            ? "Фактический режим: writes — эвристика по имени инструмента и подсказкам upstream (недоверенным, не гарантия безопасности); изменяющий вызов может пройти без подтверждения."
            : "Effective mode: writes — heuristic by tool name and upstream hints (untrusted, not proof a tool is safe); mutating tools can still run without asking."
    default:
        base = ru
            ? "Фактический режим: none — вызовы выполняются без подтверждения."
            : "Effective mode: none — tool calls run without asking."
    }
    let ov = effectiveOverrides(writeTools: spec.writeTools, readTools: spec.readTools)
    var parts = [base]
    if !ov.ask.isEmpty {
        let list = ov.ask.joined(separator: ", ")
        parts.append(ru ? "Всегда спрашивать: \(list)." : "Always ask: \(list).")
    }
    if !ov.skip.isEmpty {
        let list = ov.skip.joined(separator: ", ")
        parts.append(ru ? "Не спрашивать: \(list)." : "Never ask: \(list).")
    }
    return parts.joined(separator: " ")
}

/// Bilingual tooltip for the per-server approval picker.
func approvalPickerHelp(ru: Bool) -> String {
    ru
        ? "По умолчанию — «Никогда» (none). «Перед изменениями» (writes) — эвристика по имени и недоверенным подсказкам upstream (не гарантия безопасности). Для обязательной проверки всех вызовов выберите «Перед каждым вызовом» (all)."
        : "Default is Never (none). Before changes (writes) is heuristic: it uses tool names and untrusted upstream hints, which are not proof of safety. Use Before every call (all) when every call must wait."
}

/// Summary for Overview -> Protection card based on actual enabled non-draft upstream servers.
func approvalOverviewSummary(_ specs: [ApprovalSpec], ru: Bool) -> (text: String, detail: String?, warns: Bool) {
    let active = specs.filter { $0.kind != "builtin" && !$0.draft && $0.enabled }
    if active.isEmpty {
        return (
            ru ? "Подтверждения MCP: нет активных серверов (по умолчанию — none)"
               : "MCP approvals: no active servers (default is none)",
            ru ? "Встроенный ithil__remember всё равно ждёт вашего подтверждения."
               : "Built-in ithil__remember still waits for your approval.",
            false
        )
    }

    var allCount = 0
    var writesCount = 0
    var noneCount = 0
    var hasOverrides = false
    var noneWithAsk = 0
    var allWithSkip = 0

    for s in active {
        let mode = effectiveApprovalMode(s.approval)
        let ov = effectiveOverrides(writeTools: s.writeTools, readTools: s.readTools)
        if !ov.ask.isEmpty || !ov.skip.isEmpty { hasOverrides = true }
        switch mode {
        case "all":
            allCount += 1
            if !ov.skip.isEmpty { allWithSkip += 1 }
        case "writes":
            writesCount += 1
        default:
            noneCount += 1
            if !ov.ask.isEmpty { noneWithAsk += 1 }
        }
    }

    if noneCount == active.count && noneWithAsk == 0 {
        let text = ru
            ? (active.count == 1
                ? "Подтверждения MCP: выключены для 1 сервера (по умолчанию: none)"
                : "Подтверждения MCP: выключены для всех \(active.count) серверов (по умолчанию: none)")
            : "MCP approvals: off for all \(active.count) \(enForm(active.count, "server", "servers")) (default: none)"
        let detail = ru
            ? "Вызовы выполняются без вопросов (кроме встроенного ithil__remember). Настраивается для каждого сервера в разделе «MCP-серверы»."
            : "Tool calls run without asking (except built-in ithil__remember). Configure per server in MCP servers."
        return (text, detail, true)
    }

    if allCount == active.count && allWithSkip == 0 {
        let text = ru
            ? (active.count == 1
                ? "Подтверждения MCP: перед каждым вызовом (all) на 1 сервере"
                : "Подтверждения MCP: перед каждым вызовом (all) на \(active.count) серверах")
            : "MCP approvals: before every call (all) on \(active.count) \(enForm(active.count, "server", "servers"))"
        return (text, nil, false)
    }

    var parts: [String] = []
    if allCount > 0 { parts.append("all: \(allCount)") }
    if writesCount > 0 { parts.append("writes: \(writesCount)") }
    if noneCount > 0 { parts.append("none: \(noneCount)") }
    if hasOverrides {
        parts.append(ru ? "с исключениями по инструментам" : "with tool overrides")
    }
    let text = (ru ? "Подтверждения MCP: " : "MCP approvals: ") + parts.joined(separator: ", ")
    let detail: String
    if writesCount > 0 {
        detail = ru
            ? "writes — эвристика по имени и недоверенным подсказкам upstream (не гарантия безопасности). Настраивается в разделе «MCP-серверы»."
            : "writes is heuristic (tool name and untrusted upstream hints, not proof of safety). Configure per server in MCP servers."
    } else if noneCount > 0 {
        detail = ru
            ? "Серверы в режиме none выполняются без вопросов, если инструмент не указан в write_tools."
            : "Servers in none run without asking unless a tool is listed in write_tools."
    } else {
        detail = ru
            ? "Явные исключения read_tools отключают подтверждение для указанных инструментов."
            : "Explicit read_tools overrides skip approval for listed tools."
    }
    return (text, detail, false)
}

/// Empty-state hint for the Approvals tab based on actual server policies.
func approvalsEmptyHint(_ specs: [ApprovalSpec], ru: Bool) -> String {
    let anyAsks = specs.contains { s in
        guard s.kind != "builtin", !s.draft, s.enabled else { return false }
        let mode = effectiveApprovalMode(s.approval)
        let ov = effectiveOverrides(writeTools: s.writeTools, readTools: s.readTools)
        return mode != "none" || !ov.ask.isEmpty
    }
    if !anyAsks {
        return ru
            ? "Ничего не ждёт. У всех активных серверов выбран режим «Никогда» (none), поэтому подтверждение просит только встроенный ithil__remember. Включить подтверждения можно в разделе «MCP-серверы»."
            : "Nothing is waiting. All active servers are set to Never (none), so only built-in ithil__remember asks for approval. Enable approvals per server in MCP servers."
    }
    return ru
        ? "Ничего не ждёт. Здесь появляются вызовы серверов с включённым подтверждением (и встроенного ithil__remember); серверы в режиме none выполняются без вопросов."
        : "Nothing is waiting. Calls from servers configured to ask (and built-in ithil__remember) appear here; servers in none run without asking."
}
