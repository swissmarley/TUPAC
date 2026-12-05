package engine

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/swissmarley/tupac/internal/config"
	"github.com/swissmarley/tupac/internal/image"
	"github.com/swissmarley/tupac/internal/sandbox"
)

// Warm pools (compute.linux.warm_pool) keep Linux sandboxes booted once and then put to
// sleep, per (image, cpu, memory) class. A create that matches a class takes one over and
// wakes it from its saved memory instead of booting a new VM. Sleeping members hold no CPU
// or memory: they cost only their disk clone and saved state.

// poolState is the engine's bookkeeping for warm pools.
type poolState struct {
	fill  sync.Mutex           // one fill at a time
	retry map[string]time.Time // class -> no new member before this time (after a failure)
}

// poolClass is one configured warm-pool class.
type poolClass struct {
	Key  string
	Spec config.PoolSpec
}

func poolKey(p config.PoolSpec) string {
	return fmt.Sprintf("%s|%d|%d", image.NormalizeRef(p.Image), p.CPU, uint64(p.Memory)>>20)
}

// poolClasses returns the configured classes; entries for the same class add up.
func (e *Engine) poolClasses() []poolClass {
	var out []poolClass
	at := map[string]int{}
	for _, p := range e.Cfg.Compute.Linux.WarmPool {
		if p.Size <= 0 {
			continue
		}
		k := poolKey(p)
		if i, ok := at[k]; ok {
			out[i].Spec.Size += p.Size
			continue
		}
		at[k] = len(out)
		out = append(out, poolClass{Key: k, Spec: p})
	}
	return out
}

// poolSpec is the sandbox spec of a member of class p.
func poolSpec(p config.PoolSpec) sandbox.Spec {
	return sandbox.Spec{Image: p.Image, OS: sandbox.Linux,
		Resources: sandbox.Resources{CPU: p.CPU, MemoryMiB: uint64(p.Memory) >> 20}}
}

// claimPooled takes over a sleeping warm-pool member that matches spec and img, under the
// request's spec, and admits it. It returns nil when no member fits, or when admission
// fails (the caller's cold path then reports or queues the same capacity problem).
func (e *Engine) claimPooled(ctx context.Context, spec sandbox.Spec, img image.Image) (*sandbox.Sandbox, error) {
	if spec.OS != sandbox.Linux || len(spec.Mounts) > 0 || spec.Rosetta || len(spec.Toolchains) > 0 {
		return nil, nil // these change the VM's devices, which a saved state cannot
	}
	var claimed *sandbox.Sandbox
	err := e.locked(func() error {
		if err := e.checkNameFree(spec.Name, ""); err != nil {
			return err
		}
		all, err := e.Store.ListSandboxes(false)
		if err != nil {
			return err
		}
		for _, m := range all {
			if m.Pool == "" || m.State != sandbox.Sleeping || m.ImageDigest != img.Digest || e.isBooting(m.ID) ||
				m.Spec.Resources != spec.Resources || !e.sameNIC(m.Spec.Network.Profile, spec.Network.Profile) {
				continue
			}
			now := e.Now().UTC()
			sb := *m
			sb.Spec, sb.Pool = spec, ""
			sb.CreatedAt, sb.UpdatedAt, sb.LastActivity = now, now, now
			sb.ExpiresAt, sb.Restarts = time.Time{}, sandbox.RestartState{}
			if spec.Lifecycle.TTL > 0 {
				sb.ExpiresAt = now.Add(spec.Lifecycle.TTL)
			}
			if e.admit(ctx, &sb) != nil {
				return nil
			}
			if err := sb.Transition(sandbox.Starting, "", now); err != nil {
				return err
			}
			sb.DesiredState = sandbox.Running
			claimed = &sb
			return e.save(&sb)
		}
		return nil
	})
	if claimed != nil {
		e.Log.Info("warm pool: sandbox claimed", "sandbox", claimed.ID, "image", spec.Image)
		e.emit("pool.claimed", claimed.ID, map[string]any{"id": claimed.ID, "image": spec.Image})
	}
	return claimed, err
}

// sameNIC reports whether sandboxes with network profiles a and b get the same virtual
// NIC. With the netstack (the default) they all do, and the profile is only policy.
func (e *Engine) sameNIC(a, b sandbox.NetworkProfile) bool {
	return e.Cfg.Network.Mode != "nat" || a == b
}

// FillPools keeps the warm pools at their configured sizes: it removes members that no
// class wants any more (or that were made from an older image, or failed), and adds members,
// one at a time, to the classes that are short. It adds nothing while the kill switch is
// engaged or sandboxes wait in the queue, and backs off from a class whose last member
// failed.
func (e *Engine) FillPools(ctx context.Context) {
	if !e.pools.fill.TryLock() {
		return
	}
	defer e.pools.fill.Unlock()
	classes := e.poolClasses()
	want := map[string]poolClass{}
	digest := map[string]string{}
	for _, c := range classes {
		want[c.Key] = c
		if img, err := e.Images.Get(c.Spec.Image); err == nil {
			digest[c.Key] = img.Digest
		}
	}
	all, err := e.Store.ListSandboxes(false)
	if err != nil {
		return
	}
	have := map[string]int{}
	for _, sb := range all {
		if sb.Pool == "" {
			continue
		}
		if e.isBooting(sb.ID) {
			have[sb.Pool]++ // being created
			continue
		}
		c, ok := want[sb.Pool]
		switch {
		case sb.State == sandbox.Destroying:
			// Being removed (recovery finishes an interrupted removal).
		case !ok, digest[sb.Pool] != "" && sb.ImageDigest != digest[sb.Pool],
			sb.State == sandbox.Error, sb.State == sandbox.Stopped,
			(sb.State == sandbox.Sleeping || sb.State == sandbox.Running) && have[sb.Pool] >= c.Spec.Size:
			e.Log.Info("warm pool: removing member", "sandbox", sb.ID, "state", sb.State, "class", sb.Pool)
			if _, err := e.Destroy(ctx, sb.ID); err != nil {
				e.Log.Warn("warm pool: remove member", "sandbox", sb.ID, "err", err)
			}
		case sb.State == sandbox.Running:
			// A member that booted but was not put to sleep (tupacd stopped meanwhile).
			if _, err := e.Sleep(ctx, sb.ID); err != nil {
				e.Log.Warn("warm pool: sleep member", "sandbox", sb.ID, "err", err)
			}
			have[sb.Pool]++
		default:
			have[sb.Pool]++ // ready, or settling (recovery reaps a member whose VM is gone)
		}
	}
	for _, c := range classes {
		for have[c.Key] < c.Spec.Size && !e.Now().Before(e.pools.retry[c.Key]) {
			// Users come first: nothing is added while the kill switch is engaged or
			// sandboxes wait for capacity.
			if ctx.Err() != nil || e.Frozen() || e.queueLen(sandbox.Linux)+e.queueLen(sandbox.MacOS) > 0 {
				return
			}
			if err := e.addPoolMember(ctx, c); err != nil {
				wait := time.Minute
				if !isCapacity(err) {
					wait = 5 * time.Minute
				}
				if e.pools.retry == nil {
					e.pools.retry = map[string]time.Time{}
				}
				e.pools.retry[c.Key] = e.Now().Add(wait)
				e.Log.Warn("warm pool: could not add a member", "image", c.Spec.Image, "err", err, "retryIn", wait)
				break
			}
			have[c.Key]++
		}
	}
}

// addPoolMember creates one member of class c: it pulls the image if needed, boots a
// sandbox and puts it to sleep.
func (e *Engine) addPoolMember(ctx context.Context, c poolClass) error {
	if _, err := e.Images.Get(c.Spec.Image); errors.Is(err, image.ErrNotFound) {
		e.Log.Info("warm pool: pulling image", "image", c.Spec.Image)
		if _, err := e.Images.Pull(ctx, c.Spec.Image, image.PullOptions{}); err != nil {
			return fmt.Errorf("pull %s: %w", c.Spec.Image, err)
		}
	}
	sb, img, _, err := e.admitNew(ctx, poolSpec(c.Spec), c.Key)
	if err != nil {
		return err
	}
	if err := e.boot(ctx, sb, img, false); err != nil {
		return err // the member is left in error; the next fill removes it
	}
	if _, err := e.Sleep(ctx, sb.ID); err != nil {
		return fmt.Errorf("sleep %s: %w", sb.ID, err)
	}
	e.Log.Info("warm pool: member ready", "sandbox", sb.ID, "image", c.Spec.Image)
	return nil
}

// PoolStatus reports one warm-pool class.
type PoolStatus struct {
	Image     string `json:"image"`
	CPU       int    `json:"cpu"`
	MemoryMiB uint64 `json:"memoryMiB"`
	Size      int    `json:"size"`
	Ready     int    `json:"ready"` // sleeping members, ready to be claimed
}

// Pools reports the configured warm pools.
func (e *Engine) Pools() []PoolStatus {
	all, _ := e.Store.ListSandboxes(false)
	ready := map[string]int{}
	for _, sb := range all {
		if sb.Pool != "" && sb.State == sandbox.Sleeping {
			ready[sb.Pool]++
		}
	}
	var out []PoolStatus
	for _, c := range e.poolClasses() {
		out = append(out, PoolStatus{Image: c.Spec.Image, CPU: c.Spec.CPU, MemoryMiB: uint64(c.Spec.Memory) >> 20,
			Size: c.Spec.Size, Ready: ready[c.Key]})
	}
	return out
}

// PoolKeeps reports whether a configured warm-pool class uses img.
func (e *Engine) PoolKeeps(img image.Image) bool {
	for _, c := range e.poolClasses() {
		if image.NormalizeRef(c.Spec.Image) == image.NormalizeRef(img.Ref) {
			return true
		}
		if got, err := e.Images.Get(c.Spec.Image); err == nil && got.Digest == img.Digest {
			return true
		}
	}
	return false
}
