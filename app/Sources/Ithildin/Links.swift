import Foundation

/// The request id in ithildin://approval/<id>, or nil for any other link.
/// A link only opens a request; query parameters such as allow or deny are ignored on purpose.
func approvalID(_ url: URL) -> String? {
    guard url.scheme?.lowercased() == "ithildin", url.host?.lowercased() == "approval" else { return nil }
    let id = String(url.path.dropFirst()) // path is "/<id>"
    guard (1...64).contains(id.count), id.allSatisfy({ $0.isASCII && $0.isHexDigit }) else { return nil }
    return id.lowercased()
}
