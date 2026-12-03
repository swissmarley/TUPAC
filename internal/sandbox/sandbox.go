// Package sandbox defines the sandbox domain model: specs, states and the lifecycle
// state machine from RFC 0001 §6.1.
package sandbox

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

// OS is the guest operating system.
type OS string

const (
	Linux OS = "linux"
	MacOS OS = "macos"
)

// State is a sandbox lifecycle state.
type State string

const (
	Queued       State = "queued"
	Provisioning State = "provisioning"
	Starting     State = "starting"
	Running      State = "running"
	Stopping     State = "stopping"
	Stopped      State = "stopped"
	Sleeping     State = "sleeping"
	Snapshotting State = "snapshotting"
	Restoring    State = "restoring"
	Error        State = "error"
	Destroying   State = "destroying"
	Destroyed    State = "destroyed"
)

// AllStates lists every state.
var AllStates = []State{Queued, Provisioning, Starting, Running, Stopping, Stopped, Sleeping,
	Snapshotting, Restoring, Error, Destroying, Destroyed}

// transitions is the allowed-transition table (RFC 0001 §6.1).
var transitions = map[State][]State{
	Queued:       {Provisioning, Destroyed, Destroying},
	Provisioning: {Starting, Error, Destroying},
	Starting:     {Running, Error, Stopping, Destroying},
	Running:      {Stopping, Snapshotting, Sleeping, Error, Destroying},
	Stopping:     {Stopped, Error, Destroying},
	Stopped:      {Starting, Restoring, Destroying, Queued},
	Sleeping:     {Starting, Restoring, Destroying, Stopped, Queued},
	Snapshotting: {Running, Error, Destroying},
	Restoring:    {Starting, Stopped, Sleeping, Error, Destroying},
	Error:        {Starting, Destroying, Stopped},
	Destroying:   {Destroyed, Error},
	Destroyed:    {},
}

// ErrInvalidTransition is returned for disallowed state changes.
var ErrInvalidTransition = errors.New("sandbox: invalid state transition")

// CanTransition reports whether from -> to is allowed.
func CanTransition(from, to State) bool {
	for _, s := range transitions[from] {
		if s == to {
			return true
		}
	}
	return false
}

// CheckTransition returns ErrInvalidTransition (wrapped with context) if from -> to is not allowed.
func CheckTransition(from, to State) error {
	if CanTransition(from, to) {
		return nil
	}
	return fmt.Errorf("%w: %s -> %s", ErrInvalidTransition, from, to)
}

// Terminal reports whether s is final.
func (s State) Terminal() bool { return s == Destroyed }

// HoldsMacOSSlot reports whether a macOS sandbox in state s may have a live VM process and
// therefore must hold a slot lease (RFC 0001 §6.2). Error releases the slot only after the
// VMM process is confirmed dead, which callers handle explicitly.
func (s State) HoldsMacOSSlot() bool {
	switch s {
	case Provisioning, Starting, Running, Snapshotting, Stopping, Restoring:
		return true
	}
	return false
}

// HasVM reports whether a VM process is expected to exist in state s.
func (s State) HasVM() bool {
	switch s {
	case Starting, Running, Snapshotting, Stopping:
		return true
	}
	return false
}

// NetworkProfile is a sandbox network isolation profile.
type NetworkProfile string

const (
	NetIsolated     NetworkProfile = "isolated"
	NetInternetOnly NetworkProfile = "internet-only"
	NetBridge       NetworkProfile = "bridge"
)

// Resources are the virtual hardware of a sandbox.
type Resources struct {
	CPU       int    `json:"cpu"`
	MemoryMiB uint64 `json:"memoryMiB"`
	DiskGiB   uint64 `json:"diskGiB"`
}

// MemoryBytes returns memory in bytes.
func (r Resources) MemoryBytes() uint64 { return r.MemoryMiB << 20 }

// DiskBytes returns disk size in bytes.
func (r Resources) DiskBytes() uint64 { return r.DiskGiB << 30 }

// Network configures sandbox networking.
type Network struct {
	Profile NetworkProfile `json:"profile"`
	Egress  Egress         `json:"egress,omitempty"`
}

// Egress refines the profile: allow/deny rules ("10.0.0.0/8", "1.2.3.4:443",
// "github.com", "*.npmjs.org:443"). Any allow rule turns the sandbox into allowlist mode.
type Egress struct {
	Allow          []string `json:"allow,omitempty"`
	Deny           []string `json:"deny,omitempty"`
	LogConnections bool     `json:"logConnections,omitempty"`
}

// Mount is a virtio-fs share.
type Mount struct {
	Volume   string `json:"volume,omitempty"`
	HostPath string `json:"hostPath,omitempty"`
	Target   string `json:"target"`
	ReadOnly bool   `json:"readOnly,omitempty"`
}

// Lifecycle configures TTL and sleeping.
type Lifecycle struct {
	TTL            time.Duration `json:"ttl,omitempty"`
	AutoSleepAfter time.Duration `json:"autoSleepAfter,omitempty"`
	RestartPolicy  string        `json:"restartPolicy,omitempty"` // never | on-failure | always
	// WakeOnRequest starts a sleeping/stopped sandbox when a preview request arrives
	// (nil = true).
	WakeOnRequest *bool `json:"wakeOnRequest,omitempty"`
}

// Wakes reports whether preview traffic wakes the sandbox.
func (l Lifecycle) Wakes() bool { return l.WakeOnRequest == nil || *l.WakeOnRequest }

// Scheduling configures capacity behaviour.
type Scheduling struct {
	OnCapacity   string        `json:"onCapacity,omitempty"` // reject | queue
	QueueTimeout time.Duration `json:"queueTimeout,omitempty"`
	Priority     int           `json:"priority,omitempty"`
	Node         string        `json:"node,omitempty"`
}

// Spec is the desired configuration of a sandbox.
type Spec struct {
	Name       string            `json:"name,omitempty"`
	Image      string            `json:"image"`
	OS         OS                `json:"os,omitempty"`
	Driver     string            `json:"driver,omitempty"`
	Resources  Resources         `json:"resources"`
	Network    Network           `json:"network"`
	Mounts     []Mount           `json:"mounts,omitempty"`
	Toolchains []string          `json:"toolchains,omitempty"`
	Env        map[string]string `json:"env,omitempty"`
	Lifecycle  Lifecycle         `json:"lifecycle"`
	Scheduling Scheduling        `json:"scheduling"`
	Labels     map[string]string `json:"labels,omitempty"`
	Rosetta    bool              `json:"rosetta,omitempty"`
	Source     *Source           `json:"source,omitempty"`
	// Previews are created together with the sandbox.
	Previews []PreviewSpec `json:"previews,omitempty"`
}

// Validate checks a spec after defaults have been applied.
func (s *Spec) Validate() error {
	var errs []error
	for i := range s.Previews {
		if s.Previews[i].Access == "" {
			s.Previews[i].Access = AccessPrivate
		}
		if err := s.Previews[i].Validate(); err != nil {
			errs = append(errs, err)
		}
	}
	if strings.TrimSpace(s.Image) == "" {
		errs = append(errs, errors.New("image is required"))
	}
	switch s.OS {
	case Linux, MacOS:
	default:
		errs = append(errs, fmt.Errorf("os must be linux or macos, got %q", s.OS))
	}
	if s.Resources.CPU < 1 {
		errs = append(errs, errors.New("resources.cpu must be >= 1"))
	}
	minMem := uint64(128)
	if s.OS == MacOS {
		minMem = 2048
	}
	if s.Resources.MemoryMiB < minMem {
		errs = append(errs, fmt.Errorf("resources.memoryMiB must be >= %d for %s", minMem, s.OS))
	}
	if s.Resources.DiskGiB < 1 {
		errs = append(errs, errors.New("resources.diskGiB must be >= 1"))
	}
	switch s.Network.Profile {
	case NetIsolated, NetInternetOnly, NetBridge:
	default:
		errs = append(errs, fmt.Errorf("network.profile must be isolated|internet-only|bridge, got %q", s.Network.Profile))
	}
	switch s.Scheduling.OnCapacity {
	case "", "reject", "queue":
	default:
		errs = append(errs, fmt.Errorf("scheduling.onCapacity must be reject|queue, got %q", s.Scheduling.OnCapacity))
	}
	switch s.Lifecycle.RestartPolicy {
	case "", "never", "on-failure", "always":
	default:
		errs = append(errs, fmt.Errorf("lifecycle.restartPolicy invalid: %q", s.Lifecycle.RestartPolicy))
	}
	if s.Rosetta && s.OS != Linux {
		errs = append(errs, errors.New("rosetta is only available for linux sandboxes"))
	}
	if len(s.Toolchains) > 0 && s.OS != MacOS {
		errs = append(errs, errors.New("toolchains are only available for macos sandboxes"))
	}
	for i, m := range s.Mounts {
		if (m.Volume == "") == (m.HostPath == "") {
			errs = append(errs, fmt.Errorf("mounts[%d]: exactly one of volume or hostPath is required", i))
		}
		if !strings.HasPrefix(m.Target, "/") {
			errs = append(errs, fmt.Errorf("mounts[%d]: target must be absolute", i))
		}
	}
	return errors.Join(errs...)
}

// Sandbox is the persisted record of a sandbox.
type Sandbox struct {
	ID           string    `json:"id"`
	Spec         Spec      `json:"spec"`
	DesiredState State     `json:"desiredState"`
	State        State     `json:"state"`
	StateReason  string    `json:"stateReason,omitempty"`
	Generation   int64     `json:"generation"`
	ObservedGen  int64     `json:"observedGeneration"`
	NodeID       string    `json:"nodeId,omitempty"`
	LeaseID      string    `json:"leaseId,omitempty"`
	CreatedAt    time.Time `json:"createdAt"`
	UpdatedAt    time.Time `json:"updatedAt"`
	ExpiresAt    time.Time `json:"expiresAt,omitempty"`
	LastActivity time.Time `json:"lastActivityAt,omitempty"`
	GuestIP      string    `json:"guestIP,omitempty"`
}

// Transition moves the sandbox to state "to" if allowed, updating timestamps.
func (sb *Sandbox) Transition(to State, reason string, now time.Time) error {
	if err := CheckTransition(sb.State, to); err != nil {
		return err
	}
	sb.State = to
	sb.StateReason = reason
	sb.UpdatedAt = now
	return nil
}

// Snapshot is a point-in-time copy of a sandbox's disks (and optionally its memory).
type Snapshot struct {
	ID        string    `json:"id"`
	SandboxID string    `json:"sandboxId"`
	Name      string    `json:"name,omitempty"`
	OS        OS        `json:"os"`
	Image     string    `json:"image"`
	Resources Resources `json:"resources"`
	// HasMemory: the snapshot includes saved machine state (restore in place only).
	HasMemory bool      `json:"hasMemory"`
	SizeBytes uint64    `json:"sizeBytes"`
	CreatedAt time.Time `json:"createdAt"`
}

// Preview access modes.
const (
	AccessPrivate = "private" // API key, one-time-link session cookie or mapped tailnet identity
	AccessTailnet = "tailnet" // any client connecting over the tailnet (or loopback)
	AccessPublic  = "public"  // no auth (still only on TUPAC's own listeners)
)

// PreviewSpec requests a preview of a guest port.
type PreviewSpec struct {
	Port   int    `json:"port"`
	Access string `json:"access,omitempty"`
}

// Validate checks a preview spec (after defaults).
func (p PreviewSpec) Validate() error {
	if p.Port < 1 || p.Port > 65535 {
		return fmt.Errorf("preview port %d out of range", p.Port)
	}
	switch p.Access {
	case AccessPrivate, AccessTailnet, AccessPublic:
		return nil
	}
	return fmt.Errorf("preview access must be private, tailnet or public, got %q", p.Access)
}

// Preview exposes one guest port through the preview proxy.
type Preview struct {
	ID        string    `json:"id"`
	SandboxID string    `json:"sandboxId"`
	Port      int       `json:"port"`
	Access    string    `json:"access"`
	Hostname  string    `json:"hostname"`
	URL       string    `json:"url"`
	CreatedAt time.Time `json:"createdAt"`
}

// Source selects what a new sandbox's disk is created from (default: its image).
type Source struct {
	Snapshot string `json:"snapshot,omitempty"`
}
