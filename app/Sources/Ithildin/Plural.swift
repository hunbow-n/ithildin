/// English noun form for a count: "1 server", "2 servers".
func enForm(_ n: Int, _ one: String, _ many: String) -> String { n == 1 ? one : many }

/// Russian noun form for a count: 1 сервер, 2 сервера, 5 серверов, 21 сервер, 11 серверов.
func ruForm(_ n: Int, _ one: String, _ few: String, _ many: String) -> String {
    let n = abs(n) % 100
    if (11...14).contains(n) { return many }
    switch n % 10 {
    case 1: return one
    case 2...4: return few
    default: return many
    }
}
