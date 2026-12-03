package scheduler

import (
	"context"
	"fmt"
	"math/rand"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/swissmarley/tupac/internal/config"
	"github.com/swissmarley/tupac/internal/platform"
	"github.com/swissmarley/tupac/internal/sandbox"
)

func newPool(foreign *int32) *SlotPool {
	return &SlotPool{
		Store: NewMemLeaseStore(), NodeID: "node-local", Total: 2,
		Foreign: func() int { return int(atomic.LoadInt32(foreign)) },
	}
}

func TestSlotPoolThirdVMRejectedWith429(t *testing.T) {
	var foreign int32
	p := newPool(&foreign)
	ctx := context.Background()
	for _, id := range []string{"sbx-a", "sbx-b"} {
		if _, err := p.Acquire(ctx, id); err != nil {
			t.Fatalf("acquire %s: %v", id, err)
		}
	}
	// Idempotent re-acquire must not consume another slot.
	if _, err := p.Acquire(ctx, "sbx-a"); err != nil {
		t.Fatal(err)
	}
	_, err := p.Acquire(ctx, "sbx-c")
	prob, ok := sandbox.AsProblem(err)
	if !ok || prob.Type != sandbox.ProblemMacOSSlots || prob.Status != 429 || prob.RetryAfter == 0 {
		t.Fatalf("expected 429 macos-slots problem, got %v", err)
	}
	if err := p.Release(ctx, "sbx-a"); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Acquire(ctx, "sbx-c"); err != nil {
		t.Fatalf("slot should be free after release: %v", err)
	}
}

func TestSlotPoolForeignVMsReduceCapacity(t *testing.T) {
	foreign := int32(1)
	p := newPool(&foreign)
	ctx := context.Background()
	if _, err := p.Acquire(ctx, "sbx-a"); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Acquire(ctx, "sbx-b"); !sandbox.IsProblem(err, sandbox.ProblemMacOSSlots) {
		t.Fatalf("a foreign VM must consume a slot, got %v", err)
	}
	info, _ := p.Info(ctx)
	if info.Used != 1 || info.Foreign != 1 || info.Total != 2 {
		t.Fatalf("info %+v", info)
	}
}

// Property: under random concurrent acquire/release, no more than 2 leases ever exist and
// slot indexes are unique.
func TestSlotPoolNeverExceedsTwoUnderConcurrency(t *testing.T) {
	var foreign int32
	p := newPool(&foreign)
	ctx := context.Background()
	var holders int32
	var maxSeen int32
	var wg sync.WaitGroup
	for w := 0; w < 16; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			r := rand.New(rand.NewSource(int64(w)))
			for i := 0; i < 300; i++ {
				id := fmt.Sprintf("sbx-%d-%d", w, i)
				if _, err := p.Acquire(ctx, id); err == nil {
					n := atomic.AddInt32(&holders, 1)
					for {
						m := atomic.LoadInt32(&maxSeen)
						if n <= m || atomic.CompareAndSwapInt32(&maxSeen, m, n) {
							break
						}
					}
					leases, _ := p.Store.List(ctx, "node-local")
					seen := map[int]bool{}
					for _, l := range leases {
						if seen[l.Slot] || l.Slot > 1 {
							t.Errorf("duplicate/invalid slot %d", l.Slot)
						}
						seen[l.Slot] = true
					}
					if r.Intn(2) == 0 {
						time.Sleep(time.Microsecond)
					}
					atomic.AddInt32(&holders, -1)
					_ = p.Release(ctx, id)
				}
			}
		}(w)
	}
	wg.Wait()
	if maxSeen > 2 {
		t.Fatalf("observed %d concurrent holders", maxSeen)
	}
}

func TestHardGate(t *testing.T) {
	g := NewHardGate(5) // clamped to 2
	if !g.TryEnter("a") || !g.TryEnter("b") || !g.TryEnter("a") {
		t.Fatal("first two holders must enter")
	}
	if g.TryEnter("c") {
		t.Fatal("third holder must be refused")
	}
	g.Leave("a")
	if !g.TryEnter("c") || g.Held() != 2 {
		t.Fatal("c should enter after a leaves")
	}
}

func TestAdmissionOnReferenceHost(t *testing.T) {
	a := NewAdmission(config.Default())
	host := HostCapacity{CPUs: 8, MemoryBytes: 16 << 30, DiskAvail: 100 << 30, Pressure: platform.PressureNormal}
	budget := a.MemoryBudget(host.MemoryBytes)
	if budget != (16<<30)-(3584<<20) {
		t.Fatalf("budget = %d", budget)
	}
	var used Usage
	// Two 4 GiB macOS VMs + four 1 GiB Linux microVMs fit (RFC §2.1).
	for _, r := range []sandbox.Resources{{CPU: 4, MemoryMiB: 4096}, {CPU: 4, MemoryMiB: 4096}, {CPU: 1, MemoryMiB: 1024}, {CPU: 1, MemoryMiB: 1024}, {CPU: 1, MemoryMiB: 1024}, {CPU: 1, MemoryMiB: 1024}} {
		if err := a.Check(host, used, r, 1<<30); err != nil {
			t.Fatalf("should admit %+v with %+v: %v", r, used, err)
		}
		used.Add(r)
	}
	// A further 1 GiB VM exceeds the 12.5 GiB budget.
	if err := a.Check(host, used, sandbox.Resources{CPU: 1, MemoryMiB: 1024}, 0); !sandbox.IsProblem(err, sandbox.ProblemMemory) {
		t.Fatalf("expected memory problem, got %v", err)
	}
	// Two Xcode-sized VMs do not fit.
	var u2 Usage
	u2.Add(sandbox.Resources{CPU: 4, MemoryMiB: 8192})
	if err := a.Check(host, u2, sandbox.Resources{CPU: 4, MemoryMiB: 8192}, 0); !sandbox.IsProblem(err, sandbox.ProblemMemory) {
		t.Fatalf("expected memory problem, got %v", err)
	}
	if err := a.Check(HostCapacity{CPUs: 8, MemoryBytes: 16 << 30, DiskAvail: 20 << 30}, Usage{}, sandbox.Resources{CPU: 1, MemoryMiB: 512}, 0); !sandbox.IsProblem(err, sandbox.ProblemStorage) {
		t.Fatalf("expected storage problem below 25GiB floor, got %v", err)
	}
	host.Pressure = platform.PressureCritical
	if err := a.Check(host, Usage{}, sandbox.Resources{CPU: 1, MemoryMiB: 512}, 0); !sandbox.IsProblem(err, sandbox.ProblemMemory) {
		t.Fatalf("critical pressure must block, got %v", err)
	}
	if err := a.Check(HostCapacity{CPUs: 8, MemoryBytes: 16 << 30, DiskAvail: 100 << 30}, Usage{}, sandbox.Resources{CPU: 9, MemoryMiB: 512}, 0); !sandbox.IsProblem(err, sandbox.ProblemCPU) {
		t.Fatalf("more vCPUs than cores must fail, got %v", err)
	}
}

func TestQueueOrderingAndExpiry(t *testing.T) {
	q := NewQueue()
	now := time.Unix(1000, 0)
	q.Push(QueueItem{SandboxID: "a", Class: "macos", EnqueuedAt: now, Deadline: now.Add(time.Minute)})
	q.Push(QueueItem{SandboxID: "b", Class: "macos", EnqueuedAt: now, Deadline: now.Add(time.Hour)})
	q.Push(QueueItem{SandboxID: "c", Class: "macos", Priority: 5, EnqueuedAt: now})
	q.Push(QueueItem{SandboxID: "l", Class: "linux", EnqueuedAt: now})
	if head, _ := q.Peek("macos"); head.SandboxID != "c" {
		t.Fatalf("priority item should be first, got %s", head.SandboxID)
	}
	if q.Position("a") != 2 || q.Position("b") != 3 || q.Position("l") != 1 {
		t.Fatalf("positions a=%d b=%d l=%d", q.Position("a"), q.Position("b"), q.Position("l"))
	}
	exp := q.Expire(now.Add(2 * time.Minute))
	if len(exp) != 1 || exp[0].SandboxID != "a" {
		t.Fatalf("expired %v", exp)
	}
	if !q.Remove("c") || q.Remove("c") {
		t.Fatal("remove semantics")
	}
	if head, _ := q.Peek("macos"); head.SandboxID != "b" || q.Len("macos") != 1 || q.Len("") != 2 {
		t.Fatal("unexpected queue state")
	}
}
