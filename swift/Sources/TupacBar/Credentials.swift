import Foundation
import Security

/// Endpoint (UserDefaults) and API key (login Keychain). Falls back to the tupac CLI's
/// ~/.config/tupac/credentials and $TUPAC_HOST / $TUPAC_TOKEN.
enum Credentials {
    static let service = "dev.tupac.bar"
    static let defaultEndpoint = "http://127.0.0.1:7443"

    static var endpoint: String {
        get {
            UserDefaults.standard.string(forKey: "endpoint")
                ?? ProcessInfo.processInfo.environment["TUPAC_HOST"].flatMap { $0.hasPrefix("http") ? $0 : nil }
                ?? defaultEndpoint
        }
        set { UserDefaults.standard.set(newValue, forKey: "endpoint") }
    }

    static var token: String {
        if let k = keychainToken(), !k.isEmpty { return k }
        if let env = ProcessInfo.processInfo.environment["TUPAC_TOKEN"], !env.isEmpty { return env }
        let file = FileManager.default.homeDirectoryForCurrentUser.appendingPathComponent(".config/tupac/credentials")
        return (try? String(contentsOf: file, encoding: .utf8))?.trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
    }

    static func keychainToken() -> String? {
        let q: [String: Any] = [kSecClass as String: kSecClassGenericPassword, kSecAttrService as String: service,
                                kSecAttrAccount as String: "api-key", kSecReturnData as String: true,
                                kSecMatchLimit as String: kSecMatchLimitOne]
        var out: CFTypeRef?
        guard SecItemCopyMatching(q as CFDictionary, &out) == errSecSuccess, let d = out as? Data else { return nil }
        return String(data: d, encoding: .utf8)
    }

    @discardableResult
    static func saveToken(_ token: String) -> Bool {
        let base: [String: Any] = [kSecClass as String: kSecClassGenericPassword, kSecAttrService as String: service,
                                   kSecAttrAccount as String: "api-key"]
        SecItemDelete(base as CFDictionary)
        if token.isEmpty { return true }
        var add = base
        add[kSecValueData as String] = Data(token.utf8)
        add[kSecAttrAccessible as String] = kSecAttrAccessibleAfterFirstUnlockThisDeviceOnly
        return SecItemAdd(add as CFDictionary, nil) == errSecSuccess
    }

    static var client: APIClient? {
        guard let url = URL(string: endpoint) else { return nil }
        return APIClient(baseURL: url, token: token)
    }
}
