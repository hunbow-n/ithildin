import SwiftUI

struct MenuView: View {
    @EnvironmentObject var store: Store
    @Environment(\.openWindow) private var openWindow

    var body: some View {
        VStack(alignment: .leading, spacing: 12) {
            HStack {
                Image(systemName: "moon.stars").font(.title3)
                Text("Ithildin").font(.headline)
                Spacer()
                if store.online {
                    StatusDot(color: .green)
                    Text(T("Running", "Работает")).font(.caption).foregroundStyle(.secondary)
                } else {
                    StatusDot(color: .red)
                    Text(T("Stopped", "Остановлен")).font(.caption).foregroundStyle(.secondary)
                }
            }

            if !store.online {
                Text(T("The Ithildin service is not running.", "Служба Ithildin не запущена."))
                    .font(.callout).foregroundStyle(.secondary)
                if Paths.ownsLaunchd {
                    Button(T("Start", "Запустить")) { Task { await store.ensureDaemon() } }
                } else {
                    SeparateHomeHint()
                }
            } else {
                TunlockBadge(box: store.status?.box).font(.callout)

                HStack(spacing: 12) {
                    Metric(value: "\(store.readyServers)", label: plural(store.readyServers, "server", "servers", "сервер", "сервера", "серверов"))
                    Metric(value: "\(store.toolCount)", label: plural(store.toolCount, "tool", "tools", "инструмент", "инструмента", "инструментов"))
                    Metric(value: "\(store.secrets.count)", label: plural(store.secrets.count, "key", "keys", "ключ", "ключа", "ключей"))
                }

                if let mask = store.status?.box.mask {
                    Label(mask.enabled ? T("Masking on", "Маскирование включено") : T("Masking off", "Маскирование выключено"),
                          systemImage: mask.enabled ? "eye.slash" : "eye")
                        .font(.callout)
                        .foregroundStyle(mask.enabled ? Color.primary : Color.orange)
                }

                if !store.pending.isEmpty {
                    Divider()
                    Text(T("Waiting for you", "Ждут решения")).font(.subheadline.weight(.semibold))
                    ScrollView {
                        VStack(spacing: 8) {
                            ForEach(store.pending) { ApprovalRow(p: $0, compact: true) }
                        }
                    }
                    .frame(maxHeight: 260)
                }

                if !store.drafts.isEmpty {
                    Button {
                        Windows.showMain(openWindow, section: .servers)
                    } label: {
                        Label(T("\(store.drafts.count) \(enForm(store.drafts.count, "server draft", "server drafts")) from agents", "Черновиков серверов от агентов: \(store.drafts.count)"),
                              systemImage: "doc.badge.clock")
                    }
                    .buttonStyle(.link)
                }

                let recent = store.activity.filter { $0.kind == "tool" || $0.kind == "proxy" }.prefix(4)
                if !recent.isEmpty {
                    Divider()
                    VStack(alignment: .leading, spacing: 4) {
                        ForEach(Array(recent)) { e in
                            HStack(spacing: 6) {
                                eventDot(e.outcome)
                                Text(e.kind == "proxy" ? (e.model ?? "model") : "\(e.server ?? "").\(e.tool ?? "")")
                                    .lineLimit(1)
                                Spacer()
                                Text(e.time.short).foregroundStyle(.tertiary)
                            }
                            .font(.caption)
                        }
                    }
                }
            }

            Divider()
            HStack {
                Text("Ithildin \(Updates.version)").foregroundStyle(.secondary)
                Spacer()
                if Updates.inApplications {
                    Button(T("Check for Updates…", "Проверить обновления…")) { Updates.shared.check() }
                        .buttonStyle(.link)
                }
            }
            .font(.caption)
            HStack {
                Button(T("Open Ithildin", "Открыть Ithildin")) { Windows.showMain(openWindow) }
                    .keyboardShortcut("o")
                Spacer()
                Button(T("Quit", "Выйти")) { NSApp.terminate(nil) }
                    .keyboardShortcut("q")
            }
        }
        .padding(14)
        .frame(width: 340)
    }
}

/// With a separate ITHIL_HOME the app never touches launchd (`Paths.ownsLaunchd`), so it cannot start the daemon itself.
struct SeparateHomeHint: View {
    var body: some View {
        Text(T("This app uses a separate data folder, which the system service does not serve. Start the daemon in Terminal with the same ITHIL_* variables:",
               "Приложение работает с отдельной папкой данных, которую системная служба не обслуживает. Запустите демон в Терминале с теми же переменными ITHIL_*:"))
            .font(.caption).foregroundStyle(.secondary)
            .fixedSize(horizontal: false, vertical: true)
        Text("ITHIL_HOME='\(Paths.support.path)' ithil serve")
            .font(.caption.monospaced()).textSelection(.enabled)
    }
}
