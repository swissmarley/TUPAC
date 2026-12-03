import AppKit
import SwiftUI

struct MenuView: View {
    @EnvironmentObject var store: Store
    @State private var confirmKill = false
    @State private var killMode = "freeze"

    var body: some View {
        VStack(alignment: .leading, spacing: 10) {
            header
            if let ks = store.killSwitch, ks.engaged {
                killBanner(ks)
            }
            if let err = store.error {
                Text(err).font(.callout).foregroundStyle(.red).fixedSize(horizontal: false, vertical: true)
            }
            if !store.nodes.isEmpty {
                ForEach(store.nodes) { NodeRow(node: $0) }
                Divider()
            }
            sandboxList
            Divider()
            footer
        }
        .padding(14)
        .frame(width: 380)
        .confirmationDialog("Engage the kill switch?", isPresented: $confirmKill) {
            Button("Freeze all VMs (resumable)", role: .destructive) { store.engage(mode: "freeze") }
            Button("Stop all VMs", role: .destructive) { store.engage(mode: "stop") }
            Button("Kill all VMs now", role: .destructive) { store.engage(mode: "kill") }
            Button("Cancel", role: .cancel) {}
        } message: {
            Text("All sandbox network egress is cut immediately and admissions stop on every node.")
        }
    }

    private var header: some View {
        HStack {
            Circle().fill(store.connected ? Color.green : Color.red).frame(width: 8, height: 8)
            Text("TUPAC").font(.headline)
            if !store.version.isEmpty { Text(store.version).font(.caption).foregroundStyle(.secondary) }
            Spacer()
            let s = store.macSlots
            Text("macOS \(s.used)/\(s.total) · \(store.running) running")
                .font(.caption).foregroundStyle(.secondary)
        }
    }

    private func killBanner(_ ks: KillSwitch) -> some View {
        HStack {
            Image(systemName: "exclamationmark.octagon.fill")
            VStack(alignment: .leading) {
                Text("Kill switch engaged (\(ks.mode ?? "freeze"))").bold()
                Text("Egress cut · admissions frozen").font(.caption)
            }
            Spacer()
            if store.isAdmin { Button("Release") { store.release() } }
        }
        .padding(8)
        .background(Color.red.opacity(0.15), in: RoundedRectangle(cornerRadius: 8))
    }

    private var sandboxList: some View {
        VStack(alignment: .leading, spacing: 4) {
            Text("Sandboxes").font(.subheadline).foregroundStyle(.secondary)
            if store.sandboxes.isEmpty {
                Text("None yet — tupac sandbox create --image ubuntu:24.04").font(.caption).foregroundStyle(.secondary)
            } else {
                ScrollView {
                    VStack(spacing: 2) {
                        ForEach(store.sandboxes) { SandboxRow(sb: $0) }
                    }
                }
                .frame(maxHeight: 300)
            }
        }
    }

    private var footer: some View {
        HStack {
            Button("Open Dashboard") { store.openDashboard() }
            Spacer()
            if store.isAdmin && store.killSwitch?.engaged != true {
                Button("Kill switch…") { confirmKill = true }.tint(.red)
            }
            SettingsLink { Image(systemName: "gearshape") }.help("Settings")
            Button { NSApp.terminate(nil) } label: { Image(systemName: "power") }.help("Quit TupacBar")
        }
        .buttonStyle(.borderless)
    }
}

struct NodeRow: View {
    let node: NodeInfo

    var body: some View {
        VStack(alignment: .leading, spacing: 4) {
            HStack {
                Text(node.name).bold()
                if node.local == true { Text("this Mac").font(.caption).foregroundStyle(.secondary) }
                Spacer()
                Text(node.frozen == true && node.state == "ready" ? "draining" : node.state)
                    .font(.caption).foregroundStyle(color(node.state))
            }
            if let c = node.capacity {
                HStack(spacing: 4) {
                    Text("macOS").font(.caption).foregroundStyle(.secondary).frame(width: 52, alignment: .leading)
                    ForEach(0..<max(c.macosSlots.total, 0), id: \.self) { i in
                        RoundedRectangle(cornerRadius: 2)
                            .fill(i < c.macosSlots.used ? Color.accentColor : i < c.macosSlots.used + c.macosSlots.foreign ? Color.orange : Color.secondary.opacity(0.25))
                            .frame(width: 18, height: 8)
                    }
                    Spacer()
                    Text("\(c.usedVCPUs) vCPU").font(.caption).foregroundStyle(.secondary)
                }
                HStack(spacing: 4) {
                    Text("Memory").font(.caption).foregroundStyle(.secondary).frame(width: 52, alignment: .leading)
                    ProgressView(value: Double(c.usedMemoryBytes), total: Double(max(c.memoryBudget, 1)))
                        .tint(Double(c.usedMemoryBytes) > 0.9 * Double(c.memoryBudget) ? Color.red : Color.accentColor)
                    Text("\(formatBytes(c.usedMemoryBytes)) / \(formatBytes(c.memoryBudget))").font(.caption).monospacedDigit()
                }
            }
        }
    }

    private func color(_ s: String) -> Color {
        switch s {
        case "ready": return .green
        case "down": return .red
        default: return .orange
        }
    }
}

struct SandboxRow: View {
    @EnvironmentObject var store: Store
    let sb: Sandbox

    var body: some View {
        HStack(spacing: 8) {
            Image(systemName: sb.isMacOS ? "macwindow" : "terminal").foregroundStyle(.secondary).frame(width: 16)
            VStack(alignment: .leading, spacing: 0) {
                Text(sb.displayName).lineLimit(1)
                Text(store.nodes.count > 1 ? "\(sb.id) · \(store.nodeName(sb.nodeId))" : sb.id)
                    .font(.caption2).foregroundStyle(.secondary).lineLimit(1)
            }
            Spacer()
            if store.busy.contains(sb.id) {
                ProgressView().controlSize(.small)
            } else {
                Text(sb.state).font(.caption).foregroundStyle(stateColor)
            }
            Menu {
                if sb.state == "running" {
                    Button("Open preview") { store.openPreview(sb) }
                    Button("Sleep") { store.run(sb.id, "sleep") }
                    Button("Stop") { store.run(sb.id, "stop") }
                }
                if sb.state == "sleeping" || sb.state == "stopped" {
                    Button("Start") { store.run(sb.id, "start") }
                }
                Divider()
                Button("Copy ID") { Store.copy(sb.id) }
                Button("Copy shell command") { Store.copy("tupac sandbox ssh \(sb.id)") }
            } label: {
                Image(systemName: "ellipsis.circle")
            }
            .menuStyle(.button)
            .buttonStyle(.borderless)
            .menuIndicator(.hidden)
            .fixedSize()
        }
        .padding(.vertical, 3)
        .help(sb.stateReason ?? "")
    }

    private var stateColor: Color {
        switch sb.state {
        case "running": return .green
        case "error", "unknown": return .red
        case "sleeping", "stopped": return .secondary
        default: return .orange
        }
    }
}
