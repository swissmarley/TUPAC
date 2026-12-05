// Package engine is the single-node worker core: it admits sandboxes (resources + macOS
// slots), drives them through the lifecycle state machine with a compute driver, executes
// commands through the guest agent and reconciles state after crashes. tupacd's API server
// sits in front of it; state lives in the SQLite store.
package engine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/swissmarley/tupac/internal/agentclient"
	"github.com/swissmarley/tupac/internal/config"
	"github.com/swissmarley/tupac/internal/driver"
	"github.com/swissmarley/tupac/internal/driver/vz"
	"github.com/swissmarley/tupac/internal/ids"
	"github.com/swissmarley/tupac/internal/image"
	"github.com/swissmarley/tupac/internal/platform"
	"github.com/swissmarley/tupac/internal/sandbox"
	"github.com/swissmarley/tupac/internal/scheduler"
	"github.com/swissmarley/tupac/internal/state"
	"github.com/swissmarley/tupac/internal/storage"
)

// NodeID is the identifier of the local node in single-node mode.
const NodeID = "node-local"

// Engine coordinates sandboxes on this host.
type Engine struct {
	Cfg       config.Config
	Log       *slog.Logger
	Store     state.Store
	Storage   *storage.Manager
	Images    *image.Store
	Drivers   map[sandbox.OS]driver.Driver
	Slots     *scheduler.SlotPool
	Admission scheduler.Admission
	// Host returns current host capacity (overridable in tests).
	Host func() (scheduler.HostCapacity, error)
	Now  func() time.Time
	// Events receives sandbox state transitions and other notable events (may be nil).
	Events Emitter
	// Snapshots persists snapshot records (nil: snapshots unsupported, e.g. FileStore).
	Snapshots SnapshotStore
	// Network attaches sandboxes to the netstack (nil in "nat" mode).
	Network Network

	frozen atomic.Bool
	// booting holds the IDs of sandboxes whose boot runs in this process: that boot owns
	// their outcome, so recovery leaves them alone (a failing boot stops its VM before it
	// records why, which recovery would otherwise report as vmm_lost).
	booting sync.Map
	pools   poolState
	imageGC sync.Mutex // one image cache run at a time
	bgCtx   context.Context
	bgStop  context.CancelFunc
	bgWG    sync.WaitGroup
}

// Emitter publishes events (implemented by the events bus).
type Emitter interface {
	Emit(typ, subject string, payload any)
}

// SnapshotStore persists snapshot metadata.
type SnapshotStore interface {
	SaveSnapshot(*sandbox.Snapshot) error
	GetSnapshot(id string) (*sandbox.Snapshot, error)
	ListSnapshots(sandboxID string) ([]*sandbox.Snapshot, error)
	DeleteSnapshot(id string) error
}

// Go runs fn in the background, tracked so Shutdown can wait for it. fn receives a context
// that is cancelled only when the engine shuts down (not when an HTTP request ends).
func (e *Engine) Go(fn func(ctx context.Context)) {
	e.bgWG.Add(1)
	go func() {
		defer e.bgWG.Done()
		fn(e.bgCtx)
	}()
}

// Shutdown waits up to timeout for background operations, then cancels them. Running VMs
// are not touched: they keep running and are re-adopted on the next start.
func (e *Engine) Shutdown(timeout time.Duration) {
	done := make(chan struct{})
	go func() { e.bgWG.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(timeout):
		e.bgStop()
		<-done
	}
}

// Freeze stops (true) or resumes (false) admitting new work (kill switch).
func (e *Engine) Freeze(on bool) { e.frozen.Store(on) }

// Frozen reports whether admissions are frozen.
func (e *Engine) Frozen() bool { return e.frozen.Load() }

func (e *Engine) emit(typ, subject string, payload any) {
	if e.Events != nil {
		e.Events.Emit(typ, subject, payload)
	}
}

// Open wires an engine from configuration.
func Open(cfg config.Config, log *slog.Logger) (*Engine, error) {
	sm := storage.NewManager(cfg.Storage.Root)
	sm.AllowCopyFallback = cfg.Storage.AllowCopyFallback
	if err := sm.Layout.Ensure(); err != nil {
		return nil, err
	}
	st, err := state.Open(sm.Layout.State())
	if err != nil {
		return nil, err
	}
	return OpenWithStore(cfg, log, st)
}

// OpenWithStore wires an engine over an explicit state store (the daemon uses SQLite).
func OpenWithStore(cfg config.Config, log *slog.Logger, st state.Store) (*Engine, error) {
	sm := storage.NewManager(cfg.Storage.Root)
	sm.AllowCopyFallback = cfg.Storage.AllowCopyFallback
	if err := sm.Layout.Ensure(); err != nil {
		return nil, err
	}
	imgs := image.NewStore(sm.Layout, log)
	if fs, err := platform.StatFS(cfg.Storage.Root); err == nil {
		imgs.DropArchives = !cfg.KeepBlobs(fs.Total)
	}
	e := &Engine{
		Cfg: cfg, Log: log, Store: st, Storage: sm, Images: imgs,
		Admission: scheduler.NewAdmission(cfg),
		Now:       time.Now,
	}
	e.Drivers = map[sandbox.OS]driver.Driver{
		sandbox.Linux: vz.New(cfg, sandbox.Linux, sm, imgs, log),
		sandbox.MacOS: vz.New(cfg, sandbox.MacOS, sm, imgs, log),
	}
	e.Slots = &scheduler.SlotPool{
		Store: st.LeaseStore(), NodeID: NodeID, Total: cfg.Compute.MacOS.MaxSlots,
		Foreign:  func() int { return st.Foreign(e.Now()) },
		QueueLen: func() int { return e.queueLen(sandbox.MacOS) },
		Now:      func() time.Time { return e.Now() },
	}
	e.Host = e.hostCapacity
	e.bgCtx, e.bgStop = context.WithCancel(context.Background())
	if ss, ok := st.(SnapshotStore); ok {
		e.Snapshots = ss
	}
	return e, nil
}

func (e *Engine) hostCapacity() (scheduler.HostCapacity, error) {
	h, err := platform.Host()
	if err != nil && h.MemoryBytes == 0 {
		return scheduler.HostCapacity{}, err
	}
	fs, err := platform.StatFS(e.Cfg.Storage.Root)
	if err != nil {
		return scheduler.HostCapacity{}, err
	}
	p, _ := platform.MemoryPressure()
	return scheduler.HostCapacity{CPUs: h.CPUs, MemoryBytes: h.MemoryBytes, DiskAvail: fs.Avail, Pressure: p}, nil
}

func (e *Engine) driverFor(sb *sandbox.Sandbox) (driver.Driver, error) {
	d, ok := e.Drivers[sb.Spec.OS]
	if !ok {
		return nil, fmt.Errorf("engine: no driver for %s", sb.Spec.OS)
	}
	return d, nil
}

// holdsResources reports whether a sandbox in state s counts against host CPU/memory.
func holdsResources(s sandbox.State) bool { return s.HoldsMacOSSlot() }

func (e *Engine) usage(except string) (scheduler.Usage, error) {
	all, err := e.Store.ListSandboxes(false)
	if err != nil {
		return scheduler.Usage{}, err
	}
	var u scheduler.Usage
	for _, sb := range all {
		if sb.ID != except && holdsResources(sb.State) {
			u.Add(sb.Spec.Resources)
		}
	}
	return u, nil
}

func (e *Engine) queueLen(os sandbox.OS) int {
	all, err := e.Store.ListSandboxes(false)
	if err != nil {
		return 0
	}
	n := 0
	for _, sb := range all {
		if sb.State == sandbox.Queued && sb.Spec.OS == os {
			n++
		}
	}
	return n
}

// ApplyDefaults fills unset spec fields from configuration and the image.
func (e *Engine) ApplyDefaults(spec *sandbox.Spec, img image.Image) {
	if spec.OS == "" {
		spec.OS = sandbox.OS(img.OS)
	}
	r := &spec.Resources
	switch spec.OS {
	case sandbox.MacOS:
		c := e.Cfg.Compute.MacOS
		if r.CPU == 0 {
			r.CPU = c.DefaultCPU
		}
		if r.MemoryMiB == 0 {
			r.MemoryMiB = uint64(c.DefaultMemory) >> 20
		}
		if r.DiskGiB == 0 {
			r.DiskGiB = uint64(c.DefaultDisk) >> 30
		}
		if img.MacOS != nil {
			if r.CPU < img.MacOS.CPUMin {
				r.CPU = img.MacOS.CPUMin
			}
			if min := img.MacOS.MemoryMin >> 20; r.MemoryMiB < min {
				r.MemoryMiB = min
			}
			if base := uint64(img.MacOS.DiskBytes+(1<<30)-1) >> 30; r.DiskGiB < base {
				r.DiskGiB = base
			}
		}
	default:
		c := e.Cfg.Compute.Linux
		if r.CPU == 0 {
			r.CPU = c.DefaultCPU
		}
		if r.MemoryMiB == 0 {
			r.MemoryMiB = uint64(c.DefaultMemory) >> 20
		}
		if r.DiskGiB == 0 {
			r.DiskGiB = uint64(c.DefaultDisk) >> 30
		}
	}
	if spec.Network.Profile == "" {
		spec.Network.Profile = sandbox.NetworkProfile(e.Cfg.Network.DefaultProfile)
	}
	if spec.Scheduling.OnCapacity == "" {
		spec.Scheduling.OnCapacity = "reject"
	}
	if spec.Scheduling.QueueTimeout == 0 {
		spec.Scheduling.QueueTimeout = 10 * time.Minute
	}
	if spec.Lifecycle.RestartPolicy == "" {
		spec.Lifecycle.RestartPolicy = "never"
	}
}

func (e *Engine) checkMounts(spec *sandbox.Spec) error {
	var roots []string
	for _, m := range spec.Mounts {
		if m.HostPath == "" {
			continue
		}
		p, err := filepath.EvalSymlinks(m.HostPath)
		if err != nil {
			return fmt.Errorf("mount %s: %w", m.HostPath, err)
		}
		if roots == nil {
			roots = realRoots(e.Cfg.Storage.AllowedMountRoots)
		}
		ok := false
		for _, root := range roots {
			if rel, err := filepath.Rel(root, p); err == nil && rel != ".." && !startsWithDotDot(rel) {
				ok = true
			}
		}
		if !ok {
			return fmt.Errorf("mount %s: host path is outside storage.allowed_mount_roots", m.HostPath)
		}
	}
	return nil
}

func startsWithDotDot(rel string) bool { return len(rel) >= 3 && rel[:3] == "../" }

// realRoots resolves the allowed mount roots the way host paths are resolved, so that the two
// compare as real paths: on macOS /tmp and /var are symlinks into /private. A root that does
// not exist (yet) is kept as written.
func realRoots(roots []string) []string {
	out := make([]string, 0, len(roots))
	for _, r := range roots {
		if real, err := filepath.EvalSymlinks(r); err == nil {
			r = real
		}
		out = append(out, filepath.Clean(r))
	}
	return out
}

// admit checks resources and acquires a macOS slot. Callers hold the store lock.
func (e *Engine) admit(ctx context.Context, sb *sandbox.Sandbox) error {
	if e.Frozen() {
		return &sandbox.Problem{Type: ProblemFrozen, Title: "Admissions frozen", Status: 503,
			Detail: "the kill switch is engaged; re-arm it to start sandboxes again", RetryAfter: time.Minute}
	}
	host, err := e.Host()
	if err != nil {
		return err
	}
	used, err := e.usage(sb.ID)
	if err != nil {
		return err
	}
	if err := e.Admission.Check(host, used, sb.Spec.Resources, 1<<30); err != nil {
		return err
	}
	if sb.Spec.OS == sandbox.MacOS {
		l, err := e.Slots.Acquire(ctx, sb.ID)
		if err != nil {
			return err
		}
		sb.LeaseID = l.ID
	}
	return nil
}

// ProblemFrozen is returned while the kill switch is engaged.
const ProblemFrozen = "capacity/admissions-frozen"

// save persists a record and emits "sandbox.<state>" when the state changed.
func (e *Engine) save(sb *sandbox.Sandbox) error {
	var prev sandbox.State
	if e.Events != nil {
		if old, err := e.Store.GetSandbox(sb.ID); err == nil {
			prev = old.State
		}
	}
	if err := e.Store.SaveSandbox(sb); err != nil {
		return err
	}
	if e.Events != nil && prev != sb.State && sb.Pool == "" {
		e.Events.Emit("sandbox."+string(sb.State), sb.ID, map[string]any{
			"id": sb.ID, "name": sb.Spec.Name, "os": sb.Spec.OS, "state": sb.State, "reason": sb.StateReason, "previous": prev,
		})
	}
	return nil
}

// locked runs fn under the store lock.
func (e *Engine) locked(fn func() error) error {
	unlock, err := e.Store.Lock()
	if err != nil {
		return err
	}
	defer unlock()
	return fn()
}

// Create admits and boots a new sandbox synchronously. If capacity is exhausted and the
// spec asks for queueing, the sandbox is persisted in state "queued" and returned.
func (e *Engine) Create(ctx context.Context, spec sandbox.Spec) (*sandbox.Sandbox, error) {
	sb, img, resume, err := e.admitNew(ctx, spec, "")
	if err != nil || sb.State == sandbox.Queued {
		return sb, err
	}
	return sb, e.boot(ctx, sb, img, resume)
}

// CreateAsync validates and admits synchronously (so capacity errors are returned to the
// caller) and boots in the background. done receives the boot result.
func (e *Engine) CreateAsync(ctx context.Context, spec sandbox.Spec) (*sandbox.Sandbox, <-chan error, error) {
	sb, img, resume, err := e.admitNew(ctx, spec, "")
	done := make(chan error, 1)
	if err != nil {
		return sb, nil, err
	}
	if sb.State == sandbox.Queued {
		done <- nil
		return sb, done, nil
	}
	cp := *sb
	e.Go(func(bg context.Context) { done <- e.boot(bg, &cp, img, resume) })
	return sb, done, nil
}

// admitNew validates spec and admits a new sandbox. It takes over a matching warm-pool
// sandbox when there is one (resume: the boot restores its saved memory). pool, when set,
// creates a member of that warm pool instead.
func (e *Engine) admitNew(ctx context.Context, spec sandbox.Spec, pool string) (*sandbox.Sandbox, image.Image, bool, error) {
	var snap *sandbox.Snapshot
	if spec.Source != nil && spec.Source.Snapshot != "" {
		if e.Snapshots == nil {
			return nil, image.Image{}, false, sandbox.ErrInvalid(errors.New("snapshots are not supported by this state store"))
		}
		var err error
		if snap, err = e.Snapshots.GetSnapshot(spec.Source.Snapshot); err != nil {
			return nil, image.Image{}, false, sandbox.ErrNotFound("snapshot", spec.Source.Snapshot)
		}
		spec.Image, spec.OS = snap.Image, snap.OS
		r := &spec.Resources
		if r.CPU == 0 {
			r.CPU = snap.Resources.CPU
		}
		if r.MemoryMiB == 0 {
			r.MemoryMiB = snap.Resources.MemoryMiB
		}
		if r.DiskGiB < snap.Resources.DiskGiB {
			r.DiskGiB = snap.Resources.DiskGiB
		}
	}
	img, err := e.Images.Get(spec.Image)
	if err != nil {
		return nil, img, false, sandbox.ErrNotFound("image", spec.Image)
	}
	_ = e.Images.Touch(img.Digest, e.Now()) // the image cache policy keeps recently used images
	e.ApplyDefaults(&spec, img)
	spec.Image = img.Ref
	if err := spec.Validate(); err != nil {
		return nil, img, false, sandbox.ErrInvalid(err)
	}
	if string(spec.OS) != img.OS {
		return nil, img, false, sandbox.ErrInvalid(fmt.Errorf("image %s is a %s image, spec asks for %s", img.Ref, img.OS, spec.OS))
	}
	if err := e.checkMounts(&spec); err != nil {
		return nil, img, false, sandbox.ErrInvalid(err)
	}
	d, err := e.driverFor(&sandbox.Sandbox{Spec: spec})
	if err != nil {
		return nil, img, false, err
	}
	if nc, ok := d.(driver.NetworkChecker); ok {
		if err := nc.CheckNetwork(spec.Network.Profile); err != nil {
			return nil, img, false, sandbox.ErrInvalid(err)
		}
	}
	if _, err := PolicyFor(spec.Network); err != nil {
		return nil, img, false, sandbox.ErrInvalid(err)
	}
	if e.Cfg.Network.Mode == "nat" && (len(spec.Network.Egress.Allow)+len(spec.Network.Egress.Deny) > 0) {
		return nil, img, false, sandbox.ErrInvalid(errors.New("egress rules need network.mode = \"netstack\""))
	}
	if c := d.Capabilities(ctx); !c.Available {
		return nil, img, false, &sandbox.Problem{Type: sandbox.ProblemNoCapableNode, Title: "Driver unavailable", Status: 422, Detail: c.Name + ": " + c.Reason}
	}
	if pool == "" && snap == nil {
		if sb, err := e.claimPooled(ctx, spec, img); err != nil || sb != nil {
			if sb != nil {
				e.createSpecPreviews(sb)
			}
			return sb, img, sb != nil, err
		}
	}
	now := e.Now().UTC()
	sb := &sandbox.Sandbox{
		ID: ids.New(ids.Sandbox), Spec: spec, DesiredState: sandbox.Running, ImageDigest: img.Digest, Pool: pool,
		Generation: 1, NodeID: NodeID, CreatedAt: now, UpdatedAt: now, LastActivity: now,
	}
	if spec.Lifecycle.TTL > 0 {
		sb.ExpiresAt = now.Add(spec.Lifecycle.TTL)
	}
	err = e.locked(func() error {
		if err := e.checkNameFree(spec.Name, ""); err != nil {
			return err
		}
		if aerr := e.admit(ctx, sb); aerr != nil {
			if _, isProblem := sandbox.AsProblem(aerr); isProblem && spec.Scheduling.OnCapacity == "queue" && isCapacity(aerr) {
				sb.State = sandbox.Queued
				sb.StateReason = aerr.Error()
				return e.save(sb)
			}
			return aerr
		}
		sb.State = sandbox.Provisioning
		return e.save(sb)
	})
	if err != nil {
		return nil, img, false, err
	}
	if snap != nil && sb.State != sandbox.Queued {
		if err := e.cloneFromSnapshot(sb, snap); err != nil {
			_ = e.locked(func() error {
				_ = sb.Transition(sandbox.Error, "clone_failed: "+err.Error(), e.Now().UTC())
				e.releaseSlot(ctx, sb)
				return e.save(sb)
			})
			return sb, img, false, err
		}
	}
	if sb.State == sandbox.Queued {
		e.Log.Info("sandbox queued", "sandbox", sb.ID, "reason", sb.StateReason)
	}
	e.createSpecPreviews(sb)
	return sb, img, false, nil
}

// checkNameFree fails if a sandbox other than except already uses name. Callers hold the
// store lock.
func (e *Engine) checkNameFree(name, except string) error {
	if name == "" {
		return nil
	}
	all, err := e.Store.ListSandboxes(false)
	if err != nil {
		return err
	}
	for _, o := range all {
		if o.Spec.Name == name && o.ID != except && o.State != sandbox.Destroyed {
			return &sandbox.Problem{Type: sandbox.ProblemNameTaken, Title: "Name in use", Status: 409,
				Detail: fmt.Sprintf("sandbox %s is already named %q", o.ID, name)}
		}
	}
	return nil
}

func (e *Engine) isBooting(id string) bool {
	_, ok := e.booting.Load(id)
	return ok
}

func isCapacity(err error) bool {
	p, ok := sandbox.AsProblem(err)
	return ok && (p.Type == sandbox.ProblemMacOSSlots || p.Type == sandbox.ProblemMemory || p.Type == sandbox.ProblemCPU)
}

// boot prepares (if needed) and starts an admitted sandbox: provisioning -> starting -> running.
func (e *Engine) boot(ctx context.Context, sb *sandbox.Sandbox, img image.Image, resume bool) error {
	d, err := e.driverFor(sb)
	if err != nil {
		return err
	}
	e.booting.Store(sb.ID, true)
	defer e.booting.Delete(sb.ID)
	fail := func(reason string, cause error) error {
		_ = e.locked(func() error {
			cur, gerr := e.Store.GetSandbox(sb.ID)
			if gerr == nil {
				*sb = *cur
			}
			if sb.State != sandbox.Error {
				_ = sb.Transition(sandbox.Error, reason+": "+cause.Error(), e.Now().UTC())
			}
			e.releaseSlot(ctx, sb)
			return e.save(sb)
		})
		return cause
	}
	if sb.State == sandbox.Provisioning {
		if err := d.Prepare(ctx, sb, img); err != nil {
			return fail("prepare_failed", err)
		}
	}
	if sb.State != sandbox.Starting {
		if err := e.locked(func() error {
			if err := sb.Transition(sandbox.Starting, "", e.Now().UTC()); err != nil {
				return err
			}
			return e.save(sb)
		}); err != nil {
			return err
		}
	}
	t0 := e.Now()
	if err := e.attachNet(sb); err != nil {
		return fail("network_failed", err)
	}
	if err := d.Start(ctx, sb, img, driver.StartOptions{Resume: resume}); err != nil {
		e.detachNet(sb.ID)
		if errors.Is(err, driver.ErrVMLimit) {
			e.noteForeignVMs(ctx)
			p := &sandbox.Problem{Type: sandbox.ProblemForeignMacOSVM, Title: "macOS VM limit reached", Status: 429,
				Detail: "Virtualization.framework refused to start another macOS VM; another tool (Tart, UTM, ...) is probably running macOS VMs", RetryAfter: time.Minute}
			return fail("foreign_macos_vm", p)
		}
		return fail("start_failed", err)
	}
	if sb.Spec.OS == sandbox.MacOS {
		_ = e.Store.SetForeign(0, e.Now()) // a successful start clears stale foreign estimates
	}
	return e.locked(func() error {
		guestIP := sb.GuestIP
		if cur, err := e.Store.GetSandbox(sb.ID); err == nil {
			*sb = *cur
		}
		sb.GuestIP = guestIP
		if err := sb.Transition(sandbox.Running, "", e.Now().UTC()); err != nil {
			return err
		}
		sb.ObservedGen = sb.Generation
		sb.LastActivity = e.Now().UTC()
		sb.StartedAt = sb.LastActivity
		sb.Restarts.LastError = ""
		e.Log.Info("sandbox running", "sandbox", sb.ID, "os", sb.Spec.OS, "boot", e.Now().Sub(t0).Round(time.Millisecond), "ip", sb.GuestIP)
		return e.save(sb)
	})
}

// noteForeignVMs infers how many macOS VMs other tools run after a VZ limit refusal: the
// platform said "full" while TUPAC itself runs fewer than the maximum.
func (e *Engine) noteForeignVMs(_ context.Context) {
	ours := 0
	if live, err := vz.LiveRecords(e.Cfg.Server.RuntimeDir); err == nil {
		for _, r := range live {
			if r.OS == string(sandbox.MacOS) {
				ours++
			}
		}
	}
	foreign := e.Cfg.Compute.MacOS.MaxSlots - ours
	if foreign < 1 {
		foreign = 1
	}
	_ = e.Store.SetForeign(foreign, e.Now())
	e.Log.Warn("foreign macOS VMs detected", "estimated", foreign)
}

func (e *Engine) releaseSlot(ctx context.Context, sb *sandbox.Sandbox) {
	if sb.Spec.OS != sandbox.MacOS {
		return
	}
	if err := e.Slots.Release(ctx, sb.ID); err != nil {
		e.Log.Error("release slot", "sandbox", sb.ID, "err", err)
	}
	sb.LeaseID = ""
}

// Get returns a sandbox by ID or name.
func (e *Engine) Get(idOrName string) (*sandbox.Sandbox, error) {
	sb, err := e.Store.GetSandbox(idOrName)
	if errors.Is(err, state.ErrNotFound) {
		return nil, sandbox.ErrNotFound("sandbox", idOrName)
	}
	return sb, err
}

// List returns sandboxes (optionally including destroyed tombstones), without warm-pool
// members.
func (e *Engine) List(all bool) ([]*sandbox.Sandbox, error) {
	list, err := e.Store.ListSandboxes(all)
	if err != nil {
		return nil, err
	}
	out := list[:0]
	for _, sb := range list {
		if sb.Pool == "" { // warm-pool members are not anyone's sandboxes yet
			out = append(out, sb)
		}
	}
	return out, nil
}

// Start boots a stopped, sleeping, errored or queued sandbox synchronously.
func (e *Engine) Start(ctx context.Context, idOrName string) (*sandbox.Sandbox, error) {
	sb, img, resume, err := e.admitStart(ctx, idOrName)
	if err != nil || sb.State == sandbox.Running {
		return sb, err
	}
	return sb, e.boot(ctx, sb, img, resume)
}

// StartAsync admits synchronously and boots in the background.
func (e *Engine) StartAsync(ctx context.Context, idOrName string) (*sandbox.Sandbox, <-chan error, error) {
	sb, img, resume, err := e.admitStart(ctx, idOrName)
	if err != nil {
		return sb, nil, err
	}
	done := make(chan error, 1)
	if sb.State == sandbox.Running {
		done <- nil
		return sb, done, nil
	}
	cp := *sb
	e.Go(func(bg context.Context) { done <- e.boot(bg, &cp, img, resume) })
	return sb, done, nil
}

func (e *Engine) admitStart(ctx context.Context, idOrName string) (*sandbox.Sandbox, image.Image, bool, error) {
	sb, err := e.Get(idOrName)
	if err != nil {
		return nil, image.Image{}, false, err
	}
	if sb.State == sandbox.Running {
		return sb, image.Image{}, false, nil
	}
	img, err := e.Images.Get(sb.Spec.Image)
	if err != nil {
		return nil, img, false, err
	}
	resume := sb.State == sandbox.Sleeping
	err = e.locked(func() error {
		cur, err := e.Store.GetSandbox(sb.ID)
		if err != nil {
			return err
		}
		*sb = *cur
		switch sb.State {
		case sandbox.Stopped, sandbox.Sleeping, sandbox.Error, sandbox.Queued:
		default:
			return sandbox.ErrState(fmt.Errorf("cannot start a sandbox in state %s", sb.State))
		}
		resume = sb.State == sandbox.Sleeping
		if err := e.admit(ctx, sb); err != nil {
			return err
		}
		if sb.State == sandbox.Queued {
			sb.State = sandbox.Provisioning // queued sandboxes were never prepared
			sb.UpdatedAt = e.Now().UTC()
		} else if err := sb.Transition(sandbox.Starting, "", e.Now().UTC()); err != nil {
			// Enter a resource-holding state under the lock so concurrent admissions see it.
			return sandbox.ErrState(err)
		}
		sb.DesiredState = sandbox.Running
		sb.Restarts.NextAt = time.Time{} // started now, whoever asked
		return e.save(sb)
	})
	return sb, img, resume, err
}

// Stop shuts a sandbox down (keeping its disk) and releases its slot.
func (e *Engine) Stop(ctx context.Context, idOrName string, force bool) (*sandbox.Sandbox, error) {
	sb, err := e.Get(idOrName)
	if err != nil {
		return nil, err
	}
	d, err := e.driverFor(sb)
	if err != nil {
		return nil, err
	}
	if err := e.locked(func() error {
		if cur, err := e.Store.GetSandbox(sb.ID); err == nil {
			*sb = *cur
		}
		switch sb.State {
		case sandbox.Sleeping:
			return nil
		case sandbox.Stopped, sandbox.Error:
			// No VM: settle on stopped, and cancel any pending automatic restart.
			if sb.State == sandbox.Stopped && sb.DesiredState == sandbox.Stopped && sb.Restarts.NextAt.IsZero() {
				return nil
			}
			if sb.State == sandbox.Error {
				_ = sb.Transition(sandbox.Stopped, "", e.Now().UTC())
			}
			sb.DesiredState, sb.Restarts.NextAt = sandbox.Stopped, time.Time{}
			return e.save(sb)
		}
		if err := sb.Transition(sandbox.Stopping, "", e.Now().UTC()); err != nil {
			return sandbox.ErrState(err)
		}
		sb.DesiredState, sb.Restarts.NextAt = sandbox.Stopped, time.Time{}
		return e.save(sb)
	}); err != nil {
		return nil, err
	}
	if sb.State != sandbox.Stopping {
		return sb, nil
	}
	defer e.detachNet(sb.ID)
	if err := d.Stop(ctx, sb, force); err != nil {
		return sb, err
	}
	err = e.locked(func() error {
		_ = sb.Transition(sandbox.Stopped, "", e.Now().UTC())
		e.releaseSlot(ctx, sb)
		return e.save(sb)
	})
	e.DispatchQueue(ctx)
	return sb, err
}

// Sleep saves the VM's memory to disk and exits the VM process, releasing its macOS slot
// and RAM. Start resumes it.
func (e *Engine) Sleep(ctx context.Context, idOrName string) (*sandbox.Sandbox, error) {
	sb, err := e.Get(idOrName)
	if err != nil {
		return nil, err
	}
	if sb.State != sandbox.Running {
		return nil, sandbox.ErrState(fmt.Errorf("cannot sleep a sandbox in state %s", sb.State))
	}
	d, err := e.driverFor(sb)
	if err != nil {
		return nil, err
	}
	if err := d.Suspend(ctx, sb); err != nil {
		return sb, err
	}
	e.detachNet(sb.ID)
	err = e.locked(func() error {
		_ = sb.Transition(sandbox.Sleeping, "", e.Now().UTC())
		sb.DesiredState = sandbox.Sleeping
		e.releaseSlot(ctx, sb)
		return e.save(sb)
	})
	e.DispatchQueue(ctx)
	return sb, err
}

// Destroy tears a sandbox down and moves its disks to the trash. Idempotent.
func (e *Engine) Destroy(ctx context.Context, idOrName string) (*sandbox.Sandbox, error) {
	sb, err := e.Get(idOrName)
	if err != nil {
		return nil, err
	}
	if sb.State == sandbox.Destroyed {
		return sb, nil
	}
	d, err := e.driverFor(sb)
	if err != nil {
		return nil, err
	}
	if err := e.locked(func() error {
		sb.DesiredState = sandbox.Destroyed
		if sb.State != sandbox.Destroying {
			if err := sb.Transition(sandbox.Destroying, "", e.Now().UTC()); err != nil {
				return sandbox.ErrState(err)
			}
		}
		return e.save(sb)
	}); err != nil {
		return nil, err
	}
	e.detachNet(sb.ID)
	if err := d.Destroy(ctx, sb); err != nil {
		return sb, err
	}
	if _, err := e.Storage.MoveToTrash(e.Storage.Layout.Sandbox(sb.ID)); err != nil {
		return sb, err
	}
	e.dropPreviews(sb.ID)
	err = e.locked(func() error {
		_ = sb.Transition(sandbox.Destroyed, "", e.Now().UTC())
		e.releaseSlot(ctx, sb)
		return e.save(sb)
	})
	e.DispatchQueue(ctx)
	return sb, err
}

// Exec runs a command in a running sandbox and buffers its output.
func (e *Engine) Exec(ctx context.Context, idOrName string, req agentclient.ExecRequest, limit int) (*agentclient.ExecResult, error) {
	sb, ac, err := e.agentFor(idOrName)
	if err != nil {
		return nil, err
	}
	defer ac.Close()
	res, err := ac.Run(ctx, req, limit)
	e.touch(sb)
	return res, err
}

// Agent returns a client to a running sandbox's agent (caller closes it).
func (e *Engine) Agent(idOrName string) (*sandbox.Sandbox, *agentclient.Client, error) {
	return e.agentFor(idOrName)
}

func (e *Engine) agentFor(idOrName string) (*sandbox.Sandbox, *agentclient.Client, error) {
	sb, err := e.Get(idOrName)
	if err != nil {
		return nil, nil, err
	}
	if sb.State != sandbox.Running {
		return nil, nil, sandbox.ErrState(fmt.Errorf("sandbox %s is %s, not running", sb.ID, sb.State))
	}
	d, err := e.driverFor(sb)
	if err != nil {
		return nil, nil, err
	}
	ac, err := d.Agent(sb)
	return sb, ac, err
}

func (e *Engine) touch(sb *sandbox.Sandbox) {
	_ = e.locked(func() error {
		cur, err := e.Store.GetSandbox(sb.ID)
		if err != nil {
			return err
		}
		cur.LastActivity = e.Now().UTC()
		return e.save(cur)
	})
}

// DispatchQueue starts queued sandboxes whose capacity is now available and expires those
// whose queue deadline passed. It is safe to call at any time.
func (e *Engine) DispatchQueue(ctx context.Context) {
	all, err := e.Store.ListSandboxes(false)
	if err != nil {
		return
	}
	q := scheduler.NewQueue()
	for _, sb := range all {
		if sb.State == sandbox.Queued {
			q.Push(scheduler.QueueItem{SandboxID: sb.ID, Class: string(sb.Spec.OS), Priority: sb.Spec.Scheduling.Priority,
				EnqueuedAt: sb.CreatedAt, Deadline: sb.UpdatedAt.Add(sb.Spec.Scheduling.QueueTimeout)})
		}
	}
	for _, it := range q.Expire(e.Now()) {
		_ = e.locked(func() error {
			sb, err := e.Store.GetSandbox(it.SandboxID)
			if err != nil || sb.State != sandbox.Queued {
				return err
			}
			_ = sb.Transition(sandbox.Destroyed, sandbox.ProblemQueueTimeout, e.Now().UTC())
			return e.save(sb)
		})
	}
	for _, class := range []string{string(sandbox.MacOS), string(sandbox.Linux)} {
		for {
			head, ok := q.Peek(class)
			if !ok {
				break
			}
			if _, err := e.Start(ctx, head.SandboxID); err != nil {
				if isCapacity(err) {
					break // head of line still blocked; keep FIFO order
				}
				e.Log.Error("dispatch queued sandbox", "sandbox", head.SandboxID, "err", err)
			}
			q.Remove(head.SandboxID)
		}
	}
}

// Capacity summarizes host capacity and slot usage.
type Capacity struct {
	Slots        sandbox.SlotsInfo      `json:"macosSlots"`
	Host         scheduler.HostCapacity `json:"host"`
	Used         scheduler.Usage        `json:"used"`
	MemoryBudget uint64                 `json:"memoryBudget"`
	Drivers      []driver.Capabilities  `json:"drivers"`
	Pools        []PoolStatus           `json:"warmPools,omitempty"`
}

// Capacity returns the current capacity report.
func (e *Engine) Capacity(ctx context.Context) (Capacity, error) {
	var c Capacity
	var err error
	if c.Slots, err = e.Slots.Info(ctx); err != nil {
		return c, err
	}
	if c.Host, err = e.Host(); err != nil {
		return c, err
	}
	if c.Used, err = e.usage(""); err != nil {
		return c, err
	}
	c.MemoryBudget = e.Admission.MemoryBudget(c.Host.MemoryBytes)
	for _, os := range []sandbox.OS{sandbox.Linux, sandbox.MacOS} {
		c.Drivers = append(c.Drivers, e.Drivers[os].Capabilities(ctx))
	}
	c.Pools = e.Pools()
	return c, nil
}
