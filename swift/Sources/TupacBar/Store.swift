import AppKit
import Foundation
import UserNotifications

/// Polls telemetry every few seconds and follows the event stream for notifications.
@MainActor
final class Store: ObservableObject {
    @Published var nodes: [NodeInfo] = []
    @Published var sandboxes: [Sandbox] = []
    @Published var killSwitch: KillSwitch?
    @Published var version: String = ""
    @Published var error: String?
    @Published var connected = false
    @Published var isAdmin = false
    @Published var busy: Set<String> = []

    private var pollTask: Task<Void, Never>?
    private var eventTask: Task<Void, Never>?
    private var lastSeq: Int64 = 0

    init() {
        start()
    }

    func start() {
        pollTask?.cancel()
        eventTask?.cancel()
        pollTask = Task { [weak self] in
            while !Task.isCancelled {
                await self?.refresh()
                try? await Task.sleep(for: .seconds(5))
            }
        }
        eventTask = Task { [weak self] in await self?.followEvents() }
    }

    func refresh() async {
        guard let api = Credentials.client else {
            error = "Invalid endpoint URL"
            connected = false
            return
        }
        do {
            let info = try await api.info()
            version = info.version
            async let sbs = api.sandboxes()
            async let nds = api.nodes()
            sandboxes = try await sbs
            nodes = (try? await nds) ?? []
            if let ks = try? await api.killSwitch() {
                killSwitch = ks
                isAdmin = true
            } else {
                isAdmin = false
            }
            connected = true
            error = nil
        } catch let p as Problem where p.status == 401 {
            connected = false
            error = "Not signed in: add an API key in Settings"
        } catch {
            connected = false
            self.error = "tupacd unreachable at \(Credentials.endpoint)"
        }
    }

    private func followEvents() async {
        var backoff: Double = 2
        while !Task.isCancelled {
            if let api = Credentials.client {
                do {
                    try await api.events(since: lastSeq) { [weak self] ev in
                        await self?.handle(ev)
                    }
                    backoff = 2
                } catch {}
            }
            try? await Task.sleep(for: .seconds(backoff))
            backoff = min(backoff * 2, 60)
        }
    }

    private func handle(_ ev: Event) async {
        lastSeq = max(lastSeq, ev.seq)
        let subject = ev.subject ?? ""
        switch ev.type {
        case "sandbox.error":
            notify("Sandbox failed", "\(name(of: subject)) went into error")
        case "node.down":
            notify("Node down", "\(nodeName(subject)) stopped sending heartbeats")
        case "node.up":
            notify("Node back", "\(nodeName(subject)) reconnected")
        case "killswitch.engaged":
            notify("Kill switch engaged", "Egress cut and admissions frozen")
        case "sandbox.queued", "sandbox.dequeued":
            break
        default:
            break
        }
        if ev.type.hasPrefix("sandbox.") || ev.type.hasPrefix("node.") || ev.type.hasPrefix("killswitch.") {
            await refresh()
        }
    }

    func name(of id: String) -> String { sandboxes.first { $0.id == id }?.displayName ?? id }
    func nodeName(_ id: String?) -> String {
        guard let id else { return "–" }
        return nodes.first { $0.id == id }?.name ?? id
    }

    // MARK: actions

    func run(_ id: String, _ action: String) {
        guard let api = Credentials.client else { return }
        busy.insert(id)
        Task {
            defer { busy.remove(id) }
            do { try await api.action(id, action) } catch { self.error = error.localizedDescription }
            await refresh()
        }
    }

    func openPreview(_ sb: Sandbox) {
        guard let api = Credentials.client else { return }
        Task {
            do {
                guard let pv = try await api.previews(sb.id).sorted(by: { $0.port < $1.port }).first else {
                    error = "\(sb.displayName) has no previews (tupac sandbox preview create)"
                    return
                }
                var url: URL?
                if pv.access == "public" {
                    url = URL(string: pv.url)
                } else {
                    url = try await api.previewLink(sb.id, pv.id)
                }
                if let url { NSWorkspace.shared.open(url) }
            } catch { self.error = error.localizedDescription }
        }
    }

    func openDashboard() {
        guard let api = Credentials.client else { return }
        Task {
            do {
                if let url = try await api.dashboardURL() { NSWorkspace.shared.open(url) }
            } catch { self.error = error.localizedDescription }
        }
    }

    func engage(mode: String) {
        guard let api = Credentials.client else { return }
        Task {
            do { killSwitch = try await api.engageKillSwitch(mode: mode) } catch { self.error = error.localizedDescription }
            await refresh()
        }
    }

    func release() {
        guard let api = Credentials.client else { return }
        Task {
            do { try await api.releaseKillSwitch() } catch { self.error = error.localizedDescription }
            await refresh()
        }
    }

    static func copy(_ s: String) {
        NSPasteboard.general.clearContents()
        NSPasteboard.general.setString(s, forType: .string)
    }

    // MARK: notifications

    nonisolated static func requestNotifications() {
        // Notifications need an app bundle (TupacBar.app); `swift run` has none.
        guard Bundle.main.bundleIdentifier != nil else { return }
        UNUserNotificationCenter.current().requestAuthorization(options: [.alert, .sound]) { _, _ in }
    }

    private func notify(_ title: String, _ body: String) {
        guard Bundle.main.bundleIdentifier != nil else { return }
        let c = UNMutableNotificationContent()
        c.title = title
        c.body = body
        UNUserNotificationCenter.current().add(UNNotificationRequest(identifier: UUID().uuidString, content: c, trigger: nil))
    }

    // MARK: summary

    var macSlots: (used: Int, total: Int) {
        nodes.reduce((0, 0)) { acc, n in
            guard let s = n.capacity?.macosSlots else { return acc }
            return (acc.0 + s.used + s.foreign, acc.1 + s.total)
        }
    }

    var running: Int { sandboxes.filter { $0.state == "running" }.count }

    /// Menu bar symbol: health at a glance.
    var statusSymbol: String {
        if killSwitch?.engaged == true { return "exclamationmark.octagon.fill" }
        if !connected { return "bolt.horizontal.circle" }
        if nodes.contains(where: { $0.state == "down" }) || sandboxes.contains(where: { $0.state == "error" }) {
            return "exclamationmark.triangle"
        }
        return running > 0 ? "square.stack.3d.up.fill" : "square.stack.3d.up"
    }
}
