import SwiftUI

struct StatusDot: View {
    var color: Color
    /// What the color means, for VoiceOver; nil hides the dot when a visible text already says it.
    var label: String?
    var body: some View {
        Circle().fill(color).frame(width: 8, height: 8)
            .accessibilityHidden(label == nil)
            .accessibilityLabel(label ?? "")
    }
}

/// Dot for an audit event outcome.
func eventDot(_ outcome: String) -> StatusDot {
    switch outcome {
    case "ok": return StatusDot(color: .green, label: T("Done", "Выполнено"))
    case "denied": return StatusDot(color: .orange, label: T("Denied", "Отклонено"))
    case "blocked": return StatusDot(color: .orange, label: T("Blocked", "Заблокировано"))
    case "timeout": return StatusDot(color: .orange, label: T("Timed out", "Время вышло"))
    case "unknown": return StatusDot(color: .orange, label: T("Unknown outcome", "Неизвестный исход"))
    case "pending": return StatusDot(color: .orange, label: T("Waiting", "Ожидает"))
    case "interrupted": return StatusDot(color: .secondary, label: T("Interrupted", "Прервано"))
    default: return StatusDot(color: .red, label: T("Error", "Ошибка"))
    }
}

/// Turns an optional item into the Bool binding that confirmationDialog wants.
func isSet<T>(_ item: Binding<T?>) -> Binding<Bool> {
    Binding(get: { item.wrappedValue != nil }, set: { if !$0 { item.wrappedValue = nil } })
}

func stateColor(_ state: String?) -> Color {
    switch state {
    case "ready": return .green
    case "connecting": return .yellow
    case "error": return .red
    case "draft": return .orange
    default: return .secondary.opacity(0.5)
    }
}

func stateLabel(_ state: String?) -> String {
    switch state {
    case "ready": return T("Connected", "Подключён")
    case "connecting": return T("Connecting", "Подключается")
    case "error": return T("Error", "Ошибка")
    case "draft": return T("Draft", "Черновик")
    case "disabled": return T("Off", "Выключен")
    default: return state ?? "—"
    }
}

struct Card<Content: View>: View {
    var title: String?
    @ViewBuilder var content: Content

    var body: some View {
        VStack(alignment: .leading, spacing: 10) {
            if let title {
                Text(title).font(.subheadline.weight(.semibold)).foregroundStyle(.secondary)
            }
            content
        }
        .padding(14)
        .frame(maxWidth: .infinity, alignment: .leading)
        .background(RoundedRectangle(cornerRadius: 10, style: .continuous).fill(Color(nsColor: .controlBackgroundColor)))
        .overlay(RoundedRectangle(cornerRadius: 10, style: .continuous).strokeBorder(Color.primary.opacity(0.06)))
    }
}

struct Metric: View {
    var value: String
    var label: String
    var body: some View {
        VStack(alignment: .leading, spacing: 2) {
            Text(value).font(.title2.weight(.semibold).monospacedDigit())
            Text(label).font(.caption).foregroundStyle(.secondary)
        }
        .frame(maxWidth: .infinity, alignment: .leading)
    }
}

struct EmptyHint: View {
    var symbol: String
    var text: String
    var body: some View {
        VStack(spacing: 8) {
            Image(systemName: symbol).font(.system(size: 28, weight: .light)).foregroundStyle(.tertiary)
            Text(text).foregroundStyle(.secondary).multilineTextAlignment(.center)
        }
        .frame(maxWidth: .infinity, minHeight: 120)
    }
}

/// Approve / deny row, used in the menu and the window.
struct ApprovalRow: View {
    @EnvironmentObject var store: Store
    @ObservedObject var selection = MainSelection.shared
    var p: Pending
    var compact = false

    var body: some View {
        VStack(alignment: .leading, spacing: 6) {
            HStack(spacing: 6) {
                Image(systemName: p.questions == nil ? "hand.raised.fill" : "questionmark.bubble.fill").foregroundStyle(.orange)
                Text(p.questions == nil ? "\(p.server).\(p.tool)" : T("Question", "Вопрос")).font(.callout.weight(.semibold))
                Spacer()
                Text(p.agent).font(.caption).foregroundStyle(.secondary)
            }
            if let qs = p.questions, !compact {
                QuestionForm(p: p, questions: qs)
            } else if let qs = p.questions {
                Text(qs.map(\.question).joined(separator: "\n"))
                    .font(.caption)
                    .foregroundStyle(.secondary)
                    .lineLimit(3)
                HStack {
                    Spacer()
                    Button(T("Deny", "Отклонить")) { store.decide(p.id, allow: false) }
                    Button(T("Answer…", "Ответить…")) { Windows.showApproval(p.id) }
                        .buttonStyle(.borderedProminent)
                }
                .controlSize(.small)
            } else {
                Text(p.args)
                    .font(.system(.caption, design: .monospaced))
                    .foregroundStyle(.secondary)
                    .lineLimit(compact ? 3 : 12)
                    .textSelection(.enabled)
                HStack {
                    Spacer()
                    // No keyboard shortcuts: a decision on a call must be a deliberate click, never a stray Return or Esc.
                    Button(T("Deny", "Отклонить")) { store.decide(p.id, allow: false) }
                    Button(T("Allow", "Разрешить")) { store.decide(p.id, allow: true) }
                        .buttonStyle(.borderedProminent)
                }
                .controlSize(compact ? .small : .regular)
            }
        }
        .padding(10)
        .background(RoundedRectangle(cornerRadius: 8).fill(Color.orange.opacity(0.08)))
        // The request opened from a notification.
        .overlay(RoundedRectangle(cornerRadius: 8).stroke(Color.orange, lineWidth: selection.approval == p.id ? 2 : 0))
        .id(p.id)
    }
}

/// Answer form for an owner question (Claude's AskUserQuestion): the options of each question and the owner's own text.
struct QuestionForm: View {
    @EnvironmentObject var store: Store
    var p: Pending
    var questions: [PendingQuestion]
    @State private var chosen: [Set<Int>]
    @State private var texts: [String]

    init(p: Pending, questions: [PendingQuestion]) {
        self.p = p
        self.questions = questions
        _chosen = State(initialValue: Array(repeating: [], count: questions.count))
        _texts = State(initialValue: Array(repeating: "", count: questions.count))
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 12) {
            ForEach(Array(questions.enumerated()), id: \.offset) { qi, q in
                VStack(alignment: .leading, spacing: 6) {
                    if let h = q.header, !h.isEmpty {
                        Text(h).font(.caption.weight(.semibold)).foregroundStyle(.secondary)
                    }
                    Text(q.question).font(.callout).textSelection(.enabled)
                    if q.multiSelect == true {
                        ForEach(Array(q.options.enumerated()), id: \.offset) { oi, o in
                            Toggle(isOn: Binding(
                                get: { chosen[qi].contains(oi) },
                                set: { on in if on { chosen[qi].insert(oi) } else { chosen[qi].remove(oi) } }
                            )) { OptionLabel(o: o) }
                                .toggleStyle(.checkbox)
                        }
                    } else {
                        Picker(q.question, selection: Binding<Int?>(
                            // One answer: an option or the owner's text, never both.
                            get: { chosen[qi].first },
                            set: { chosen[qi] = $0.map { [$0] } ?? []; if $0 != nil { texts[qi] = "" } }
                        )) {
                            ForEach(Array(q.options.enumerated()), id: \.offset) { oi, o in
                                OptionLabel(o: o).tag(Optional(oi))
                            }
                        }
                        .pickerStyle(.radioGroup)
                        .labelsHidden()
                    }
                    TextField(T("Other answer", "Свой ответ"), text: Binding(
                        get: { texts[qi] },
                        set: { texts[qi] = $0; if q.multiSelect != true, !$0.isEmpty { chosen[qi] = [] } }
                    ))
                    .textFieldStyle(.roundedBorder)
                }
            }
            HStack {
                Spacer()
                // No keyboard shortcuts, as for approvals: an answer must be a deliberate click.
                Button(T("Deny", "Отклонить")) { store.decide(p.id, allow: false) }
                Button(T("Answer", "Ответить")) {
                    store.answer(p.id, questions.indices.map { QuestionReply(options: chosen[$0].sorted(), text: texts[$0]) })
                }
                .buttonStyle(.borderedProminent)
                .disabled(!questions.indices.allSatisfy { !chosen[$0].isEmpty || !texts[$0].trimmingCharacters(in: .whitespaces).isEmpty })
            }
        }
    }
}

private struct OptionLabel: View {
    var o: PendingOption
    var body: some View {
        VStack(alignment: .leading, spacing: 1) {
            Text(o.label)
            if let d = o.description, !d.isEmpty {
                Text(d).font(.caption).foregroundStyle(.secondary)
            }
        }
    }
}

struct TunlockBadge: View {
    var box: Box?
    var body: some View {
        if let box {
            let t = box.tunlock
            if !t.installed {
                Label(T("Tunlock not installed", "Tunlock не установлен"), systemImage: "network").foregroundStyle(.secondary)
            } else if !box.gateError.isEmpty && box.tunlockGate == "block" {
                Label(T("Exit not verified: traffic refused", "Выход не подтверждён: трафик не уходит"), systemImage: "lock.trianglebadge.exclamationmark")
                    .foregroundStyle(.red)
            } else if !box.gateError.isEmpty {
                Label(T("Waiting for Tunlock to verify the exit", "Жду, пока Tunlock подтвердит выход"), systemImage: "hourglass")
                    .foregroundStyle(.orange)
            } else if t.verified {
                Label(T("Tunnel verified", "Туннель подтверждён") + " · \(t.egressCountry ?? "") \(t.egressIp ?? "")", systemImage: "lock.shield")
                    .foregroundStyle(.green)
            } else {
                Label(T("Tunlock off", "Tunlock выключен"), systemImage: "lock.open").foregroundStyle(.secondary)
            }
        }
    }
}

extension Date {
    var short: String {
        let f = DateFormatter()
        f.dateStyle = Calendar.current.isDateInToday(self) ? .none : .short
        f.timeStyle = .short
        return f.string(from: self)
    }
}
