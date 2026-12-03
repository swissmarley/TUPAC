package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/swissmarley/tupac/internal/driver"
	"github.com/swissmarley/tupac/internal/sandbox"
)

// Mutate applies fn to a sandbox record under the store lock and saves it.
func (e *Engine) Mutate(idOrName string, fn func(*sandbox.Sandbox) error) (*sandbox.Sandbox, error) {
	sb, err := e.Get(idOrName)
	if err != nil {
		return nil, err
	}
	err = e.locked(func() error {
		cur, err := e.Store.GetSandbox(sb.ID)
		if err != nil {
			return err
		}
		*sb = *cur
		if err := fn(sb); err != nil {
			return err
		}
		sb.UpdatedAt = e.Now().UTC()
		sb.Generation++
		return e.save(sb)
	})
	return sb, err
}

// KV is optional persistence for small daemon settings (implemented by SQLiteStore).
type KV interface {
	GetKV(key string) (string, time.Time, bool)
	SetKV(key, value string) error
}

// KillSwitchState is the persisted kill switch status.
type KillSwitchState struct {
	Mode      string    `json:"mode"`
	EngagedAt time.Time `json:"engagedAt"`
	Affected  []string  `json:"affected"`
}

const kvKillSwitch = "kill_switch"

var ksMu sync.Mutex

// KillSwitch returns the current kill switch status (nil when not engaged).
func (e *Engine) KillSwitch() *KillSwitchState {
	kv, ok := e.Store.(KV)
	if !ok {
		if e.Frozen() {
			return &KillSwitchState{Mode: "freeze"}
		}
		return nil
	}
	v, _, found := kv.GetKV(kvKillSwitch)
	if !found {
		return nil
	}
	var st KillSwitchState
	if json.Unmarshal([]byte(v), &st) != nil {
		return nil
	}
	return &st
}

// RestoreKillSwitch re-applies a persisted kill switch after a daemon restart.
func (e *Engine) RestoreKillSwitch() {
	if st := e.KillSwitch(); st != nil {
		e.Freeze(true)
		if e.Network != nil {
			e.Network.CutEgress(true)
		}
		e.Log.Warn("kill switch is engaged", "mode", st.Mode, "since", st.EngagedAt)
	}
}

// EngageKillSwitch cuts all guest egress and stops admissions immediately, then acts on every
// VM-holding sandbox: "freeze" pauses vCPUs (instant, resumable), "stop" shuts guests down
// gracefully, "kill" force-stops them.
func (e *Engine) EngageKillSwitch(ctx context.Context, mode string) (*KillSwitchState, error) {
	switch mode {
	case "freeze", "stop", "kill":
	default:
		return nil, sandbox.ErrInvalid(fmt.Errorf("mode must be freeze, stop or kill, got %q", mode))
	}
	ksMu.Lock()
	defer ksMu.Unlock()
	e.Freeze(true)
	if e.Network != nil {
		e.Network.CutEgress(true) // first and instant: no guest reaches the network any more
	}
	all, err := e.Store.ListSandboxes(false)
	if err != nil {
		return nil, err
	}
	st := &KillSwitchState{Mode: mode, EngagedAt: e.Now().UTC()}
	if prev := e.KillSwitch(); prev != nil {
		st.Affected = prev.Affected
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, sb := range all {
		if sb.State != sandbox.Running && sb.State != sandbox.Starting {
			continue
		}
		wg.Add(1)
		go func(sb *sandbox.Sandbox) {
			defer wg.Done()
			var err error
			switch mode {
			case "freeze":
				if s, ok := e.Drivers[sb.Spec.OS].(driver.Snapshotter); ok {
					err = s.Pause(ctx, sb)
				}
			case "stop":
				_, err = e.Stop(ctx, sb.ID, false)
			case "kill":
				_, err = e.Stop(ctx, sb.ID, true)
			}
			if err != nil {
				e.Log.Error("kill switch", "mode", mode, "sandbox", sb.ID, "err", err)
				return
			}
			mu.Lock()
			st.Affected = append(st.Affected, sb.ID)
			mu.Unlock()
		}(sb)
	}
	wg.Wait()
	if kv, ok := e.Store.(KV); ok {
		b, _ := json.Marshal(st)
		if err := kv.SetKV(kvKillSwitch, string(b)); err != nil {
			return st, err
		}
	}
	e.emit("killswitch.engaged", "", st)
	e.Log.Warn("kill switch engaged", "mode", mode, "affected", len(st.Affected))
	return st, nil
}

// ReleaseKillSwitch re-arms admissions and resumes VMs paused by a "freeze".
func (e *Engine) ReleaseKillSwitch(ctx context.Context) error {
	ksMu.Lock()
	defer ksMu.Unlock()
	st := e.KillSwitch()
	if st != nil && st.Mode == "freeze" {
		for _, id := range st.Affected {
			sb, err := e.Get(id)
			if err != nil || sb.State != sandbox.Running {
				continue
			}
			if s, ok := e.Drivers[sb.Spec.OS].(driver.Snapshotter); ok {
				if err := s.Resume(ctx, sb); err != nil {
					e.Log.Error("kill switch release: resume", "sandbox", id, "err", err)
				}
			}
		}
	}
	if kv, ok := e.Store.(KV); ok {
		if err := kv.SetKV(kvKillSwitch, ""); err != nil {
			return err
		}
	}
	e.Freeze(false)
	if e.Network != nil {
		e.Network.CutEgress(false)
	}
	e.emit("killswitch.released", "", nil)
	e.DispatchQueue(ctx)
	return nil
}
