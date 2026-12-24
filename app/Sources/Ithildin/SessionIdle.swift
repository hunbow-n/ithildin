import Foundation

/// A paused session idle this long counts as forgotten: longer than a lunch or
/// a meeting the user comes back from.
let staleIdle: TimeInterval = 3 * 3600

/// How long a session has been idle: "12 min", "34 h", "9 d".
func idleText(_ d: TimeInterval, ru: Bool) -> String {
    let m = max(1, Int(d / 60))
    if m < 60 { return ru ? "\(m) мин" : "\(m) min" }
    if m < 48 * 60 { return ru ? "\(m / 60) ч" : "\(m / 60) h" }
    return ru ? "\(m / 1440) дн." : "\(m / 1440) d"
}
