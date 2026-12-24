// Self-check for Plural.swift and Links.swift, run by build-app.sh.
import Foundation

let ru = [0: "серверов", 1: "сервер", 2: "сервера", 4: "сервера", 5: "серверов", 11: "серверов", 12: "серверов",
          14: "серверов", 21: "сервер", 22: "сервера", 25: "серверов", 101: "сервер", 111: "серверов", 112: "серверов"]
for (n, want) in ru {
    precondition(ruForm(n, "сервер", "сервера", "серверов") == want, "ruForm(\(n))")
}
for (n, want) in [0: "servers", 1: "server", 2: "servers", 21: "servers"] {
    precondition(enForm(n, "server", "servers") == want, "enForm(\(n))")
}

let links: [String: String?] = [
    "ithildin://approval/0a1b2c3d4e5f": "0a1b2c3d4e5f",
    "ITHILDIN://Approval/0A1B2C3D4E5F": "0a1b2c3d4e5f",
    "ithildin://approval/0a1b2c3d4e5f?allow=1": "0a1b2c3d4e5f",
    "ithildin://approval/": nil,
    "ithildin://approval": nil,
    "ithildin://approval/xyz": nil,
    "ithildin://approval/0a1b/allow": nil,
    "ithildin://approval/%2e%2e": nil,
    "ithildin://approve/0a1b2c3d4e5f": nil,
    "ithildin:approval/0a1b2c3d4e5f": nil,
    "https://approval/0a1b2c3d4e5f": nil,
    "ithildin://approval/" + String(repeating: "a", count: 65): nil,
]
for (s, want) in links {
    precondition(approvalID(URL(string: s)!) == want, "approvalID(\(s))")
}

// Effective approval mode and UI explanations: none, writes, all and explicit overrides.
precondition(effectiveApprovalMode(nil) == "none")
precondition(effectiveApprovalMode("") == "none")
precondition(effectiveApprovalMode("none") == "none")
precondition(effectiveApprovalMode("writes") == "writes")
precondition(effectiveApprovalMode("all") == "all")
precondition(effectiveApprovalMode("unknown") == "none")

let ov = effectiveOverrides(writeTools: ["send", "both"], readTools: ["both", "list"])
precondition(ov.ask == ["send"], "read_tools takes precedence over write_tools")
precondition(ov.skip == ["both", "list"])

let sNone = ApprovalSpec(kind: "stdio", enabled: true, draft: false, approval: nil, writeTools: [], readTools: [])
let sNoneAsk = ApprovalSpec(kind: "stdio", enabled: true, draft: false, approval: "none", writeTools: ["send_mail"], readTools: [])
let sWrites = ApprovalSpec(kind: "http", enabled: true, draft: false, approval: "writes", writeTools: ["sync"], readTools: ["ping"])
let sAll = ApprovalSpec(kind: "stdio", enabled: true, draft: false, approval: "all", writeTools: [], readTools: [])
let sAllSkip = ApprovalSpec(kind: "stdio", enabled: true, draft: false, approval: "all", writeTools: [], readTools: ["list_items"])
let sBuiltin = ApprovalSpec(kind: "builtin", enabled: true, draft: false, approval: nil, writeTools: ["remember"], readTools: [])

for ru in [false, true] {
    let noneExp = approvalServerExplanation(sNone, ru: ru)
    precondition(noneExp.contains("none"), "none explanation must name effective mode")

    let writesExp = approvalServerExplanation(sWrites, ru: ru)
    precondition(writesExp.contains("writes"), "writes explanation must name effective mode")
    precondition(writesExp.contains("sync") && writesExp.contains("ping"), "writes explanation must show overrides")
    precondition(ru ? writesExp.contains("недоверен") : writesExp.contains("untrusted"), "writes explanation must warn about untrusted upstream hints")

    let allSkipExp = approvalServerExplanation(sAllSkip, ru: ru)
    precondition(allSkipExp.contains("all") && allSkipExp.contains("list_items"), "all explanation must show read_tools override")

    let pickerHelp = approvalPickerHelp(ru: ru)
    precondition(ru ? pickerHelp.contains("недоверен") : pickerHelp.contains("untrusted"), "picker help must warn about untrusted hints")

    let ovNone = approvalOverviewSummary([sNone, sBuiltin], ru: ru)
    precondition(ovNone.warns && ovNone.text.contains("none"), "all-none overview must warn and show none")
    precondition(!approvalsEmptyHint([sNone, sBuiltin], ru: ru).contains("create or delete"), "empty hint must not promise writes gating when all servers are none")

    let ovNoneAsk = approvalOverviewSummary([sNoneAsk, sBuiltin], ru: ru)
    precondition(!ovNoneAsk.warns && ovNoneAsk.text.contains("none: 1"), "none with write_tools must show override")
    precondition(approvalsEmptyHint([sNoneAsk, sBuiltin], ru: ru) != approvalsEmptyHint([sNone, sBuiltin], ru: ru), "none with write_tools must not say all servers never ask")

    let ovAll = approvalOverviewSummary([sAll, sBuiltin], ru: ru)
    precondition(!ovAll.warns && ovAll.text.contains("all"), "all overview must show all")

    let ovMixed = approvalOverviewSummary([sNone, sWrites, sAllSkip, sBuiltin], ru: ru)
    precondition(!ovMixed.warns && ovMixed.text.contains("all: 1") && ovMixed.text.contains("writes: 1") && ovMixed.text.contains("none: 1"), "mixed overview must show all effective counts")
    precondition(ovMixed.detail != nil && (ru ? ovMixed.detail!.contains("недоверен") : ovMixed.detail!.contains("untrusted")), "mixed overview with writes must warn about untrusted hints")
}

// MARK: - AgentScopes checks (issue #130)

// 1. Proxy-only detection
precondition(isProxyOnlyAgent(AgentScopeSpec(id: "1", name: "claude-proxy", scopes: ["proxy"], parent: nil)))
precondition(isProxyOnlyAgent(AgentScopeSpec(id: "2", name: "ccp-work-proxy", scopes: ["proxy"], parent: nil)))
precondition(!isProxyOnlyAgent(AgentScopeSpec(id: "3", name: "claude", scopes: ["*"], parent: nil)))
precondition(!isProxyOnlyAgent(AgentScopeSpec(id: "4", name: "claude-proxy", scopes: ["proxy", "chats"], parent: nil)))

// 2. Wildcard agent: server & tool toggles
let wildOff = togglingServer(["*"], server: "gitlab", allow: false, knownTools: ["list", "create"])
precondition(wildOff == ["*", "-gitlab"], "toggling server off on wildcard adds -server")
let wildOffState = effectiveServerAccess(scopes: wildOff, server: "gitlab", toolNames: ["list", "create"])
precondition(!wildOffState.isAllowed && wildOffState.isDeniedAtServerLevel && wildOffState.denyReason == .serverDeny("-gitlab"))
let wildOffTool = effectiveToolAccess(scopes: wildOff, server: "gitlab", tool: "list")
precondition(!wildOffTool.isAllowed && !wildOffTool.canToggle && wildOffTool.denyReason == .serverDeny("-gitlab"))
precondition(togglingTool(wildOff, server: "gitlab", tool: "list", allow: true) == wildOff, "cannot enable tool while server is denied")
// Other servers remain allowed
precondition(effectiveServerAccess(scopes: wildOff, server: "sentry", toolNames: ["search"]).isAllowed)

let wildOn = togglingServer(wildOff, server: "gitlab", allow: true, knownTools: ["list", "create"])
precondition(wildOn == ["*"], "toggling server back on removes -server")

// Per-tool deny on wildcard
let toolOff = togglingTool(["*"], server: "gitlab", tool: "create", allow: false)
precondition(toolOff == ["*", "-gitlab:create"])
let partialSrv = effectiveServerAccess(scopes: toolOff, server: "gitlab", toolNames: ["list", "create"])
precondition(partialSrv.isAllowed && partialSrv.isPartial && partialSrv.allowedCount == 1 && partialSrv.totalCount == 2)
let deniedToolState = effectiveToolAccess(scopes: toolOff, server: "gitlab", tool: "create")
precondition(!deniedToolState.isAllowed && deniedToolState.canToggle && deniedToolState.denyReason == .toolDeny("-gitlab:create"))
let toolBackOn = togglingTool(toolOff, server: "gitlab", tool: "create", allow: true)
precondition(toolBackOn == ["*"])

// All tools individually denied -> turning server ON clears per-tool denies
let allToolsOff = ["*", "-gitlab:list", "-gitlab:create"]
let allToolsOffState = effectiveServerAccess(scopes: allToolsOff, server: "gitlab", toolNames: ["list", "create"])
precondition(!allToolsOffState.isAllowed && !allToolsOffState.isDeniedAtServerLevel)
precondition(togglingServer(allToolsOff, server: "gitlab", allow: true, knownTools: ["list", "create"]) == ["*"])

// 3. Explicit allowlist agent (without "*")
let explicitStateOff = effectiveServerAccess(scopes: ["chats"], server: "gitlab", toolNames: ["list", "create"])
precondition(!explicitStateOff.isAllowed && explicitStateOff.denyReason == .notInScopes)
let explicitAdded = togglingServer(["chats"], server: "gitlab", allow: true, knownTools: ["list", "create"])
precondition(explicitAdded == ["chats", "gitlab"], "enabling missing server on explicit list adds server grant")
let explicitRemoved = togglingServer(explicitAdded, server: "gitlab", allow: false, knownTools: ["list", "create"])
precondition(explicitRemoved == ["chats"], "disabling server on explicit list removes it when other scopes remain")

// Single-scope explicit allowlist must never become empty
let singleOff = togglingServer(["gitlab"], server: "gitlab", allow: false, knownTools: ["list"])
precondition(singleOff == ["-gitlab"], "disabling last explicit scope produces non-empty -server")
let singleBackOn = togglingServer(singleOff, server: "gitlab", allow: true, knownTools: ["list"])
precondition(singleBackOn == ["gitlab"], "re-enabling restores explicit server scope")

// Tool toggle on explicit allowlist
let explicitOneTool = togglingTool(["chats"], server: "gitlab", tool: "list", allow: true)
precondition(explicitOneTool == ["chats", "gitlab:list"])
let explicitPartial = effectiveServerAccess(scopes: explicitOneTool, server: "gitlab", toolNames: ["list", "create"])
precondition(explicitPartial.isAllowed && explicitPartial.isPartial && explicitPartial.allowedCount == 1 && explicitPartial.totalCount == 2)
precondition(togglingTool(explicitOneTool, server: "gitlab", tool: "list", allow: false) == ["chats"])
precondition(togglingTool(["gitlab:list"], server: "gitlab", tool: "list", allow: false) == ["-gitlab:list"])

// 4. Built-in explicitTools (ithil:issue_agent)
let ithilTools = ["status", "remember", "issue_agent", "revoke_agent", "agent_approvals"]
let ithilWild = effectiveServerAccess(scopes: ["*"], server: "ithil", toolNames: ithilTools)
precondition(ithilWild.isAllowed && !ithilWild.isPartial && ithilWild.allowedCount == 2 && ithilWild.totalCount == 2)
let issueToolState = effectiveToolAccess(scopes: ["*"], server: "ithil", tool: "issue_agent")
precondition(!issueToolState.isAllowed && issueToolState.canToggle && issueToolState.denyReason == .explicitOnly("ithil:issue_agent"))
let issueGranted = togglingTool(["*"], server: "ithil", tool: "issue_agent", allow: true)
precondition(issueGranted == ["*", "ithil:issue_agent"])
precondition(effectiveToolAccess(scopes: issueGranted, server: "ithil", tool: "issue_agent").isAllowed)
precondition(togglingTool(issueGranted, server: "ithil", tool: "issue_agent", allow: false) == ["*"])

// 5. Merged tools include offline scope-referenced tools
let merged = mergedServerTools(server: "gitlab", toolNames: [], scopes: ["*", "-gitlab:create_issue", "gitlab:list_issues"])
precondition(merged == ["create_issue", "list_issues"])

// 6. Parent/child hierarchy, inherited denies & cycle safety
let pAgent = AgentScopeSpec(id: "p1", name: "office", scopes: ["*", "-gitlab"], parent: nil)
let cAgent = AgentScopeSpec(id: "c1", name: "office/worker", scopes: ["*", "-sentry:delete"], parent: "p1")
let gcAgent = AgentScopeSpec(id: "g1", name: "office/worker/sub", scopes: ["*"], parent: "c1")
let otherAgent = AgentScopeSpec(id: "o1", name: "claude", scopes: ["*"], parent: nil)
let allAgents = [pAgent, cAgent, gcAgent, otherAgent]

precondition(rootAgents(from: allAgents).map(\.id) == ["p1", "o1"])
precondition(childAgents(of: "p1", in: allAgents).map(\.id) == ["c1", "g1"])
let gcDenies = inheritedDenies(for: gcAgent, in: allAgents)
precondition(gcDenies == [
    InheritedDeny(scope: "-sentry:delete", source: "office/worker"),
    InheritedDeny(scope: "-gitlab", source: "office"),
])
// Cycle safety
let cycA = AgentScopeSpec(id: "a", name: "a", scopes: ["*", "-x"], parent: "b")
let cycB = AgentScopeSpec(id: "b", name: "b", scopes: ["*", "-y"], parent: "a")
precondition(childAgents(of: "a", in: [cycA, cycB]).map(\.id) == ["b"])
precondition(inheritedDenies(for: cycA, in: [cycA, cycB]) == [InheritedDeny(scope: "-y", source: "b")])

// 7. Bilingual labels & accessibility strings
for ru in [false, true] {
    let hint = accessHintText(ru: ru)
    precondition(!hint.isEmpty && hint.contains("claude"))
    let srvLbl = serverToggleAccessibilityLabel(agent: "claude", server: "gitlab", ru: ru)
    precondition(srvLbl.contains("claude") && srvLbl.contains("gitlab"))
    let toolLbl = toolToggleAccessibilityLabel(agent: "claude", server: "gitlab", tool: "create_issue", ru: ru)
    precondition(toolLbl.contains("claude") && toolLbl.contains("gitlab") && toolLbl.contains("create_issue"))
    let gcSummary = agentEffectiveScopesSummary(gcAgent, in: allAgents, ru: ru)
    precondition(gcSummary.contains("office") && gcSummary.contains("-gitlab") && gcSummary.contains("-sentry:delete"))
    let srvCap = serverAccessCaption(wildOffState, ru: ru)
    precondition(srvCap.contains("-gitlab"))
    let toolCap = toolAccessCaption(wildOffTool, ru: ru)
    precondition(toolCap != nil && toolCap!.contains("-gitlab"))
}

// MARK: - AgentProjects checks (issue #190)

let projA = "/Users/dev/work/alpha"
let projB = "/Users/dev/work/beta"
let projC = "/Users/dev/other/alpha"

// 1. Root unrestricted vs restricted
let rootAll = AgentScopeSpec(id: "r1", name: "claude", scopes: ["*"], parent: nil, projects: [])
let rootAB = AgentScopeSpec(id: "r2", name: "office", scopes: ["*"], parent: nil, projects: [projB, projA])
precondition(effectiveProjectScope(for: rootAll, in: [rootAll]) == .unrestricted)
precondition(canClearProjects(for: rootAll, in: [rootAll]))
let effRootAB = effectiveProjectScope(for: rootAB, in: [rootAB])
precondition(effRootAB.restricted && effRootAB.allowed == [projA, projB] && effRootAB.allows(projA) && !effRootAB.allows("(none)"))
precondition(canClearProjects(for: rootAB, in: [rootAB]))

// 2. Child inheritance, narrowing, and deny-all conflict
let childInherited = AgentScopeSpec(id: "c1", name: "office/a", scopes: ["*"], parent: "r2", projects: [])
let childNarrowed = AgentScopeSpec(id: "c2", name: "office/b", scopes: ["*"], parent: "r2", projects: [projB])
let childConflict = AgentScopeSpec(id: "c3", name: "office/c", scopes: ["*"], parent: "r2", projects: [projC])
let childOfUnrestricted = AgentScopeSpec(id: "c4", name: "claude/sub", scopes: ["*"], parent: "r1", projects: [projA])
let projAgents = [rootAll, rootAB, childInherited, childNarrowed, childConflict, childOfUnrestricted]

let effInherited = effectiveProjectScope(for: childInherited, in: projAgents)
precondition(effInherited.restricted && effInherited.allowed == [projA, projB])
precondition(!canClearProjects(for: childInherited, in: projAgents))

let effNarrowed = effectiveProjectScope(for: childNarrowed, in: projAgents)
precondition(effNarrowed.restricted && effNarrowed.allowed == [projB])
precondition(!canClearProjects(for: childNarrowed, in: projAgents))

let effConflict = effectiveProjectScope(for: childConflict, in: projAgents)
precondition(effConflict.restricted && effConflict.isDenyAll && !effConflict.allows(projA) && !effConflict.allows(projC))

precondition(canClearProjects(for: childOfUnrestricted, in: projAgents), "child of unrestricted parent can clear projects")

// Grandchild under conflicted child remains deny-all
let grandChild = AgentScopeSpec(id: "gc1", name: "office/c/sub", scopes: ["*"], parent: "c3", projects: [projA])
let effGrandChild = effectiveProjectScope(for: grandChild, in: projAgents + [grandChild])
precondition(effGrandChild.isDenyAll)

// Cycle safety in ancestorProjectRestriction
let pCycA = AgentScopeSpec(id: "pa", name: "pa", scopes: ["*"], parent: "pb", projects: [projA])
let pCycB = AgentScopeSpec(id: "pb", name: "pb", scopes: ["*"], parent: "pa", projects: [projB])
precondition(effectiveProjectScope(for: pCycA, in: [pCycA, pCycB]).isDenyAll)

// 3. Archive filtering & path normalization
let rawArchive = [
    ArchiveProjectSpec(name: "(none)", path: "(none)", threads: 5),
    ArchiveProjectSpec(name: "rel", path: "relative/path", threads: 2),
    ArchiveProjectSpec(name: "alpha", path: projA, threads: 10),
    ArchiveProjectSpec(name: "alpha-dup", path: projA, threads: 1),
    ArchiveProjectSpec(name: "beta", path: projB, threads: 3),
]
let filteredArchive = validArchiveProjects(rawArchive)
precondition(filteredArchive.map(\.path) == [projA, projB])

precondition(normalizeInputProjectPath("  ~/repo/app/  ", home: "/Users/dev") == "/Users/dev/repo/app")
precondition(normalizeInputProjectPath("~", home: "/Users/dev") == "/Users/dev")
precondition(normalizeInputProjectPath("/Users/dev/a/../b/", home: "/Users/dev") == "/Users/dev/b")
precondition(normalizeInputProjectPath("relative/dir", home: "/Users/dev") == nil)
precondition(normalizeInputProjectPath("(none)", home: "/Users/dev") == nil)
precondition(normalizeInputProjectPath("   ", home: "/Users/dev") == nil)

// 4. Short labels disambiguate duplicate basenames
let labels = shortProjectLabels(for: [projA, projB, projC])
precondition(labels[projB] == "beta")
precondition(labels[projA] == "work/alpha")
precondition(labels[projC] == "other/alpha")

// 5. Editor state for child vs root
let childEditor = buildProjectEditorState(for: childConflict, in: projAgents, archiveProjects: rawArchive)
precondition(!childEditor.canClear && !childEditor.canAddCustom)
precondition(childEditor.restrictingAncestor == "office")
precondition(childEditor.candidates.map(\.path) == [projA, projB])
precondition(childEditor.blockedByParent == [projC])
precondition(childEditor.initialSelected.isEmpty)

let rootEditor = buildProjectEditorState(for: rootAB, in: projAgents, archiveProjects: [ArchiveProjectSpec(name: "alpha", path: projA, threads: 4)])
precondition(rootEditor.canClear && rootEditor.canAddCustom)
precondition(rootEditor.candidates.map(\.path) == [projB, projA], "custom non-archive project appears before archive list")

// 6. Bilingual summaries & labels
for ru in [false, true] {
    let sAll = agentProjectSummary(for: rootAll, in: projAgents, ru: ru)
    precondition(!sAll.isRestricted && !sAll.isConflict && !sAll.text.isEmpty)

    let sInh = agentProjectSummary(for: childInherited, in: projAgents, ru: ru)
    precondition(sInh.isRestricted && !sInh.isConflict && sInh.text.contains("office"))

    let sConf = agentProjectSummary(for: childConflict, in: projAgents, ru: ru)
    precondition(sConf.isRestricted && sConf.isConflict && sConf.text.contains("office"))

    precondition(projectsButtonTitle(for: rootAll, in: projAgents, ru: ru) == (ru ? "Проекты" : "Projects"))
    precondition(projectsButtonTitle(for: rootAB, in: projAgents, ru: ru).contains("(2)"))
    precondition(projectsButtonAccessibilityLabel(agent: "office", ru: ru).contains("office"))
    precondition(!projectRestrictionHint(ru: ru).isEmpty)
}

// 7. Agent grouping & unified access summary
let gClaude = AgentScopeSpec(id: "g1", name: "claude", scopes: ["*"], parent: nil, projects: [])
let gClaudeProxy = AgentScopeSpec(id: "g2", name: "claude-proxy", scopes: ["proxy"], parent: nil, projects: [])
let gProfile = AgentScopeSpec(id: "g3", name: "ccp-work", scopes: ["*", "-gitlab"], parent: nil, projects: [projA])
let gProfileProxy = AgentScopeSpec(id: "g4", name: "ccp-work-proxy", scopes: ["proxy"], parent: nil, projects: [])
let gOffice = AgentScopeSpec(id: "g5", name: "office", scopes: ["*"], parent: nil, projects: [projA, projB])
let gOfficeChild = AgentScopeSpec(id: "g6", name: "office/bot", scopes: ["*"], parent: "g5", projects: [projB])
let groupedList = [gClaude, gClaudeProxy, gProfile, gProfileProxy, gOffice, gOfficeChild]
let intNames: Set<String> = ["claude", "codex"]

precondition(claudeProfileAgents(from: groupedList).map(\.id) == ["g3"])
precondition(externalClientAgents(from: groupedList, integrationNames: intNames).map(\.id) == ["g5"])
precondition(proxyOnlyAgents(from: groupedList).map(\.id) == ["g2", "g4"])

let sampleServers = [(name: "gitlab", tools: ["list", "create"]), (name: "sentry", tools: ["search"])]
for ru in [false, true] {
    let uFull = unifiedAccessSummary(for: gClaude, in: groupedList, activeServers: sampleServers, ru: ru)
    precondition(!uFull.isRestricted && !uFull.isConflict && uFull.text.contains("2"))
    let uRes = unifiedAccessSummary(for: gProfile, in: groupedList, activeServers: sampleServers, ru: ru)
    precondition(uRes.isRestricted && !uRes.isConflict && uRes.text.contains("1/2"))
}

// MARK: - AgentChatSources checks (issue #188)

let csRootAll = AgentScopeSpec(id: "cs1", name: "claude", scopes: ["*"], parent: nil, projects: [], chatSources: [])
let csRootDeny = AgentScopeSpec(id: "cs2", name: "claude-deny", scopes: ["*"], parent: nil, projects: [], chatSources: ["-codex"])
let csChildInh = AgentScopeSpec(id: "cs3", name: "claude-deny/sub", scopes: ["*"], parent: "cs2", projects: [], chatSources: [])
let csChildConflict = AgentScopeSpec(id: "cs4", name: "claude-deny/bad", scopes: ["*"], parent: "cs2", projects: [], chatSources: ["codex"])
let csRootAllow = AgentScopeSpec(id: "cs5", name: "only-claude", scopes: ["*"], parent: nil, projects: [], chatSources: ["claude", "qwen"])
let csChildAllow = AgentScopeSpec(id: "cs6", name: "only-claude/sub", scopes: ["*"], parent: "cs5", projects: [], chatSources: ["claude"])
let csAgents = [csRootAll, csRootDeny, csChildInh, csChildConflict, csRootAllow, csChildAllow]

precondition(effectiveChatSourceScope(for: csRootAll, in: csAgents) == .unrestricted)
let effDeny = effectiveChatSourceScope(for: csRootDeny, in: csAgents)
precondition(effDeny.restricted && !effDeny.allowOnly && !effDeny.allows("codex") && effDeny.allows("claude") && effDeny.allows("future"))

let effInh = effectiveChatSourceScope(for: csChildInh, in: csAgents)
precondition(effInh == effDeny)

let effSrcConflict = effectiveChatSourceScope(for: csChildConflict, in: csAgents)
precondition(effSrcConflict.isDenyAll && !effSrcConflict.allows("codex") && !effSrcConflict.allows("claude"))

let effAllow = effectiveChatSourceScope(for: csChildAllow, in: csAgents)
precondition(effAllow.restricted && effAllow.allowOnly && effAllow.allows("claude") && !effAllow.allows("qwen") && !effAllow.allows("future"))

// Payload building
let allKnownSet = Set(knownChatSources.map(\.id))
precondition(buildChatSourceRules(mode: .denylist, enabled: allKnownSet, ancestor: .unrestricted).isEmpty)
precondition(buildChatSourceRules(mode: .denylist, enabled: allKnownSet.subtracting(["codex"]), ancestor: .unrestricted) == ["-codex"])
precondition(buildChatSourceRules(mode: .allowlist, enabled: ["claude", "qwen"], ancestor: .unrestricted) == ["claude", "qwen"])
precondition(buildChatSourceRules(mode: .denylist, enabled: allKnownSet, ancestor: parseChatSourceRules(["claude"])) == ["claude"])

for ru in [false, true] {
    let sAll = agentChatSourcesSummary(for: csRootAll, in: csAgents, ru: ru)
    precondition(!sAll.isRestricted && !sAll.isConflict)
    let sDeny = agentChatSourcesSummary(for: csRootDeny, in: csAgents, ru: ru)
    precondition(sDeny.isRestricted && !sDeny.isConflict && sDeny.text.contains("Codex"))
    let sConf = agentChatSourcesSummary(for: csChildConflict, in: csAgents, ru: ru)
    precondition(sConf.isRestricted && sConf.isConflict && sConf.text.contains("claude-deny"))
    precondition(chatSourceToggleAccessibilityLabel(agent: "Claude Code", source: "Codex", ru: ru).contains("Codex"))
}

// MARK: - TelegramValidation checks (issue #195)

precondition(validateTelegramBotToken("") == .failure(.emptyToken))
precondition(validateTelegramBotToken("   \n\t ") == .failure(.emptyToken))
precondition(validateTelegramBotToken("123:abc def") == .failure(.tokenHasWhitespace))
precondition(validateTelegramBotToken("123:abc\ndef") == .failure(.tokenHasWhitespace))
precondition(validateTelegramBotToken("  123:AAH_valid-token  ") == .success("123:AAH_valid-token"))

precondition(validateTelegramForm(chatIdText: "-500", ownerIdText: "77", approvals: true, hasBotToken: false, pendingBotToken: "") == .failure(.missingBotToken))
precondition(validateTelegramForm(chatIdText: "", ownerIdText: "", approvals: true, hasBotToken: true, pendingBotToken: "") == .failure(.emptyIDs))
precondition(validateTelegramForm(chatIdText: "-500", ownerIdText: "", approvals: true, hasBotToken: true, pendingBotToken: "") == .failure(.incompleteIDs))
precondition(validateTelegramForm(chatIdText: "", ownerIdText: "77", approvals: true, hasBotToken: true, pendingBotToken: "") == .failure(.incompleteIDs))
precondition(validateTelegramForm(chatIdText: "@mygroup", ownerIdText: "77", approvals: true, hasBotToken: true, pendingBotToken: "") == .failure(.invalidChatID))
precondition(validateTelegramForm(chatIdText: "0", ownerIdText: "77", approvals: true, hasBotToken: true, pendingBotToken: "") == .failure(.zeroChatID))
precondition(validateTelegramForm(chatIdText: "-500", ownerIdText: "alice", approvals: true, hasBotToken: true, pendingBotToken: "") == .failure(.invalidOwnerID))
precondition(validateTelegramForm(chatIdText: "-500", ownerIdText: "-77", approvals: true, hasBotToken: true, pendingBotToken: "") == .failure(.nonPositiveOwnerID))
precondition(validateTelegramForm(chatIdText: "-500", ownerIdText: "0", approvals: true, hasBotToken: true, pendingBotToken: "") == .failure(.nonPositiveOwnerID))

precondition(
    validateTelegramForm(chatIdText: " -100500 ", ownerIdText: " 77 ", approvals: true, hasBotToken: true, pendingBotToken: "")
    == .success(ValidatedTelegramForm(chatId: -100500, ownerId: 77, approvals: true, tokenToSave: nil))
)
precondition(
    validateTelegramForm(chatIdText: "77", ownerIdText: "77", approvals: false, hasBotToken: false, pendingBotToken: " 123:AAH ")
    == .success(ValidatedTelegramForm(chatId: 77, ownerId: 77, approvals: false, tokenToSave: "123:AAH"))
)
for err in [TelegramValidationError.emptyToken, .tokenHasWhitespace, .missingBotToken, .emptyIDs, .incompleteIDs, .invalidChatID, .zeroChatID, .invalidOwnerID, .nonPositiveOwnerID] {
    precondition(!err.message(ru: false).isEmpty && !err.message(ru: true).isEmpty)
}

for (d, en, ru) in [(0.0, "1 min", "1 мин"), (59 * 60.0, "59 min", "59 мин"), (3600.0, "1 h", "1 ч"),
                    (34 * 3600.0, "34 h", "34 ч"), (48 * 3600.0, "2 d", "2 дн."), (9 * 86400.0, "9 d", "9 дн.")] {
    precondition(idleText(d, ru: false) == en && idleText(d, ru: true) == ru, "idleText(\(d))")
}
