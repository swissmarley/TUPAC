package cluster

import (
	"errors"
	"fmt"
	"slices"
	"sort"

	"github.com/swissmarley/tupac/pkg/types"
)

// Candidate is a node that may receive a sandbox.
type Candidate struct {
	NodeID    string
	Local     bool
	Capacity  types.Capacity
	Images    []string // "os:ref"
	Sandboxes int
}

// PlacementRequest is what placement knows about a new sandbox.
type PlacementRequest struct {
	OS          string // linux | macos ("" = linux)
	Image       string
	MemoryBytes uint64
	Node        string // scheduling.node: pin to a node ID or name
	Queue       bool   // onCapacity = queue: accept a full node rather than failing
}

// ErrNoCapacity means no node can take the sandbox now.
var ErrNoCapacity = errors.New("no node has capacity for this sandbox")

func supports(c types.Capacity, os string) bool {
	for _, d := range c.Drivers {
		if d.OS == os && d.Available {
			return true
		}
	}
	return len(c.Drivers) == 0 && os == "linux" // old workers without driver info
}

func fits(c types.Capacity, req PlacementRequest) bool {
	if c.Frozen {
		return false
	}
	if req.OS == "macos" && c.MacOSSlots.Total-c.MacOSSlots.Used-c.MacOSSlots.Foreign <= 0 {
		return false
	}
	if c.MemoryBudget > 0 && c.UsedMemory+req.MemoryBytes > c.MemoryBudget {
		return false
	}
	return true
}

// Place filters and scores candidates (RFC 0001 §12.3): driver/OS support and the pinned
// node first; then free macOS slots and memory; the score prefers nodes that already
// hold the image, then the most free memory, then the fewest sandboxes.
func Place(cands []Candidate, req PlacementRequest) (Candidate, error) {
	if req.OS == "" {
		req.OS = "linux"
	}
	var capable []Candidate
	for _, c := range cands {
		if req.Node != "" && c.NodeID != req.Node {
			continue
		}
		if supports(c.Capacity, req.OS) {
			capable = append(capable, c)
		}
	}
	if len(capable) == 0 {
		if req.Node != "" {
			return Candidate{}, fmt.Errorf("node %q is unknown, down, draining or cannot run %s sandboxes", req.Node, req.OS)
		}
		return Candidate{}, fmt.Errorf("no node can run %s sandboxes", req.OS)
	}
	var ok []Candidate
	for _, c := range capable {
		if fits(c.Capacity, req) {
			ok = append(ok, c)
		}
	}
	if len(ok) == 0 {
		if !req.Queue {
			return Candidate{}, ErrNoCapacity
		}
		ok = capable // queue on the best capable node
	}
	score := func(c Candidate) float64 {
		s := 0.0
		if slices.Contains(c.Images, req.OS+":"+req.Image) {
			s += 100
		}
		if b := c.Capacity.MemoryBudget; b > 0 {
			s += 50 * float64(b-min(b, c.Capacity.UsedMemory)) / float64(b)
		}
		if req.OS == "macos" {
			s += 10 * float64(c.Capacity.MacOSSlots.Total-c.Capacity.MacOSSlots.Used-c.Capacity.MacOSSlots.Foreign)
		}
		return s - float64(c.Sandboxes)
	}
	sort.SliceStable(ok, func(i, j int) bool {
		si, sj := score(ok[i]), score(ok[j])
		if si != sj {
			return si > sj
		}
		return ok[i].Local && !ok[j].Local // tie: stay local
	})
	return ok[0], nil
}
