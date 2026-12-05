// Command fakevmm is a test double for the Swift tupac-vmm. It speaks the same CLI and
// JSON-RPC control protocol, writes the same exit file, and serves a real tupac-agent on the
// vsock bridge socket (in-process, executing on the host). It lets the engine, drivers and
// crash-recovery logic be exercised end to end on Linux CI.
//
// Build it as "tupac-vmm" so process identification works:
//
//	go build -o /tmp/x/tupac-vmm ./internal/vmm/fakevmm
//
// Environment:
//
//	TUPAC_FAKE_MACOS_LIMIT=N  exit with code 12 if N other macOS fake VMs are running
//	TUPAC_FAKE_BOOT_DELAY=D   stay in "starting" for duration D
//
// Mount requests to the agent are checked against the spec's shares and recorded in
// mounts.json next to the spec, instead of mounting anything on the host.
package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	agentv1 "github.com/swissmarley/tupac/api/gen/agent/v1"
	"github.com/swissmarley/tupac/internal/agent"
	"github.com/swissmarley/tupac/internal/logging"
	"github.com/swissmarley/tupac/internal/vmm"
)

type fake struct {
	spec  vmm.Spec
	mu    sync.Mutex
	state string
	start time.Time
	// machineID stands for the VM's platform identifier. A saved state records it and, as
	// with Virtualization.framework, restores only into a VM with the same identifier.
	machineID string
}

func main() {
	if len(os.Args) < 2 || os.Args[1] != "run" {
		fmt.Fprintln(os.Stderr, "usage: tupac-vmm run --spec <path>")
		os.Exit(2)
	}
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	specPath := fs.String("spec", "", "spec path")
	_ = fs.Parse(os.Args[2:])
	var spec vmm.Spec
	if err := vmm.ReadJSON(*specPath, &spec); err != nil {
		os.Exit(vmm.ExitConfigError)
	}
	f := &fake{spec: spec, state: vmm.StateStarting, start: time.Now()}
	if err := spec.Validate(); err != nil {
		f.exit(vmm.ExitConfigError, "invalid-config", err.Error())
	}
	if spec.OS == "macos" {
		if _, err := os.Stat(spec.MacOS.HardwareModel); err != nil {
			f.exit(vmm.ExitConfigError, "invalid-config", "hardware model missing")
		}
		if lim := os.Getenv("TUPAC_FAKE_MACOS_LIMIT"); lim != "" {
			var n int
			fmt.Sscan(lim, &n)
			if others := runningMacOS(filepath.Dir(filepath.Dir(*specPath)), spec.SandboxID); others >= n {
				f.exit(vmm.ExitVMLimit, "vm-limit", "the number of VMs exceeds the system limit")
			}
		}
		f.machineID = machineID(spec.MacOS.MachineIdentifier, "fake-machine-id")
	} else {
		// A generic platform gets a fresh identifier unless the spec names a file for it.
		random := fmt.Sprintf("generic-%d-%d", os.Getpid(), time.Now().UnixNano())
		f.machineID = random
		if spec.Linux != nil && spec.Linux.MachineIdentifier != "" {
			f.machineID = machineID(spec.Linux.MachineIdentifier, random)
		}
	}

	al, err := agent.Listen("unix:" + spec.Vsock.BridgeSocket)
	if err != nil {
		f.exit(vmm.ExitConfigError, "bridge", err.Error())
	}
	as := agent.NewServer(logging.Discard())
	// A guest power-off ends the fake VM instead of touching the host.
	as.PowerOff = func(bool) error { f.exit(vmm.ExitClean, "guest-poweroff", ""); return nil }
	as.SetHostname = func(string) error { return nil } // never rename the host
	as.SetClock = func(time.Time) error { return nil } // nor set its clock
	as.ApplyMounts = func(mounts []*agentv1.ShareMount, rosettaTag string) error {
		return recordMounts(spec, filepath.Join(filepath.Dir(*specPath), "mounts.json"), mounts, rosettaTag)
	}
	go as.Serve(al)

	_ = os.Remove(spec.Control.Socket)
	cl, err := net.Listen("unix", spec.Control.Socket)
	if err != nil {
		f.exit(vmm.ExitConfigError, "control", err.Error())
	}
	go f.serve(cl)

	if spec.RestoreState != "" {
		// Restoring takes a moment, and the control socket answers "starting" meanwhile, as
		// tupac-vmm's does.
		time.Sleep(300 * time.Millisecond)
		if b, err := os.ReadFile(spec.RestoreState); err != nil || string(b) != savedState(f.machineID) {
			f.exit(vmm.ExitRestoreFailed, "restore-failed", `Error Domain=VZErrorDomain Code=12 "The virtual machine failed to restore with error “invalid argument”."`)
		}
	}

	if g, err := f.startGuestNet(); err != nil {
		f.exit(vmm.ExitConfigError, "network", err.Error())
	} else if g != nil {
		defer g.Close()
	}

	if d, err := time.ParseDuration(os.Getenv("TUPAC_FAKE_BOOT_DELAY")); err == nil {
		time.Sleep(d)
	}
	f.set(vmm.StateRunning)

	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGTERM, syscall.SIGINT)
	<-sigs
	f.exit(vmm.ExitClean, "signal", "terminated")
}

// MountRecord is what mounts.json holds: the last request, and how many were made over the
// sandbox's boots and wakes.
type MountRecord struct {
	Calls   int             `json:"calls"`
	Mounts  []RecordedShare `json:"mounts"`
	Rosetta string          `json:"rosetta,omitempty"`
}

// RecordedShare is one requested mount.
type RecordedShare struct {
	Tag      string `json:"tag"`
	Target   string `json:"target"`
	ReadOnly bool   `json:"readOnly,omitempty"`
}

// recordMounts fails as a guest would for a tag no virtio-fs device has, and records the
// request otherwise.
func recordMounts(spec vmm.Spec, path string, mounts []*agentv1.ShareMount, rosettaTag string) error {
	tags := map[string]bool{}
	for _, sh := range spec.Shares {
		tags[sh.Tag] = true
	}
	if spec.Linux != nil && spec.Linux.Rosetta {
		tags[vmm.RosettaShareTag] = true
	}
	var rec MountRecord
	_ = vmm.ReadJSON(path, &rec)
	rec.Calls++
	rec.Mounts, rec.Rosetta = nil, rosettaTag
	for _, m := range mounts {
		if !tags[m.Tag] {
			return fmt.Errorf("mount %s: no virtio-fs device has this tag", m.Tag)
		}
		rec.Mounts = append(rec.Mounts, RecordedShare{Tag: m.Tag, Target: m.Target, ReadOnly: m.ReadOnly})
	}
	if rosettaTag != "" && !tags[rosettaTag] {
		return fmt.Errorf("rosetta: no virtio-fs device has tag %s", rosettaTag)
	}
	return vmm.WriteJSON(path, rec)
}

// machineID reads the identifier in path, creating it with def if the file does not exist.
func machineID(path, def string) string {
	if b, err := os.ReadFile(path); err == nil && len(b) > 0 {
		return string(b)
	}
	_ = os.WriteFile(path, []byte(def), 0o600)
	return def
}

func savedState(machineID string) string { return "fake-saved-state for " + machineID }

func runningMacOS(runtimeDir, self string) int {
	entries, _ := os.ReadDir(runtimeDir)
	n := 0
	for _, e := range entries {
		if e.Name() == self {
			continue
		}
		var rec vmm.Record
		if vmm.ReadJSON(filepath.Join(runtimeDir, e.Name(), "record.json"), &rec) == nil && rec.OS == "macos" && vmm.Identify(rec) == nil {
			n++
		}
	}
	return n
}

func (f *fake) set(s string) {
	f.mu.Lock()
	f.state = s
	f.mu.Unlock()
}

func (f *fake) exit(code int, reason, msg string) {
	_ = vmm.WriteJSON(f.spec.ExitFile, vmm.ExitInfo{Code: code, Reason: reason, Message: msg, At: time.Now().UTC()})
	_ = os.Remove(f.spec.Control.Socket)
	os.Exit(code)
}

type req struct {
	ID     int64           `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

func (f *fake) serve(l net.Listener) {
	for {
		c, err := l.Accept()
		if err != nil {
			return
		}
		go func(c net.Conn) {
			defer c.Close()
			sc := bufio.NewScanner(c)
			for sc.Scan() {
				var r req
				if json.Unmarshal(sc.Bytes(), &r) != nil {
					return
				}
				result, after := f.handle(r)
				resp := map[string]any{"jsonrpc": "2.0", "id": r.ID}
				if e, ok := result.(error); ok {
					resp["error"] = map[string]any{"code": -32000, "message": e.Error()}
				} else {
					resp["result"] = result
				}
				b, _ := json.Marshal(resp)
				c.Write(append(b, '\n'))
				if after != nil {
					go after()
				}
			}
		}(c)
	}
}

func (f *fake) handle(r req) (any, func()) {
	f.mu.Lock()
	st := f.state
	f.mu.Unlock()
	switch r.Method {
	case "status":
		return vmm.Status{State: st, PID: os.Getpid(), SandboxID: f.spec.SandboxID, UptimeSec: int64(time.Since(f.start).Seconds()), CanSave: true}, nil
	case "pause":
		f.set(vmm.StatePaused)
		return map[string]any{}, nil
	case "resume":
		f.set(vmm.StateRunning)
		return map[string]any{}, nil
	case "stop", "kill":
		return map[string]any{}, func() { time.Sleep(50 * time.Millisecond); f.exit(vmm.ExitClean, r.Method, "") }
	case "save":
		var p vmm.SaveParams
		_ = json.Unmarshal(r.Params, &p)
		if err := os.WriteFile(p.Path, []byte(savedState(f.machineID)), 0o600); err != nil {
			return err, nil
		}
		if !p.ExitAfter {
			return map[string]any{}, nil // keep running (live snapshot)
		}
		f.set(vmm.StateStopped)
		return map[string]any{}, func() { time.Sleep(50 * time.Millisecond); f.exit(vmm.ExitSaved, "saved", "") }
	default:
		return fmt.Errorf("unknown method %q", r.Method), nil
	}
}
