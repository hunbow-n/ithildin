// Self-check for Plural.swift, run by build-app.sh.
let ru = [0: "серверов", 1: "сервер", 2: "сервера", 4: "сервера", 5: "серверов", 11: "серверов", 12: "серверов",
          14: "серверов", 21: "сервер", 22: "сервера", 25: "серверов", 101: "сервер", 111: "серверов", 112: "серверов"]
for (n, want) in ru {
    precondition(ruForm(n, "сервер", "сервера", "серверов") == want, "ruForm(\(n))")
}
for (n, want) in [0: "servers", 1: "server", 2: "servers", 21: "servers"] {
    precondition(enForm(n, "server", "servers") == want, "enForm(\(n))")
}
