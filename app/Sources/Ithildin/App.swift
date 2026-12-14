import AppKit
import SwiftUI

@main
struct IthildinApp: App {
    @NSApplicationDelegateAdaptor(AppDelegate.self) private var delegate
    @StateObject private var store = Store.shared

    var body: some Scene {
        MenuBarExtra {
            MenuView().environmentObject(store)
        } label: {
            MenuBarLabel().environmentObject(store)
        }
        .menuBarExtraStyle(.window)

        Window("Ithildin", id: "main") {
            MainWindow().environmentObject(store)
                .frame(minWidth: 860, minHeight: 560)
        }
        .windowResizability(.contentMinSize)
        .defaultSize(width: 980, height: 640)
    }
}

final class AppDelegate: NSObject, NSApplicationDelegate {
    // The delegate must be set before launch ends to receive a click that launched the app.
    func applicationWillFinishLaunching(_ notification: Notification) {
        Notifier.setUp()
    }

    func applicationDidFinishLaunching(_ notification: Notification) {
        if MainActor.assumeIsolated({ Snapshot.runIfRequested() }) { return }
        // No setActivationPolicy(.accessory) here: LSUIElement already starts the app without a Dock icon,
        // and a notification or link that launched the app has made it .regular to show the window by now.
        Task { @MainActor in Store.shared.start() }
        // Starts Sparkle's daily schedule even if no updates UI is ever opened.
        MainActor.assumeIsolated { _ = Updates.shared }
    }

    /// ithildin:// links from external clients. Any of them opens Approvals; only a valid id selects a request.
    func application(_ application: NSApplication, open urls: [URL]) {
        guard let url = urls.last(where: { $0.scheme?.lowercased() == "ithildin" }) else { return }
        MainActor.assumeIsolated { Windows.showApproval(approvalID(url)) }
    }
}

struct MenuBarLabel: View {
    @EnvironmentObject var store: Store
    @Environment(\.openWindow) private var openWindow

    var body: some View {
        let count = store.pending.count
        HStack(spacing: 2) {
            Image(systemName: symbol)
            if count > 0 { Text("\(count)").font(.caption.monospacedDigit()) }
        }
        .onAppear {
            Windows.open = openWindow
            // A notification click or a link that launched the app arrives before this label exists.
            if MainSelection.shared.section == .approvals { Windows.showMain(openWindow) }
            store.start()
            // `--show [section]` opens the window at launch (used for screenshots and first run).
            let args = CommandLine.arguments
            if let i = args.firstIndex(of: "--show") {
                let section = i + 1 < args.count ? Section(rawValue: args[i + 1]) : nil
                Windows.showMain(openWindow, section: section)
            }
        }
    }

    private var symbol: String {
        switch store.health {
        case .offline: return "moon.zzz"
        case .blocked: return "moon.circle.fill"
        case .attention: return "moon.stars.fill"
        case .ok: return "moon.stars"
        }
    }
}

/// Opens the main window from the menu bar panel.
enum Windows {
    /// Captured from the always-present menu bar label, so code outside SwiftUI (notification clicks) can open the window.
    @MainActor static var open: OpenWindowAction?

    /// Opens Approvals with the request selected, or with none for nil.
    @MainActor static func showApproval(_ id: String?) {
        MainSelection.shared.approval = id
        MainSelection.shared.section = .approvals
        if let open { showMain(open) }
    }

    @MainActor static func showMain(_ openWindow: OpenWindowAction, section: Section? = nil) {
        if let section { MainSelection.shared.section = section }
        NSApp.setActivationPolicy(.regular)
        openWindow(id: "main")
        NSApp.activate(ignoringOtherApps: true)
    }
}

final class MainSelection: ObservableObject {
    static let shared = MainSelection()
    @Published var section: Section = .overview
    /// Archive thread to open when the Chats section appears.
    @Published var thread: Int64?
    /// Approval request to scroll to and highlight.
    @Published var approval: String?
}
