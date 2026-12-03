import ServiceManagement
import SwiftUI

struct SettingsView: View {
    @EnvironmentObject var store: Store
    @State private var endpoint = Credentials.endpoint
    @State private var token = ""
    @State private var saved = false
    @State private var openAtLogin = SMAppService.mainApp.status == .enabled

    var body: some View {
        Form {
            Section {
                TextField("API endpoint", text: $endpoint, prompt: Text(Credentials.defaultEndpoint))
                SecureField("API key", text: $token, prompt: Text(Credentials.keychainToken() == nil ? "tpc_…" : "stored in Keychain"))
                Text("Create a key on the TUPAC host: tupac key create --name tupacbar --scope admin. Over Tailscale use https://<tupac address>:7443 and run tupac ca install first.")
                    .font(.caption).foregroundStyle(.secondary)
            }
            Toggle("Open TupacBar at login", isOn: $openAtLogin)
                .onChange(of: openAtLogin) { _, on in
                    do {
                        if on { try SMAppService.mainApp.register() } else { try SMAppService.mainApp.unregister() }
                    } catch {
                        openAtLogin = SMAppService.mainApp.status == .enabled
                    }
                }
            HStack {
                Spacer()
                if saved { Text("Saved").foregroundStyle(.secondary) }
                Button("Save") {
                    Credentials.endpoint = endpoint.trimmingCharacters(in: .whitespaces)
                    if !token.isEmpty { Credentials.saveToken(token.trimmingCharacters(in: .whitespacesAndNewlines)) }
                    token = ""
                    saved = true
                    store.start()
                }
                .keyboardShortcut(.defaultAction)
            }
        }
        .padding(20)
        .frame(width: 460)
    }
}
