import XCTest
@testable import TupacBar

final class ModelsTests: XCTestCase {
    func testDecodesAPIPayloads() throws {
        let json = """
        {"items":[{"id":"sbx-abc","name":"dev","os":"macos","state":"running","image":"macos-15","resources":{"cpu":4,"memoryMiB":4096,"diskGiB":80},
        "network":{"profile":"isolated"},"nodeId":"node-x","createdAt":"2026-11-30T13:27:23.507123Z","lifecycle":{"ttl":"1h"}}]}
        """
        let list = try JSONDecoder.tupac.decode(SandboxList.self, from: Data(json.utf8))
        XCTAssertEqual(list.items.first?.displayName, "dev")
        XCTAssertTrue(list.items.first?.isMacOS ?? false)
        let ks = try JSONDecoder.tupac.decode(KillSwitch.self, from: Data(#"{"engaged":true,"mode":"freeze","engagedAt":"2026-11-30T13:27:23Z"}"#.utf8))
        XCTAssertTrue(ks.engaged)
        XCTAssertNotNil(ks.engagedAt)
    }
}
