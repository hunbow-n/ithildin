import AppKit
import Combine
import Sparkle
import SwiftUI

/// Updates from ithildin.ru through Sparkle (docs/RELEASES.md): a daily check that offers the update, never installs it silently.
@MainActor final class Updates: NSObject, ObservableObject, SPUStandardUserDriverDelegate {
    static let shared = Updates()
    static var version: String { Bundle.main.infoDictionary?["CFBundleShortVersionString"] as? String ?? "—" }
    /// Sparkle replaces the app in place, which fails from the DMG or a translocated copy in Downloads.
    static var inApplications: Bool { Bundle.main.bundleURL.deletingLastPathComponent().path == "/Applications" }

    private var controller: SPUStandardUpdaterController!
    @Published private(set) var canCheck = false
    @Published var automatic = false {
        didSet { if controller.updater.automaticallyChecksForUpdates != automatic { controller.updater.automaticallyChecksForUpdates = automatic } }
    }

    private override init() {
        super.init()
        controller = SPUStandardUpdaterController(startingUpdater: Self.inApplications, updaterDelegate: nil, userDriverDelegate: self)
        automatic = controller.updater.automaticallyChecksForUpdates
        controller.updater.publisher(for: \.canCheckForUpdates).assign(to: &$canCheck)
    }

    func check() { controller.checkForUpdates(nil) }

    // A menu bar app has no window in front: Sparkle would show a scheduled update behind other apps.
    nonisolated var supportsGentleScheduledUpdateReminders: Bool { true }

    nonisolated func standardUserDriverWillHandleShowingUpdate(_ handleShowingUpdate: Bool, forUpdate update: SUAppcastItem, state: SPUUserUpdateState) {
        guard handleShowingUpdate, !state.userInitiated else { return }
        DispatchQueue.main.async { NSApp.activate(ignoringOtherApps: true) }
    }
}

struct UpdatesCard: View {
    @ObservedObject private var updates = Updates.shared

    var body: some View {
        Card(title: T("Updates", "Обновления")) {
            LabeledContent(T("Version", "Версия"), value: Updates.version)
            if Updates.inApplications {
                Toggle(T("Check for updates daily", "Проверять обновления раз в день"), isOn: $updates.automatic)
                Button(T("Check for Updates…", "Проверить обновления…")) { updates.check() }
                    .disabled(!updates.canCheck)
                Text(T("Ithildin offers a new version and installs it only when you agree.",
                       "Ithildin предлагает новую версию и ставит её только с вашего согласия."))
                    .font(.caption).foregroundStyle(.secondary)
            } else {
                Text(T("Updates work only from the Applications folder. Quit Ithildin, drag it to Applications and open it from there.",
                       "Обновления работают только из папки «Программы». Закройте Ithildin, перетащите его в «Программы» и откройте оттуда."))
                    .font(.caption).foregroundStyle(.orange)
            }
        }
    }
}
