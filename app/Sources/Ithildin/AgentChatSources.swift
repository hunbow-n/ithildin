import Foundation

/// Known chat archive and live session sources (mirrors vault.KnownChatSources).
struct ChatSourceItem: Equatable, Hashable, Identifiable {
    var id: String
    var title: String
}

let knownChatSources: [ChatSourceItem] = [
    ChatSourceItem(id: "claude", title: "Claude Code"),
    ChatSourceItem(id: "codex", title: "Codex"),
    ChatSourceItem(id: "qwen", title: "Qwen Code"),
    ChatSourceItem(id: "opencode", title: "OpenCode"),
    ChatSourceItem(id: "dsh", title: "DeepSeek Harness"),
    ChatSourceItem(id: "antigravity", title: "Antigravity"),
]

func chatSourceDisplayTitle(_ id: String) -> String {
    knownChatSources.first(where: { $0.id == id })?.title ?? id
}

/// Effective chat source restriction mirroring vault.SourceScope.
struct AgentChatSourceScope: Equatable, Hashable {
    var restricted: Bool
    var allowOnly: Bool
    var allowed: [String]
    var denied: [String]

    static let unrestricted = AgentChatSourceScope(restricted: false, allowOnly: false, allowed: [], denied: [])

    var isDenyAll: Bool { restricted && allowOnly && allowed.isEmpty }

    func allows(_ source: String) -> Bool {
        if !restricted { return true }
        if source.isEmpty { return false }
        if allowOnly { return allowed.contains(source) }
        return !denied.contains(source)
    }

    var allKnownDisabled: Bool {
        knownChatSources.allSatisfy { !allows($0.id) }
    }
}

func parseChatSourceRules(_ rules: [String]) -> AgentChatSourceScope {
    if rules.isEmpty { return .unrestricted }
    var pos: Set<String> = []
    var neg: Set<String> = []
    for r in rules {
        if r.hasPrefix("-") {
            let name = String(r.dropFirst())
            if !name.isEmpty { neg.insert(name) }
        } else if !r.isEmpty {
            pos.insert(r)
        }
    }
    if !pos.isEmpty {
        let allowed = pos.subtracting(neg).sorted()
        return AgentChatSourceScope(restricted: true, allowOnly: true, allowed: allowed, denied: [])
    }
    if !neg.isEmpty {
        return AgentChatSourceScope(restricted: true, allowOnly: false, allowed: [], denied: neg.sorted())
    }
    return .unrestricted
}

func intersectChatSourceScopes(_ a: AgentChatSourceScope, _ b: AgentChatSourceScope) -> AgentChatSourceScope {
    if !a.restricted { return b }
    if !b.restricted { return a }
    if !a.allowOnly && !b.allowOnly {
        return AgentChatSourceScope(
            restricted: true,
            allowOnly: false,
            allowed: [],
            denied: Array(Set(a.denied).union(b.denied)).sorted()
        )
    }
    if a.allowOnly && !b.allowOnly {
        let denied = Set(b.denied)
        return AgentChatSourceScope(
            restricted: true,
            allowOnly: true,
            allowed: a.allowed.filter { !denied.contains($0) }.sorted(),
            denied: []
        )
    }
    if !a.allowOnly && b.allowOnly {
        let denied = Set(a.denied)
        return AgentChatSourceScope(
            restricted: true,
            allowOnly: true,
            allowed: b.allowed.filter { !denied.contains($0) }.sorted(),
            denied: []
        )
    }
    let setB = Set(b.allowed)
    return AgentChatSourceScope(
        restricted: true,
        allowOnly: true,
        allowed: a.allowed.filter { setB.contains($0) }.sorted(),
        denied: []
    )
}

struct AncestorChatSourceRestriction: Equatable, Hashable {
    var scope: AgentChatSourceScope
    var nearestRestrictingAncestor: String?
}

func ancestorChatSourceRestriction(for agent: AgentScopeSpec, in agents: [AgentScopeSpec]) -> AncestorChatSourceRestriction {
    guard let startParent = agent.parent, !startParent.isEmpty else {
        return AncestorChatSourceRestriction(scope: .unrestricted, nearestRestrictingAncestor: nil)
    }
    let byID = Dictionary(uniqueKeysWithValues: agents.map { ($0.id, $0) })
    var visited: Set<String> = [agent.id]
    var scope = AgentChatSourceScope.unrestricted
    var nearest: String?
    var pid: String? = startParent
    while let cur = pid, !cur.isEmpty, !visited.contains(cur) {
        visited.insert(cur)
        guard let p = byID[cur] else { break }
        if !p.chatSources.isEmpty {
            if nearest == nil { nearest = p.name }
            scope = intersectChatSourceScopes(scope, parseChatSourceRules(p.chatSources))
        }
        pid = p.parent
    }
    return AncestorChatSourceRestriction(scope: scope, nearestRestrictingAncestor: nearest)
}

func effectiveChatSourceScope(for agent: AgentScopeSpec, in agents: [AgentScopeSpec]) -> AgentChatSourceScope {
    let own = parseChatSourceRules(agent.chatSources)
    let anc = ancestorChatSourceRestriction(for: agent, in: agents).scope
    return intersectChatSourceScopes(own, anc)
}

enum ChatSourceEditMode: String, Equatable, CaseIterable {
    case denylist
    case allowlist
}

struct ChatSourceEditorState: Equatable {
    var initialMode: ChatSourceEditMode
    var initialEnabled: Set<String>
    var canUseDenylist: Bool
    var restrictingAncestor: String?
    var ancestorScope: AgentChatSourceScope
    var ancestorDenyAll: Bool
}

func buildChatSourceEditorState(for agent: AgentScopeSpec, in agents: [AgentScopeSpec]) -> ChatSourceEditorState {
    let anc = ancestorChatSourceRestriction(for: agent, in: agents)
    let eff = effectiveChatSourceScope(for: agent, in: agents)
    let own = parseChatSourceRules(agent.chatSources)
    let initialMode: ChatSourceEditMode = (anc.scope.allowOnly || own.allowOnly) ? .allowlist : .denylist
    let enabled = Set(knownChatSources.map(\.id).filter { eff.allows($0) })
    return ChatSourceEditorState(
        initialMode: initialMode,
        initialEnabled: enabled,
        canUseDenylist: !anc.scope.allowOnly,
        restrictingAncestor: anc.nearestRestrictingAncestor,
        ancestorScope: anc.scope,
        ancestorDenyAll: anc.scope.isDenyAll || anc.scope.allKnownDisabled
    )
}

/// Converts UI editor state (mode + enabled set) into the API payload for PUT /api/agents/{id}/chat-sources.
func buildChatSourceRules(mode: ChatSourceEditMode, enabled: Set<String>, ancestor: AgentChatSourceScope) -> [String] {
    let effectiveMode: ChatSourceEditMode = ancestor.allowOnly ? .allowlist : mode
    let allowedByUI = knownChatSources.map(\.id).filter { enabled.contains($0) && ancestor.allows($0) }
    switch effectiveMode {
    case .allowlist:
        return allowedByUI
    case .denylist:
        let denied = knownChatSources.map(\.id).filter { !enabled.contains($0) || !ancestor.allows($0) }
        return denied.map { "-\($0)" }
    }
}

struct AgentChatSourceSummary: Equatable {
    var text: String
    var isRestricted: Bool
    var isConflict: Bool
}

func agentChatSourcesSummary(for agent: AgentScopeSpec, in agents: [AgentScopeSpec], ru: Bool) -> AgentChatSourceSummary {
    let eff = effectiveChatSourceScope(for: agent, in: agents)
    if !eff.restricted {
        return AgentChatSourceSummary(
            text: ru ? "чаты: все" : "chats: all",
            isRestricted: false,
            isConflict: false
        )
    }
    let anc = ancestorChatSourceRestriction(for: agent, in: agents)
    if eff.isDenyAll {
        let src = anc.nearestRestrictingAncestor ?? (ru ? "родителем" : "parent")
        return AgentChatSourceSummary(
            text: ru ? "чаты: нет доступа (конфликт с \(src))" : "chats: none allowed (conflict with \(src))",
            isRestricted: true,
            isConflict: true
        )
    }
    let inheritedOnly = agent.chatSources.isEmpty && anc.scope.restricted
    let prefix: String
    if inheritedOnly, let src = anc.nearestRestrictingAncestor {
        prefix = ru ? "чаты (от \(src)): " : "chats (from \(src)): "
    } else {
        prefix = ru ? "чаты: " : "chats: "
    }
    if eff.allowOnly {
        let names = eff.allowed.map(chatSourceDisplayTitle)
        if names.count <= 2 {
            return AgentChatSourceSummary(text: prefix + names.joined(separator: ", "), isRestricted: true, isConflict: false)
        }
        let body = ru ? "\(names[0]) и ещё \(names.count - 1)" : "\(names[0]) +\(names.count - 1) more"
        return AgentChatSourceSummary(text: prefix + body, isRestricted: true, isConflict: false)
    }
    let names = eff.denied.map(chatSourceDisplayTitle)
    if names.count <= 2 {
        let body = (ru ? "кроме " : "except ") + names.joined(separator: ", ")
        return AgentChatSourceSummary(text: prefix + body, isRestricted: true, isConflict: false)
    }
    let body = ru ? "кроме \(names.count) источн." : "except \(names.count) sources"
    return AgentChatSourceSummary(text: prefix + body, isRestricted: true, isConflict: false)
}

func chatSourceToggleAccessibilityLabel(agent: String, source: String, ru: Bool) -> String {
    ru ? "Доступ \(agent) к чатам \(source)" : "\(agent) access to \(source) chats"
}
