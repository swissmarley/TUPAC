package cluster

import (
	"errors"
	"testing"

	"github.com/swissmarley/tupac/pkg/types"
)

func capy(slotsUsed int, usedMem uint64) types.Capacity {
	return types.Capacity{MacOSSlots: types.Slots{Total: 2, Used: slotsUsed}, MemoryBudget: 12 << 30, UsedMemory: usedMem,
		Drivers: []types.Driver{{OS: "linux", Available: true}, {OS: "macos", Available: true}}}
}

func TestPlacement(t *testing.T) {
	local := Candidate{NodeID: "node-local", Local: true, Capacity: capy(2, 8<<30)}
	b := Candidate{NodeID: "node-b", Capacity: capy(0, 1<<30), Images: []string{"macos:macos-15"}}
	c := Candidate{NodeID: "node-c", Capacity: capy(1, 0)}
	got, err := Place([]Candidate{local, b, c}, PlacementRequest{OS: "macos", Image: "macos-15", MemoryBytes: 4 << 30})
	if err != nil || got.NodeID != "node-b" {
		t.Fatalf("macOS goes to a node with free slots and the image: %v %v", got.NodeID, err)
	}
	b.Capacity.MacOSSlots.Used = 2
	c.Capacity.MacOSSlots.Used = 2
	if _, err := Place([]Candidate{local, b, c}, PlacementRequest{OS: "macos"}); !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("all slots used: %v", err)
	}
	if got, err := Place([]Candidate{local, b, c}, PlacementRequest{OS: "macos", Queue: true}); err != nil || got.NodeID == "" {
		t.Fatalf("queue placement: %v", err)
	}
	if got, _ := Place([]Candidate{local, b, c}, PlacementRequest{OS: "linux", MemoryBytes: 1 << 30}); got.NodeID != "node-c" {
		t.Fatalf("linux goes to the least loaded node: %s", got.NodeID)
	}
	if got, err := Place([]Candidate{local, b, c}, PlacementRequest{Node: "node-local"}); err != nil || !got.Local {
		t.Fatalf("pinned: %v %v", got, err)
	}
	if _, err := Place([]Candidate{local}, PlacementRequest{Node: "node-x"}); err == nil {
		t.Fatal("unknown pinned node")
	}
	frozen := c
	frozen.Capacity.Frozen = true
	if got, _ := Place([]Candidate{frozen, local}, PlacementRequest{}); got.NodeID != "node-local" {
		t.Fatal("frozen (drained/kill switch) nodes take no sandboxes")
	}
	noMac := Candidate{NodeID: "linux-only", Capacity: types.Capacity{Drivers: []types.Driver{{OS: "linux", Available: true}}}}
	if _, err := Place([]Candidate{noMac}, PlacementRequest{OS: "macos"}); err == nil || errors.Is(err, ErrNoCapacity) {
		t.Fatalf("no macOS driver: %v", err)
	}
}
