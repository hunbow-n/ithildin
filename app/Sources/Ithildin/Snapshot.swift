import AppKit
import SwiftUI

/// `Ithildin --snapshot <dir>` renders every section and the menu panel to
/// PNG files without screen-recording permission, then quits. Used to check
/// the interface in CI and during development.
enum Snapshot {
    @MainActor static func runIfRequested() -> Bool {
        let args = CommandLine.arguments
        guard let i = args.firstIndex(of: "--snapshot"), i + 1 < args.count else { return false }
        let dir = URL(fileURLWithPath: args[i + 1])
        try? FileManager.default.createDirectory(at: dir, withIntermediateDirectories: true)
        Task { @MainActor in
            let store = Store.shared
            await store.refresh()
            store.sessions = (try? await API.shared.call("GET", "/api/sessions")) ?? [] // the window's stream is not opened here
            for (theme, appearance) in [("dark", NSAppearance.Name.darkAqua), ("light", NSAppearance.Name.aqua)] {
                let a = NSAppearance(named: appearance)
                NSApp.appearance = a
                for section in Section.allCases {
                    MainSelection.shared.section = section
                    render(MainWindow().environmentObject(store), size: NSSize(width: 980, height: 680), appearance: a,
                           to: dir.appendingPathComponent("\(theme)-\(section.rawValue).png"))
                }
                // Chats with data loaded: the project tree, then a search with a thread open.
                let flat = ChatsModel(layout: .flat)
                await flat.load()
                render(ChatsView(model: flat).environmentObject(store), size: NSSize(width: 980, height: 680), appearance: a,
                       to: dir.appendingPathComponent("\(theme)-chats-flat.png"))
                let tree = ChatsModel(layout: .folders)
                await tree.load()
                if let p = tree.projects.dropFirst().first { await tree.toggle(p) }
                render(ChatsView(model: tree).environmentObject(store), size: NSSize(width: 980, height: 680), appearance: a,
                       to: dir.appendingPathComponent("\(theme)-chats-tree.png"))
                let found = ChatsModel(layout: .folders)
                await found.load()
                found.query = ProcessInfo.processInfo.environment["SNAPSHOT_QUERY"] ?? "вклады банков на две недели"
                await found.search()
                if let h = found.hits?.first { await found.open(h.thread, seq: h.seq) }
                render(ChatsView(model: found).environmentObject(store), size: NSSize(width: 980, height: 680), appearance: a,
                       to: dir.appendingPathComponent("\(theme)-chats-search.png"))
                render(MenuView().environmentObject(store).fixedSize().background(Color(nsColor: .windowBackgroundColor)),
                       size: NSSize(width: 340, height: 470), appearance: a, to: dir.appendingPathComponent("\(theme)-menu.png"))
            }
            NSApp.terminate(nil)
        }
        return true
    }

    /// Reports the scale SNAPSHOT_SCALE asks for (default 1), so text and controls
    /// draw sharp for the website even with no Retina screen attached.
    private final class ScaledWindow: NSWindow {
        var scale: CGFloat = 1
        override var backingScaleFactor: CGFloat { scale }
    }

    @MainActor private static func render<V: View>(_ view: V, size: NSSize, appearance: NSAppearance?, to url: URL) {
        let host = NSHostingView(rootView: view.frame(width: size.width, height: size.height)
            .background(Color(nsColor: .windowBackgroundColor)))
        host.frame = NSRect(origin: .zero, size: size)
        let window = ScaledWindow(contentRect: host.frame, styleMask: [.borderless], backing: .buffered, defer: false)
        window.scale = CGFloat(max(1, Int(ProcessInfo.processInfo.environment["SNAPSHOT_SCALE"] ?? "") ?? 1))
        window.appearance = appearance
        host.appearance = appearance
        window.contentView = host
        // AppKit-backed controls (fields, pickers) only draw in a window that is on screen:
        // show it far outside the visible area.
        window.setFrameOrigin(NSPoint(x: -20000, y: -20000))
        window.orderFrontRegardless()
        host.layoutSubtreeIfNeeded()
        RunLoop.main.run(until: Date().addingTimeInterval(0.8))
        host.display()
        defer { window.orderOut(nil) }
        guard let rep = host.bitmapImageRepForCachingDisplay(in: host.bounds) else { return }
        host.cacheDisplay(in: host.bounds, to: rep)
        try? rep.representation(using: .png, properties: [:])?.write(to: url)
    }
}
