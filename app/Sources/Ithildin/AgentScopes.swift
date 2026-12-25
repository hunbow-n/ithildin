import Foundation

/// Minimal agent record for scope evaluation and UI helpers, decoupled from SwiftUI so Checks can test it directly.
struct AgentScopeSpec: Equatable, Hashable {
    var id: String
    var name: String
    var scopes: [String]
    var parent: String?
    var projects: [String] = []
    var chatSources: [String] = []
}

/// Built-in tools reachable only by exact scope, never by "*" or server name (matches vault.explicitTools).
let explicitMCPTools: Set<String> = [
    "ithil:issue_agent",
    "ithil:revoke_agent",
    "ithil:agent_approvals",
    "sessions:start",
    "sessions:resume",
    "sessions:stop",
    "sessions:send",
]

/// Reports whether this token is an internal masking-only proxy token (not an MCP client).
func isProxyOnlyAgent(_ agent: AgentScopeSpec) -> Bool {
    agent.name.hasSuffix("-proxy") && agent.scopes == ["proxy"]
}

/// Top-level (non-child) agents, preserving input order. Orphans whose parent is missing are treated as roots.
func rootAgents(from agents: [AgentScopeSpec]) -> [AgentScopeSpec] {
    let ids = Set(agents.map(\.id))
    return agents.filter { a in
        guard let p = a.parent, !p.isEmpty else { return true }
        return !ids.contains(p)
    }
}

/// All descendants of rootID (children, grandchildren, ...) in breadth-first order, safe against cycles.
func childAgents(of rootID: String, in agents: [AgentScopeSpec]) -> [AgentScopeSpec] {
    var visited: Set<String> = [rootID]
    var queue: [String] = [rootID]
    var out: [AgentScopeSpec] = []
    while !queue.isEmpty {
        let cur = queue.removeFirst()
        for a in agents where a.parent == cur && !visited.contains(a.id) {
            visited.insert(a.id)
            out.append(a)
            queue.append(a.id)
        }
    }
    return out
}

/// A deny scope inherited from an ancestor token, with the ancestor's name as source.
struct InheritedDeny: Equatable, Hashable {
    var scope: String
    var source: String
}

/// Denies inherited from ancestors (nearest ancestor first), matching cmd/ithil inheritedDenies.
func inheritedDenies(for agent: AgentScopeSpec, in agents: [AgentScopeSpec]) -> [InheritedDeny] {
    guard let startParent = agent.parent, !startParent.isEmpty else { return [] }
    let byID = Dictionary(uniqueKeysWithValues: agents.map { ($0.id, $0) })
    var visited: Set<String> = [agent.id]
    var seenScopes = Set(agent.scopes)
    var out: [InheritedDeny] = []
    var pid: String? = startParent
    while let cur = pid, !cur.isEmpty, !visited.contains(cur) {
        visited.insert(cur)
        guard let p = byID[cur] else { break }
        for sc in p.scopes where sc.hasPrefix("-") {
            if !seenScopes.contains(sc) {
                seenScopes.insert(sc)
                out.append(InheritedDeny(scope: sc, source: p.name))
            }
        }
        pid = p.parent
    }
    return out
}

/// Nearest ancestor name that narrows a wildcard child token (e.g. parent lost "*" after child was issued).
func ancestorRestriction(for agent: AgentScopeSpec, in agents: [AgentScopeSpec]) -> String? {
    guard let startParent = agent.parent, !startParent.isEmpty else { return nil }
    let byID = Dictionary(uniqueKeysWithValues: agents.map { ($0.id, $0) })
    var visited: Set<String> = [agent.id]
    let childHasWildcard = agent.scopes.contains("*")
    var pid: String? = startParent
    while let cur = pid, !cur.isEmpty, !visited.contains(cur) {
        visited.insert(cur)
        guard let p = byID[cur] else { break }
        if childHasWildcard && !p.scopes.contains("*") {
            return p.name
        }
        pid = p.parent
    }
    return nil
}

// MARK: - Core scope evaluation (mirrors internal/vault/agents.go)

func scopesDeny(_ scopes: [String], server: String, tool: String) -> Bool {
    let srv = "-" + server
    let srvWild = "-" + server + ":*"
    let exact = "-" + server + ":" + tool
    return scopes.contains { $0 == srv || $0 == srvWild || $0 == exact }
}

func scopesDenyServer(_ scopes: [String], server: String) -> Bool {
    let srv = "-" + server
    let srvWild = "-" + server + ":*"
    return scopes.contains { $0 == srv || $0 == srvWild }
}

func scopesAllow(_ scopes: [String], server: String, tool: String) -> Bool {
    if scopesDeny(scopes, server: server, tool: tool) { return false }
    let exact = server + ":" + tool
    let isExplicit = explicitMCPTools.contains(exact)
    for sc in scopes where !sc.hasPrefix("-") {
        if sc == exact || (!isExplicit && (sc == "*" || sc == server || sc == server + ":*")) {
            return true
        }
    }
    return false
}

func scopesUseServer(_ scopes: [String], server: String) -> Bool {
    if scopesDenyServer(scopes, server: server) { return false }
    let prefix = server + ":"
    for sc in scopes where !sc.hasPrefix("-") {
        if sc == "*" || sc == server || sc == server + ":*" {
            return true
        }
        if sc.hasPrefix(prefix) {
            let tool = String(sc.dropFirst(prefix.count))
            if !scopesDeny(scopes, server: server, tool: tool) {
                return true
            }
        }
    }
    return false
}

// MARK: - Effective access states & deny sources

enum AccessDenyReason: Equatable {
    case serverDeny(String)       // "-server"
    case toolDeny(String)         // "-server:tool"
    case allToolsDenied([String]) // all known regular tools individually denied
    case explicitOnly(String)     // "server:tool" requires exact scope
    case notInScopes              // explicit allowlist does not include server/tool
}

struct ToolAccessState: Equatable {
    var isAllowed: Bool
    var canToggle: Bool
    var denyReason: AccessDenyReason?
}

func effectiveToolAccess(scopes: [String], server: String, tool: String) -> ToolAccessState {
    let exact = "\(server):\(tool)"
    if scopesDenyServer(scopes, server: server) {
        return ToolAccessState(isAllowed: false, canToggle: false, denyReason: .serverDeny("-\(server)"))
    }
    let denyExact = "-\(exact)"
    if scopes.contains(denyExact) {
        return ToolAccessState(isAllowed: false, canToggle: true, denyReason: .toolDeny(denyExact))
    }
    if scopesAllow(scopes, server: server, tool: tool) {
        return ToolAccessState(isAllowed: true, canToggle: true, denyReason: nil)
    }
    if explicitMCPTools.contains(exact) {
        return ToolAccessState(isAllowed: false, canToggle: true, denyReason: .explicitOnly(exact))
    }
    return ToolAccessState(isAllowed: false, canToggle: true, denyReason: .notInScopes)
}

struct ServerAccessState: Equatable {
    var isAllowed: Bool
    var isDeniedAtServerLevel: Bool
    var isPartial: Bool
    var allowedCount: Int
    var totalCount: Int
    var deniedTools: [String]
    var denyReason: AccessDenyReason?
}

func effectiveServerAccess(scopes: [String], server: String, toolNames: [String]) -> ServerAccessState {
    let deniedTools = toolLevelDenies(in: scopes, server: server)
    if scopesDenyServer(scopes, server: server) {
        let regularCount = toolNames.filter { !explicitMCPTools.contains("\(server):\($0)") }.count
        return ServerAccessState(
            isAllowed: false,
            isDeniedAtServerLevel: true,
            isPartial: false,
            allowedCount: 0,
            totalCount: regularCount,
            deniedTools: deniedTools,
            denyReason: .serverDeny("-\(server)")
        )
    }

    if toolNames.isEmpty {
        let allowed = scopesUseServer(scopes, server: server)
        return ServerAccessState(
            isAllowed: allowed,
            isDeniedAtServerLevel: false,
            isPartial: allowed && !deniedTools.isEmpty,
            allowedCount: 0,
            totalCount: 0,
            deniedTools: deniedTools,
            denyReason: allowed ? nil : .notInScopes
        )
    }

    let regularTools = toolNames.filter { !explicitMCPTools.contains("\(server):\($0)") }
    let explicitInServer = toolNames.filter { explicitMCPTools.contains("\(server):\($0)") }
    let allowedRegular = regularTools.filter { scopesAllow(scopes, server: server, tool: $0) }.count
    let allowedExplicit = explicitInServer.filter { scopesAllow(scopes, server: server, tool: $0) }.count
    let totalAllowed = allowedRegular + allowedExplicit
    let effectiveTotal = regularTools.count + allowedExplicit

    if totalAllowed == 0 {
        let reason: AccessDenyReason
        if !deniedTools.isEmpty && scopesHasServerGrant(scopes, server: server) {
            reason = .allToolsDenied(deniedTools)
        } else {
            reason = .notInScopes
        }
        return ServerAccessState(
            isAllowed: false,
            isDeniedAtServerLevel: false,
            isPartial: false,
            allowedCount: 0,
            totalCount: effectiveTotal,
            deniedTools: deniedTools,
            denyReason: reason
        )
    }

    let partial = (!regularTools.isEmpty && allowedRegular < regularTools.count) || !deniedTools.isEmpty
    return ServerAccessState(
        isAllowed: true,
        isDeniedAtServerLevel: false,
        isPartial: partial,
        allowedCount: totalAllowed,
        totalCount: effectiveTotal,
        deniedTools: deniedTools,
        denyReason: nil
    )
}

/// Returns sorted unique tool names combining live server tools with any tools referenced in agent scopes.
func mergedServerTools(server: String, toolNames: [String], scopes: [String]) -> [String] {
    var set = Set(toolNames)
    let allowPrefix = server + ":"
    let denyPrefix = "-" + server + ":"
    for sc in scopes {
        if sc.hasPrefix(allowPrefix) {
            let t = String(sc.dropFirst(allowPrefix.count))
            if !t.isEmpty && t != "*" { set.insert(t) }
        } else if sc.hasPrefix(denyPrefix) {
            let t = String(sc.dropFirst(denyPrefix.count))
            if !t.isEmpty && t != "*" { set.insert(t) }
        }
    }
    return set.sorted()
}

private func scopesHasServerGrant(_ scopes: [String], server: String) -> Bool {
    scopes.contains { $0 == "*" || $0 == server || $0 == "\(server):*" }
}

private func toolLevelDenies(in scopes: [String], server: String) -> [String] {
    let prefix = "-\(server):"
    return scopes.filter { sc in
        sc.hasPrefix(prefix) && sc != "-\(server):*"
    }
}

private func dedupePreservingOrder(_ list: [String]) -> [String] {
    var seen = Set<String>()
    var out: [String] = []
    for item in list where !seen.contains(item) {
        seen.insert(item)
        out.append(item)
    }
    return out
}

// MARK: - Scope mutations

/// Computes the next scopes array after toggling an entire server on or off for an agent.
/// Always returns a non-empty array accepted by PUT /api/agents/{id}/scopes.
func togglingServer(_ scopes: [String], server: String, allow: Bool, knownTools: [String] = []) -> [String] {
    let denySrv = "-\(server)"
    let denySrvWild = "-\(server):*"
    let allowPrefix = "\(server):"
    let denyPrefix = "-\(server):"

    if !allow {
        if scopes.contains("*") {
            var next = scopes.filter { $0 != denySrvWild }
            if !next.contains(denySrv) {
                next.append(denySrv)
            }
            return dedupePreservingOrder(next)
        }
        // Explicit allowlist: remove grants and tool-level denies for this server.
        let next = scopes.filter { sc in
            sc != server && sc != "\(server):*" && !sc.hasPrefix(allowPrefix)
                && sc != denySrv && sc != denySrvWild && !sc.hasPrefix(denyPrefix)
        }
        if next.isEmpty {
            return [denySrv]
        }
        return dedupePreservingOrder(next)
    }

    // Turning server ON:
    let wasAllToolsDenied = !scopesDenyServer(scopes, server: server)
        && !knownTools.isEmpty
        && !effectiveServerAccess(scopes: scopes, server: server, toolNames: knownTools).isAllowed
        && scopesHasServerGrant(scopes, server: server)

    var next = scopes.filter { sc in
        if sc == denySrv || sc == denySrvWild { return false }
        if wasAllToolsDenied && sc.hasPrefix(denyPrefix) { return false }
        return true
    }

    if !scopesHasServerGrant(next, server: server) {
        // Adding server-level grant subsumes non-explicit server:tool entries.
        next = next.filter { sc in
            if sc.hasPrefix(allowPrefix) && !explicitMCPTools.contains(sc) {
                return false
            }
            return true
        }
        next.append(server)
    }

    return dedupePreservingOrder(next)
}

/// Computes the next scopes array after toggling a single tool on or off for an agent.
/// No-op if the server itself is denied at server level (-server).
func togglingTool(_ scopes: [String], server: String, tool: String, allow: Bool) -> [String] {
    if scopesDenyServer(scopes, server: server) {
        return scopes
    }
    let exact = "\(server):\(tool)"
    let denyExact = "-\(exact)"
    let isExplicit = explicitMCPTools.contains(exact)

    if !allow {
        if isExplicit {
            let next = scopes.filter { $0 != exact }
            return next.isEmpty ? [denyExact] : dedupePreservingOrder(next)
        }
        if scopesHasServerGrant(scopes, server: server) {
            var next = scopes
            if !next.contains(denyExact) {
                next.append(denyExact)
            }
            return dedupePreservingOrder(next)
        }
        let next = scopes.filter { $0 != exact }
        return next.isEmpty ? [denyExact] : dedupePreservingOrder(next)
    }

    // Turning tool ON:
    var next = scopes.filter { $0 != denyExact }
    if isExplicit || !scopesHasServerGrant(next, server: server) {
        if !next.contains(exact) {
            next.append(exact)
        }
    }
    return dedupePreservingOrder(next)
}

// MARK: - Bilingual display & accessibility helpers

/// Friendly display name for an agent token, showing integration title when applicable.
func agentDisplayTitle(_ name: String, integrations: [(name: String, title: String)]) -> String {
    if let it = integrations.first(where: { $0.name == name }) {
        return "\(it.title) (\(name))"
    }
    if name.hasPrefix("ccp-") {
        let profile = String(name.dropFirst(4))
        return "Claude Code · \(profile) (\(name))"
    }
    return name
}

/// Bilingual hint explaining immediate blocking, new session refresh, and per-token scope semantics.
func accessHintText(ru: Bool) -> String {
    ru
        ? "Вызовы блокируются сразу, а из списка инструментов агента сервер исчезнет в новой сессии. Доступ задаётся на токен: выключение для claude касается всех его сессий (у раздельных профилей Claude свои токены ccp-<профиль>)."
        : "Calls are blocked immediately; the server disappears from the agent's tool list in a new session. Access is set per token: turning off for claude applies to all its sessions (separate Claude profiles use their own ccp-<profile> tokens)."
}

/// Accessible label for a server-level toggle (includes both agent and server names).
func serverToggleAccessibilityLabel(agent: String, server: String, ru: Bool) -> String {
    ru
        ? "Доступ агента \(agent) к серверу \(server)"
        : "Access to server \(server) for agent \(agent)"
}

/// Accessible label for a tool-level toggle (includes agent, server, and tool names).
func toolToggleAccessibilityLabel(agent: String, server: String, tool: String, ru: Bool) -> String {
    ru
        ? "Доступ агента \(agent) к инструменту \(server):\(tool)"
        : "Access to tool \(server):\(tool) for agent \(agent)"
}

/// Short bilingual explanation of a server's effective access and deny source for one agent.
func serverAccessCaption(_ state: ServerAccessState, ru: Bool) -> String {
    if let reason = state.denyReason {
        switch reason {
        case .serverDeny(let sc):
            return ru ? "Запрет \(sc)" : "Denied by \(sc)"
        case .allToolsDenied(let list):
            let joined = list.joined(separator: ", ")
            return ru ? "Запрещены все инструменты (\(joined))" : "All tools denied (\(joined))"
        case .notInScopes:
            return ru ? "Не входит в права токена" : "Not in token scopes"
        case .toolDeny(let sc):
            return ru ? "Запрет \(sc)" : "Denied by \(sc)"
        case .explicitOnly(let sc):
            return ru ? "Только по точному праву (\(sc))" : "Explicit scope only (\(sc))"
        }
    }
    if state.isPartial {
        var parts: [String] = []
        if state.totalCount > 0 {
            parts.append(ru ? "\(state.allowedCount) из \(state.totalCount) инстр." : "\(state.allowedCount) of \(state.totalCount) tools")
        }
        if !state.deniedTools.isEmpty {
            let list = state.deniedTools.joined(separator: ", ")
            parts.append(ru ? "запрет: \(list)" : "denied: \(list)")
        }
        return parts.joined(separator: " · ")
    }
    if state.totalCount > 0 {
        return ru ? "Все инструменты (\(state.totalCount))" : "All tools (\(state.totalCount))"
    }
    return ru ? "Доступен" : "Allowed"
}

/// Short bilingual explanation of a tool's deny source (nil when allowed).
func toolAccessCaption(_ state: ToolAccessState, ru: Bool) -> String? {
    guard let reason = state.denyReason else { return nil }
    switch reason {
    case .serverDeny(let sc):
        return ru ? "Запрещён на уровне сервера (\(sc))" : "Denied at server level (\(sc))"
    case .toolDeny(let sc):
        return ru ? "Запрет \(sc)" : "Denied by \(sc)"
    case .explicitOnly(let sc):
        return ru ? "Только по точному праву (\(sc))" : "Explicit scope only (\(sc))"
    case .notInScopes:
        return ru ? "Не входит в права токена" : "Not in token scopes"
    case .allToolsDenied:
        return ru ? "Запрещён" : "Denied"
    }
}

/// Summary of an agent's effective scopes, including inherited denies and their source ancestor.
func agentEffectiveScopesSummary(_ agent: AgentScopeSpec, in all: [AgentScopeSpec], ru: Bool) -> String {
    let base = (ru ? "права: " : "scopes: ") + agent.scopes.joined(separator: ", ")
    var extras: [String] = []
    let inh = inheritedDenies(for: agent, in: all)
    if !inh.isEmpty {
        // Group inherited denies by source ancestor while preserving order.
        var order: [String] = []
        var bySource: [String: [String]] = [:]
        for item in inh {
            if bySource[item.source] == nil { order.append(item.source) }
            bySource[item.source, default: []].append(item.scope)
        }
        for src in order {
            let list = (bySource[src] ?? []).joined(separator: ", ")
            extras.append(ru ? "запрет от \(src): \(list)" : "denied by \(src): \(list)")
        }
    }
    if let restrictedBy = ancestorRestriction(for: agent, in: all) {
        extras.append(ru ? "ограничен родителем \(restrictedBy)" : "restricted by parent \(restrictedBy)")
    }
    if extras.isEmpty { return base }
    return base + " · " + extras.joined(separator: " · ")
}
