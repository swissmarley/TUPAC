// Package driver defines the compute driver contract (RFC 0001 §7.1). Drivers turn a
// sandbox record into a running VM and back; the engine owns state, scheduling and storage.
package driver

import (
	"context"
	"errors"

	"github.com/swissmarley/tupac/internal/agentclient"
	"github.com/swissmarley/tupac/internal/image"
	"github.com/swissmarley/tupac/internal/sandbox"
)

// Capabilities describe what a driver supports on this host.
type Capabilities struct {
	Name          string     `json:"name"`
	OS            sandbox.OS `json:"os"`
	MaxConcurrent int        `json:"maxConcurrent"` // 0 = unbounded (resource-limited only)
	SaveRestore   bool       `json:"saveRestore"`
	Available     bool       `json:"available"`
	Reason        string     `json:"reason,omitempty"`
}

// StartOptions tune Start.
type StartOptions struct {
	// WaitAgent waits for tupac-agent to answer (default true). Disabled when booting a
	// macOS base image that does not have the agent yet (image sealing).
	SkipAgent bool
	// Resume restores the saved machine state if one exists.
	Resume bool
}

// Driver is implemented by each compute backend.
type Driver interface {
	Capabilities(ctx context.Context) Capabilities
	// Prepare creates the sandbox's disks (CoW clones) and runtime files. Idempotent.
	Prepare(ctx context.Context, sb *sandbox.Sandbox, img image.Image) error
	// Start boots (or resumes) the VM and, unless SkipAgent, waits for the agent.
	Start(ctx context.Context, sb *sandbox.Sandbox, img image.Image, opt StartOptions) error
	// Stop shuts the VM down; force skips the graceful guest shutdown.
	Stop(ctx context.Context, sb *sandbox.Sandbox, force bool) error
	// Suspend saves machine state to disk and exits the VM process (sleep).
	Suspend(ctx context.Context, sb *sandbox.Sandbox) error
	// Destroy kills the VM if needed and removes runtime files. Disk removal is done by the
	// engine through the storage trash. Idempotent.
	Destroy(ctx context.Context, sb *sandbox.Sandbox) error
	// Alive reports whether the sandbox's VM process is running and belongs to us.
	Alive(ctx context.Context, sb *sandbox.Sandbox) (bool, error)
	// Agent opens a client to the sandbox's guest agent.
	Agent(sb *sandbox.Sandbox) (*agentclient.Client, error)
}

// NetworkChecker is implemented by drivers that can reject network profiles up front.
type NetworkChecker interface {
	CheckNetwork(profile sandbox.NetworkProfile) error
}

// Snapshotter is implemented by drivers that can pause a running VM and save its memory
// while keeping it running (used for consistent live snapshots).
type Snapshotter interface {
	Pause(ctx context.Context, sb *sandbox.Sandbox) error
	Resume(ctx context.Context, sb *sandbox.Sandbox) error
	// SaveState writes the machine state of a paused VM to path and leaves it paused.
	SaveState(ctx context.Context, sb *sandbox.Sandbox, path string) error
	// Disks lists the files that make up the sandbox's persistent state.
	Disks(sb *sandbox.Sandbox) []string
	// StatePath is where a saved machine state is resumed from on Start.
	StatePath(sb *sandbox.Sandbox) string
}

// ExitInspector is implemented by drivers that record why a VM process exited.
type ExitInspector interface {
	LastExit(sb *sandbox.Sandbox) (code int, reason string, ok bool)
}

// LogTailer is implemented by drivers that keep a per-VM log (tupac-vmm's).
type LogTailer interface {
	LogTail(sb *sandbox.Sandbox, n int64) string
}

// ErrVMLimit is returned when Apple's concurrent macOS VM limit was hit at start
// (layer 3 of the slot enforcement: the platform itself).
var ErrVMLimit = errors.New("driver: the host refused to start another macOS VM (system limit reached)")

// ErrUnsupportedNetwork is returned for network profiles the current build cannot enforce.
var ErrUnsupportedNetwork = errors.New("driver: network profile not enforceable yet")
