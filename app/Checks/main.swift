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
