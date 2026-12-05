package sandbox

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestTransitionTableIsClosed(t *testing.T) {
	known := map[State]bool{}
	for _, s := range AllStates {
		known[s] = true
		if _, ok := transitions[s]; !ok {
			t.Errorf("state %s missing from transition table", s)
		}
	}
	for from, tos := range transitions {
		if !known[from] {
			t.Errorf("unknown state %s in table", from)
		}
		for _, to := range tos {
			if !known[to] {
				t.Errorf("unknown target %s from %s", to, from)
			}
		}
	}
}

func TestEveryNonTerminalStateCanReachDestroyed(t *testing.T) {
	for _, start := range AllStates {
		seen := map[State]bool{start: true}
		frontier := []State{start}
		for len(frontier) > 0 {
			s := frontier[0]
			frontier = frontier[1:]
			for _, n := range transitions[s] {
				if !seen[n] {
					seen[n] = true
					frontier = append(frontier, n)
				}
			}
		}
		if !seen[Destroyed] {
			t.Errorf("state %s cannot reach destroyed (teardown must always be possible)", start)
		}
	}
}

func TestHappyPathAndInvalid(t *testing.T) {
	sb := &Sandbox{State: Provisioning}
	now := time.Now()
	for _, to := range []State{Starting, Running, Sleeping, Starting, Running, Stopping, Stopped, Destroying, Destroyed} {
		if err := sb.Transition(to, "", now); err != nil {
			t.Fatalf("transition to %s: %v", to, err)
		}
	}
	if err := sb.Transition(Running, "", now); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("destroyed -> running must fail, got %v", err)
	}
	if CanTransition(Stopped, Running) {
		t.Error("stopped -> running must go through starting")
	}
}

func TestSlotHolding(t *testing.T) {
	for _, s := range []State{Stopped, Sleeping, Queued, Destroyed, Error} {
		if s.HoldsMacOSSlot() {
			t.Errorf("%s must not hold a slot", s)
		}
	}
	for _, s := range []State{Provisioning, Starting, Running, Snapshotting, Stopping, Restoring} {
		if !s.HoldsMacOSSlot() {
			t.Errorf("%s must hold a slot", s)
		}
	}
}

func TestSpecValidate(t *testing.T) {
	good := Spec{Image: "ubuntu:24.04", OS: Linux, Resources: Resources{CPU: 1, MemoryMiB: 512, DiskGiB: 5}, Network: Network{Profile: NetInternetOnly}}
	if err := good.Validate(); err != nil {
		t.Fatal(err)
	}
	bad := good
	bad.OS = MacOS
	bad.Rosetta = true
	if err := bad.Validate(); err == nil {
		t.Fatal("macos with 512MiB and rosetta must fail")
	}
	bad = good
	bad.Mounts = []Mount{{Volume: "v", HostPath: "/x", Target: "rel"}}
	if err := bad.Validate(); err == nil {
		t.Fatal("bad mount must fail")
	}
}

func TestProblems(t *testing.T) {
	err := error(ErrMacOSSlotsExhausted(SlotsInfo{Total: 2, Used: 2}, time.Minute))
	if !IsProblem(err, ProblemMacOSSlots) {
		t.Fatal("expected slots problem")
	}
	p, _ := AsProblem(err)
	if p.Status != 429 || p.URI() != "https://tupac.dev/problems/capacity/macos-slots-exhausted" {
		t.Fatalf("unexpected %+v", p)
	}
}

func TestMountTargets(t *testing.T) {
	linux := Spec{Image: "ubuntu:24.04", OS: Linux, Resources: Resources{CPU: 1, MemoryMiB: 512, DiskGiB: 5}, Network: Network{Profile: NetInternetOnly}}
	mac := linux
	mac.OS, mac.Resources.MemoryMiB = MacOS, 4096
	for _, c := range []struct {
		spec   Spec
		target string
		ok     bool
	}{
		{linux, "/data", true},
		{linux, "/home/dev/src/", true},
		{linux, "/", false},
		{linux, "/proc/x", false},
		{linux, "/dev", false},
		{linux, "/.tupac/agent", false},
		{linux, "/devices", true},
		{mac, "/Users/admin/src", true},
		{mac, "/tmp/cache", true},
		{mac, "/Volumes/data", true},
		{mac, "/data", false},
		{mac, "/Users", false},
		{mac, "/usr/bin/x", false},
	} {
		s := c.spec
		s.Mounts = []Mount{{Volume: "v", Target: c.target}}
		if err := s.Validate(); (err == nil) != c.ok {
			t.Errorf("%s target %q: ok=%v, got %v", s.OS, c.target, c.ok, err)
		}
	}
	dup := linux
	dup.Mounts = []Mount{{Volume: "a", Target: "/data"}, {Volume: "b", Target: "/data/"}}
	if err := dup.Validate(); err == nil || !strings.Contains(err.Error(), "already targets /data") {
		t.Fatalf("two mounts at one target must fail: %v", err)
	}
}
