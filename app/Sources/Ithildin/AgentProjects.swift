import Foundation

/// Minimal archive project record decoupled from SwiftUI so Checks can test project logic directly.
struct ArchiveProjectSpec: Equatable, Hashable {
    var name: String
    var path: String
    var threads: Int
}

/// Effective project restriction mirroring vault.ProjectScope.
/// When restricted is false, all projects are allowed.
/// When restricted is true and allowed is empty, access is deny-all (never unrestricted).
struct AgentProjectScope: Equatable, Hashable {
    var restricted: Bool
    var allowed: [String]

    static let unrestricted = AgentProjectScope(restricted: false, allowed: [])

    var isDenyAll: Bool { restricted && allowed.isEmpty }

    func allows(_ path: String) -> Bool {
        if !restricted { return true }
        if path.isEmpty || path == "(none)" { return false }
        return allowed.contains(path)
    }
}

/// Intersects a project scope with a raw project list (empty list leaves scope unchanged).
func intersectProjectScope(_ scope: AgentProjectScope, with projects: [String]) -> AgentProjectScope {
    if projects.isEmpty { return scope }
    let cleaned = Array(Set(projects.filter { !$0.isEmpty && $0 != "(none)" })).sorted()
    if !scope.restricted {
        return AgentProjectScope(restricted: true, allowed: cleaned)
    }
    let set = Set(cleaned)
    return AgentProjectScope(restricted: true, allowed: scope.allowed.filter { set.contains($0) }.sorted())
}

/// Intersects two effective project scopes, preserving deny-all when both are restricted with empty overlap.
func intersectTwoProjectScopes(_ a: AgentProjectScope, _ b: AgentProjectScope) -> AgentProjectScope {
    if !a.restricted { return b }
    if !b.restricted { return a }
    let setB = Set(b.allowed)
    return AgentProjectScope(restricted: true, allowed: a.allowed.filter { setB.contains($0) }.sorted())
}

/// Ancestor-level project restriction computed across all parents (cycle-safe).
struct AncestorProjectRestriction: Equatable, Hashable {
    var scope: AgentProjectScope
    var nearestRestrictingAncestor: String?
}

/// Computes the combined project restriction from all ancestors of an agent (nearest ancestor first, cycle-safe).
func ancestorProjectRestriction(for agent: AgentScopeSpec, in agents: [AgentScopeSpec]) -> AncestorProjectRestriction {
    guard let startParent = agent.parent, !startParent.isEmpty else {
        return AncestorProjectRestriction(scope: .unrestricted, nearestRestrictingAncestor: nil)
    }
    let byID = Dictionary(uniqueKeysWithValues: agents.map { ($0.id, $0) })
    var visited: Set<String> = [agent.id]
    var scope = AgentProjectScope.unrestricted
    var nearest: String?
    var pid: String? = startParent
    while let cur = pid, !cur.isEmpty, !visited.contains(cur) {
        visited.insert(cur)
        guard let p = byID[cur] else { break }
        if !p.projects.isEmpty {
            if nearest == nil { nearest = p.name }
            scope = intersectProjectScope(scope, with: p.projects)
        }
        pid = p.parent
    }
    return AncestorProjectRestriction(scope: scope, nearestRestrictingAncestor: nearest)
}

/// Computes an agent's effective project scope by intersecting its own projects with all ancestors.
func effectiveProjectScope(for agent: AgentScopeSpec, in agents: [AgentScopeSpec]) -> AgentProjectScope {
    let own = intersectProjectScope(.unrestricted, with: agent.projects)
    let anc = ancestorProjectRestriction(for: agent, in: agents).scope
    return intersectTwoProjectScopes(own, anc)
}

/// Reports whether an agent's project restriction may be cleared to "all projects".
func canClearProjects(for agent: AgentScopeSpec, in agents: [AgentScopeSpec]) -> Bool {
    !ancestorProjectRestriction(for: agent, in: agents).scope.restricted
}

/// Filters archive projects to valid absolute project paths (excluding "(none)" and duplicates).
func validArchiveProjects(_ projects: [ArchiveProjectSpec]) -> [ArchiveProjectSpec] {
    var seen = Set<String>()
    var out: [ArchiveProjectSpec] = []
    for p in projects {
        guard p.path.hasPrefix("/"), p.path != "(none)", !seen.contains(p.path) else { continue }
        seen.insert(p.path)
        out.append(p)
    }
    return out
}

/// Normalizes a user-typed folder path: trims whitespace, expands ~, requires an absolute path != "(none)".
func normalizeInputProjectPath(_ raw: String, home: String) -> String? {
    let trimmed = raw.trimmingCharacters(in: .whitespacesAndNewlines)
    guard !trimmed.isEmpty, trimmed != "(none)" else { return nil }
    var expanded = trimmed
    if expanded == "~", !home.isEmpty {
        expanded = home
    } else if expanded.hasPrefix("~/"), !home.isEmpty {
        let base = home.hasSuffix("/") ? String(home.dropLast()) : home
        expanded = base + "/" + String(expanded.dropFirst(2))
    }
    guard expanded.hasPrefix("/") else { return nil }
    let standardized = URL(fileURLWithPath: expanded).standardizedFileURL.path
    guard standardized.hasPrefix("/"), standardized != "(none)" else { return nil }
    return standardized
}

/// Produces short display names for project paths, disambiguating duplicate basenames with their parent directory.
func shortProjectLabels(for paths: [String]) -> [String: String] {
    let unique = Array(Set(paths))
    var baseCounts: [String: Int] = [:]
    var bases: [String: String] = [:]
    for p in unique {
        let base = p == "/" ? "/" : URL(fileURLWithPath: p).lastPathComponent
        bases[p] = base.isEmpty ? p : base
        baseCounts[bases[p]!, default: 0] += 1
    }
    var out: [String: String] = [:]
    var twoSegCounts: [String: Int] = [:]
    var twoSegs: [String: String] = [:]
    for p in unique {
        let base = bases[p]!
        if (baseCounts[base] ?? 0) <= 1 {
            out[p] = base
        } else {
            let parent = URL(fileURLWithPath: p).deletingLastPathComponent().lastPathComponent
            let label = (parent.isEmpty || parent == "/") ? p : "\(parent)/\(base)"
            twoSegs[p] = label
            twoSegCounts[label, default: 0] += 1
        }
    }
    for (p, label) in twoSegs {
        out[p] = (twoSegCounts[label] ?? 0) <= 1 ? label : p
    }
    return out
}

/// One selectable project row inside the project picker UI.
struct ProjectCandidate: Equatable, Hashable, Identifiable {
    var id: String { path }
    var path: String
    var label: String
    var threads: Int?
    var fromArchive: Bool
}

/// Complete initial state for editing an existing agent's project restrictions.
struct ProjectEditorState: Equatable {
    var canClear: Bool
    var canAddCustom: Bool
    var restrictingAncestor: String?
    var ancestorDenyAll: Bool
    var candidates: [ProjectCandidate]
    var blockedByParent: [String]
    var initialRestricted: Bool
    var initialSelected: [String]
}

/// Builds the editor model for an existing agent, enforcing parent restrictions for child tokens.
func buildProjectEditorState(
    for agent: AgentScopeSpec,
    in agents: [AgentScopeSpec],
    archiveProjects: [ArchiveProjectSpec]
) -> ProjectEditorState {
    let anc = ancestorProjectRestriction(for: agent, in: agents)
    let eff = effectiveProjectScope(for: agent, in: agents)
    let validArchive = validArchiveProjects(archiveProjects)
    let archiveByPath = Dictionary(uniqueKeysWithValues: validArchive.map { ($0.path, $0) })

    if anc.scope.restricted {
        let labels = shortProjectLabels(for: anc.scope.allowed)
        let candidates = anc.scope.allowed.map { path -> ProjectCandidate in
            if let arch = archiveByPath[path] {
                return ProjectCandidate(path: path, label: arch.name.isEmpty ? (labels[path] ?? path) : arch.name, threads: arch.threads, fromArchive: true)
            }
            return ProjectCandidate(path: path, label: labels[path] ?? path, threads: nil, fromArchive: false)
        }
        let blocked = agent.projects.filter { !anc.scope.allows($0) }
        return ProjectEditorState(
            canClear: false,
            canAddCustom: false,
            restrictingAncestor: anc.nearestRestrictingAncestor,
            ancestorDenyAll: anc.scope.isDenyAll,
            candidates: candidates,
            blockedByParent: blocked,
            initialRestricted: true,
            initialSelected: eff.allowed
        )
    }

    // Unrestricted ancestors (or root token): show custom already-selected paths first, then archive projects.
    let customPaths = agent.projects.filter { archiveByPath[$0] == nil }
    let allPaths = customPaths + validArchive.map(\.path)
    let labels = shortProjectLabels(for: allPaths)
    var candidates: [ProjectCandidate] = customPaths.map { path in
        ProjectCandidate(path: path, label: labels[path] ?? path, threads: nil, fromArchive: false)
    }
    candidates += validArchive.map { arch in
        let label = arch.name.isEmpty ? (labels[arch.path] ?? arch.path) : arch.name
        return ProjectCandidate(path: arch.path, label: label, threads: arch.threads, fromArchive: true)
    }
    return ProjectEditorState(
        canClear: true,
        canAddCustom: true,
        restrictingAncestor: nil,
        ancestorDenyAll: false,
        candidates: candidates,
        blockedByParent: [],
        initialRestricted: !agent.projects.isEmpty,
        initialSelected: agent.projects
    )
}

// MARK: - Bilingual display & accessibility helpers

struct AgentProjectSummary: Equatable {
    var text: String
    var isRestricted: Bool
    var isConflict: Bool
    var fullPaths: [String]
}

/// Concise bilingual summary of an agent's effective project restriction for the token list row.
func agentProjectSummary(for agent: AgentScopeSpec, in agents: [AgentScopeSpec], ru: Bool) -> AgentProjectSummary {
    let anc = ancestorProjectRestriction(for: agent, in: agents)
    let eff = effectiveProjectScope(for: agent, in: agents)

    if !eff.restricted {
        return AgentProjectSummary(
            text: ru ? "проекты: все" : "projects: all",
            isRestricted: false,
            isConflict: false,
            fullPaths: []
        )
    }

    if eff.isDenyAll {
        let src = anc.nearestRestrictingAncestor ?? (ru ? "родителем" : "parent")
        let text = ru
            ? "проекты: нет доступных (конфликт с \(src))"
            : "projects: none allowed (conflict with \(src))"
        return AgentProjectSummary(text: text, isRestricted: true, isConflict: true, fullPaths: [])
    }

    let labels = shortProjectLabels(for: eff.allowed)
    let names = eff.allowed.map { labels[$0] ?? $0 }
    let shown: String
    if names.count <= 3 {
        shown = names.joined(separator: ", ")
    } else {
        let head = names.prefix(2).joined(separator: ", ")
        let more = names.count - 2
        shown = ru ? "\(head) и ещё \(more)" : "\(head) +\(more) more"
    }

    let inheritedOnly = agent.projects.isEmpty && anc.scope.restricted
    let prefix: String
    if inheritedOnly, let src = anc.nearestRestrictingAncestor {
        prefix = ru ? "проекты (от \(src)): " : "projects (from \(src)): "
    } else {
        prefix = ru ? "проекты: " : "projects: "
    }
    return AgentProjectSummary(text: prefix + shown, isRestricted: true, isConflict: false, fullPaths: eff.allowed)
}

/// Button title for opening the project restriction editor for an agent.
func projectsButtonTitle(for agent: AgentScopeSpec, in agents: [AgentScopeSpec], ru: Bool) -> String {
    let eff = effectiveProjectScope(for: agent, in: agents)
    if !eff.restricted {
        return ru ? "Проекты" : "Projects"
    }
    return ru ? "Проекты (\(eff.allowed.count))" : "Projects (\(eff.allowed.count))"
}

/// Accessible label for the projects configuration button.
func projectsButtonAccessibilityLabel(agent: String, ru: Bool) -> String {
    ru
        ? "Настроить разрешённые проекты для \(agent)"
        : "Configure allowed projects for \(agent)"
}

/// Bilingual hint explaining canonical resolution and immediate enforcement.
func projectRestrictionHint(ru: Bool) -> String {
    ru
        ? "Ограничение сразу действует на поиск и чтение архива чатов, живые сессии и поток событий. Подпапки и git worktree приводятся к корню репозитория."
        : "Restrictions apply immediately to chat archive search and reading, live sessions, and event streams. Subfolders and git worktrees are resolved to the repository root."
}

// MARK: - Agent grouping & unified access summary

/// Reports whether this token belongs to a separate Claude Code profile (ccp-<profile>), excluding its proxy token.
func isClaudeProfileAgent(_ agent: AgentScopeSpec) -> Bool {
    agent.name.hasPrefix("ccp-") && !isProxyOnlyAgent(agent)
}

/// Non-proxy tokens for separate Claude Code profiles, preserving order.
func claudeProfileAgents(from agents: [AgentScopeSpec]) -> [AgentScopeSpec] {
    rootAgents(from: agents).filter { isClaudeProfileAgent($0) }
}

/// Top-level custom/external client tokens: excludes built-in integrations, Claude profiles, and proxy-only tokens.
func externalClientAgents(from agents: [AgentScopeSpec], integrationNames: Set<String>) -> [AgentScopeSpec] {
    rootAgents(from: agents).filter { ag in
        !isProxyOnlyAgent(ag) && !integrationNames.contains(ag.name) && !isClaudeProfileAgent(ag)
    }
}

/// System masking-only proxy tokens, preserving order.
func proxyOnlyAgents(from agents: [AgentScopeSpec]) -> [AgentScopeSpec] {
    rootAgents(from: agents).filter { isProxyOnlyAgent($0) }
}

/// Compact combined access summary (MCP servers + projects) for an agent row.
struct UnifiedAccessSummary: Equatable {
    var text: String
    var isRestricted: Bool
    var isConflict: Bool
    var tooltip: String
}

func unifiedAccessSummary(
    for agent: AgentScopeSpec,
    in agents: [AgentScopeSpec],
    activeServers: [(name: String, tools: [String])],
    ru: Bool
) -> UnifiedAccessSummary {
    let proj = agentProjectSummary(for: agent, in: agents, ru: ru)
    let src = agentChatSourcesSummary(for: agent, in: agents, ru: ru)
    var parts: [String] = []
    var serversRestricted = false

    if !activeServers.isEmpty {
        let allowedCount = activeServers.filter {
            effectiveServerAccess(scopes: agent.scopes, server: $0.name, toolNames: $0.tools).isAllowed
        }.count
        let anyPartial = activeServers.contains {
            effectiveServerAccess(scopes: agent.scopes, server: $0.name, toolNames: $0.tools).isPartial
        }
        if allowedCount == activeServers.count && !anyPartial {
            parts.append(ru ? "Все серверы (\(allowedCount))" : "All servers (\(allowedCount))")
        } else {
            serversRestricted = true
            parts.append(ru ? "Серверы: \(allowedCount)/\(activeServers.count)" : "Servers: \(allowedCount)/\(activeServers.count)")
        }
    }

    parts.append(proj.text)
    if src.isRestricted {
        parts.append(src.text)
    }

    var tipParts: [String] = [agentEffectiveScopesSummary(agent, in: agents, ru: ru)]
    if !proj.fullPaths.isEmpty {
        tipParts.append(proj.fullPaths.joined(separator: "\n"))
    }
    if src.isRestricted {
        tipParts.append(src.text)
    }
    return UnifiedAccessSummary(
        text: parts.joined(separator: " · "),
        isRestricted: serversRestricted || proj.isRestricted || src.isRestricted,
        isConflict: proj.isConflict || src.isConflict,
        tooltip: tipParts.joined(separator: "\n")
    )
}
