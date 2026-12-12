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
