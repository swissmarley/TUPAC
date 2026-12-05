// Package vmm is the Go side of the worker <-> tupac-vmm contract: the VM spec file,
// runtime records, process spawning/identification and the JSON-RPC control client.
//
// The Swift implementation lives in swift/Sources/TupacVMM and must stay in sync with the
// JSON shapes defined here (see also api/vmm/vmm.schema.json).
package vmm

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// SpecVersion is bumped on incompatible changes to Spec.
const SpecVersion = 1

// AgentVsockPort is the guest port tupac-agent listens on.
const AgentVsockPort = 1024

// Spec is written to <runtime>/<id>/spec.json and passed to `tupac-vmm run --spec`.
type Spec struct {
	Version     int        `json:"version"`
	SandboxID   string     `json:"sandboxId"`
	OS          string     `json:"os"` // linux | macos
	CPU         int        `json:"cpu"`
	MemoryBytes uint64     `json:"memoryBytes"`
	Disks       []Disk     `json:"disks"`
	Linux       *LinuxBoot `json:"linux,omitempty"`
	MacOS       *MacOSBoot `json:"macos,omitempty"`
	Network     Network    `json:"network"`
	Vsock       Vsock      `json:"vsock"`
	Shares      []Share    `json:"shares,omitempty"`
	Console     Console    `json:"console"`
	Control     Control    `json:"control"`
	Balloon     bool       `json:"balloon"`
	// RestoreState, when set, resumes from a saved machine state instead of cold booting.
	RestoreState string `json:"restoreState,omitempty"`
	ExitFile     string `json:"exitFile"`
}

// Disk is a virtio-blk device backed by a raw (or ASIF) image.
type Disk struct {
	Path     string `json:"path"`
	ReadOnly bool   `json:"readOnly,omitempty"`
	// Sync: "full" (default, safest), "fsync" or "none".
	Sync string `json:"sync,omitempty"`
}

// LinuxBoot configures VZLinuxBootLoader.
type LinuxBoot struct {
	Kernel  string `json:"kernel"`
	Initrd  string `json:"initrd,omitempty"`
	Cmdline string `json:"cmdline"`
	Rosetta bool   `json:"rosetta,omitempty"`
	// MachineIdentifier is a file holding VZGenericMachineIdentifier.dataRepresentation.
	// Restoring a saved state needs the identifier the state was saved with; if the file does
	// not exist, tupac-vmm generates an identifier and writes it.
	MachineIdentifier string `json:"machineIdentifier,omitempty"`
}

// MacOSBoot configures VZMacOSBootLoader and the Mac platform.
type MacOSBoot struct {
	// HardwareModel is a file holding VZMacHardwareModel.dataRepresentation.
	HardwareModel string `json:"hardwareModel"`
	// MachineIdentifier is a file holding VZMacMachineIdentifier.dataRepresentation.
	// If it does not exist, tupac-vmm generates a fresh identifier and writes it.
	MachineIdentifier string  `json:"machineIdentifier"`
	AuxStorage        string  `json:"auxStorage"`
	Display           Display `json:"display"`
}

// Display configures the macOS guest framebuffer.
type Display struct {
	Width  int `json:"width"`
	Height int `json:"height"`
	PPI    int `json:"ppi"`
}

// Network modes.
const (
	NetNone       = "none"       // no NIC
	NetNAT        = "nat"        // VZNATNetworkDeviceAttachment (network.mode = "nat": no policy)
	NetFileHandle = "filehandle" // frames relayed to the TUPAC netstack (default)
)

// Network configures the guest NIC.
type Network struct {
	Mode       string `json:"mode"`
	MACAddress string `json:"macAddress,omitempty"`
	// SocketPath is the netstack's unixgram socket frames are sent to (NetFileHandle).
	SocketPath string `json:"socketPath,omitempty"`
	// LocalSocket is the unixgram socket tupac-vmm binds to receive frames. Both paths are
	// fixed, so either side can restart and the relay resumes.
	LocalSocket string `json:"localSocket,omitempty"`
}

// Vsock configures the agent bridge.
type Vsock struct {
	AgentPort    uint32 `json:"agentPort"`
	BridgeSocket string `json:"bridgeSocket"`
}

// RosettaShareTag is the virtio-fs tag of the Rosetta share tupac-vmm adds when
// LinuxBoot.Rosetta is set.
const RosettaShareTag = "rosetta"

// ShareTag is the virtio-fs tag of the i-th mount of a sandbox spec.
func ShareTag(i int) string { return fmt.Sprintf("tupac%d", i) }

// Share is a virtio-fs directory share.
type Share struct {
	Tag      string `json:"tag"`
	Path     string `json:"path"`
	ReadOnly bool   `json:"readOnly,omitempty"`
}

// Console configures the serial console log.
type Console struct {
	LogPath string `json:"logPath"`
}

// Control configures the JSON-RPC control socket.
type Control struct {
	Socket string `json:"socket"`
}

// Validate checks required fields.
func (s *Spec) Validate() error {
	var errs []error
	if s.Version != SpecVersion {
		errs = append(errs, fmt.Errorf("spec version %d unsupported", s.Version))
	}
	if s.SandboxID == "" || s.CPU < 1 || s.MemoryBytes == 0 || len(s.Disks) == 0 {
		errs = append(errs, errors.New("sandboxId, cpu, memoryBytes and at least one disk are required"))
	}
	switch s.OS {
	case "linux":
		if s.Linux == nil || s.Linux.Kernel == "" {
			errs = append(errs, errors.New("linux boot config with kernel is required"))
		}
	case "macos":
		if s.MacOS == nil || s.MacOS.HardwareModel == "" || s.MacOS.AuxStorage == "" || s.MacOS.MachineIdentifier == "" {
			errs = append(errs, errors.New("macos boot config is incomplete"))
		}
	default:
		errs = append(errs, fmt.Errorf("unknown os %q", s.OS))
	}
	switch s.Network.Mode {
	case NetNone, NetNAT:
	case NetFileHandle:
		if s.Network.SocketPath == "" || s.Network.LocalSocket == "" {
			errs = append(errs, errors.New("network.socketPath and network.localSocket required for filehandle mode"))
		}
	default:
		errs = append(errs, fmt.Errorf("unknown network mode %q", s.Network.Mode))
	}
	for _, p := range []string{s.Vsock.BridgeSocket, s.Control.Socket} {
		if len(p) > 103 {
			errs = append(errs, fmt.Errorf("socket path too long for macOS (%d bytes): %s", len(p), p))
		}
	}
	if s.Control.Socket == "" || s.Vsock.BridgeSocket == "" || s.ExitFile == "" {
		errs = append(errs, errors.New("control.socket, vsock.bridgeSocket and exitFile are required"))
	}
	return errors.Join(errs...)
}

// Exit codes written by tupac-vmm (also mirrored in exit.json).
const (
	ExitClean         = 0  // guest stopped cleanly / stop requested
	ExitGuestError    = 10 // VM stopped with an error
	ExitConfigError   = 11 // invalid configuration
	ExitVMLimit       = 12 // Apple's concurrent macOS VM limit was hit
	ExitRestoreFailed = 13 // restoring saved state failed
	ExitUnsupported   = 14 // host does not support virtualization
	ExitSaved         = 15 // state saved to disk and VM exited (sleep)
)

// ExitInfo is written by tupac-vmm to Spec.ExitFile right before it exits.
type ExitInfo struct {
	Code    int       `json:"code"`
	Reason  string    `json:"reason"`
	Message string    `json:"message,omitempty"`
	At      time.Time `json:"at"`
}

// ReadExit reads an exit file; os.ErrNotExist means the VMM has not exited (or crashed hard).
func ReadExit(path string) (ExitInfo, error) {
	var e ExitInfo
	b, err := os.ReadFile(path)
	if err != nil {
		return e, err
	}
	return e, json.Unmarshal(b, &e)
}

// Paths are the per-sandbox runtime files (kept short for the 104-byte sun_path limit).
type Paths struct {
	Dir     string
	Spec    string
	Record  string
	Control string
	Agent   string
	Net     string // netstack side of the frame relay
	VMMNet  string // tupac-vmm side of the frame relay
	Exit    string
	Log     string
}

// RuntimePaths returns the runtime file layout for a sandbox.
func RuntimePaths(runtimeDir, sandboxID string) Paths {
	d := filepath.Join(runtimeDir, sandboxID)
	return Paths{
		Dir:     d,
		Spec:    filepath.Join(d, "spec.json"),
		Record:  filepath.Join(d, "record.json"),
		Control: filepath.Join(d, "ctl.sock"),
		Agent:   filepath.Join(d, "agent.sock"),
		Net:     filepath.Join(d, "net.sock"),
		VMMNet:  filepath.Join(d, "vnet.sock"),
		Exit:    filepath.Join(d, "exit.json"),
		Log:     filepath.Join(d, "vmm.log"),
	}
}

// WriteJSON atomically writes v as JSON to path (0600).
func WriteJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// ReadJSON reads JSON from path into v.
func ReadJSON(path string, v any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}
