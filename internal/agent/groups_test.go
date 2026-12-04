package agent

import (
	"reflect"
	"testing"
)

func TestSupplementaryGroups(t *testing.T) {
	// A typical macOS admin account: more than 16 groups, primary group staff (20).
	gids := []uint32{20, 12, 61, 79, 80, 81, 98, 701, 33, 100, 204, 250, 395, 398, 399, 400, 702, 703}
	got := supplementaryGroups(20, gids, 16)
	if len(got) != 16 {
		t.Fatalf("got %d groups, want 16: %v", len(got), got)
	}
	if want := []uint32{20, 80, 12, 61, 79}; !reflect.DeepEqual(got[:5], want) {
		t.Fatalf("got %v, want it to start with %v", got, want)
	}
	seen := map[uint32]bool{}
	for _, g := range got {
		if seen[g] {
			t.Fatalf("duplicate group %d in %v", g, got)
		}
		seen[g] = true
	}

	// No cap: everything is kept, the primary group first.
	got = supplementaryGroups(1000, []uint32{27, 1000, 4}, 0)
	if want := []uint32{1000, 27, 4}; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}
