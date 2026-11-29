package state

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/swissmarley/tupac/internal/ids"
	"github.com/swissmarley/tupac/internal/sandbox"
	"github.com/swissmarley/tupac/internal/scheduler"
)

func openTest(t *testing.T) *SQLiteStore {
	s, err := OpenSQLite(filepath.Join(t.TempDir(), "tupac.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func mkSandbox(name string, st sandbox.State, created time.Time) *sandbox.Sandbox {
	return &sandbox.Sandbox{ID: ids.New(ids.Sandbox), Spec: sandbox.Spec{Name: name, OS: sandbox.Linux, Image: "alpine"},
		State: st, CreatedAt: created, UpdatedAt: created}
}

func TestSandboxCRUD(t *testing.T) {
	s := openTest(t)
	now := time.Now()
	a := mkSandbox("alpha", sandbox.Running, now)
	b := mkSandbox("beta", sandbox.Destroyed, now.Add(time.Second))
	for _, sb := range []*sandbox.Sandbox{a, b} {
		if err := s.SaveSandbox(sb); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.GetSandbox(a.ID)
	if err != nil || got.Spec.Name != "alpha" {
		t.Fatalf("get by id: %+v %v", got, err)
	}
	if got, err = s.GetSandbox("alpha"); err != nil || got.ID != a.ID {
		t.Fatalf("get by name: %v", err)
	}
	if got, err = s.GetSandbox(a.ID[:8]); err != nil || got.ID != a.ID {
		t.Fatalf("get by prefix: %v", err)
	}
	if _, err := s.GetSandbox("beta"); err == nil {
		t.Fatal("destroyed sandboxes must not resolve by name")
	}
	a.State = sandbox.Stopped
	s.SaveSandbox(a)
	if got, _ = s.GetSandbox(a.ID); got.State != sandbox.Stopped {
		t.Fatal("update not persisted")
	}
	if l, _ := s.ListSandboxes(false); len(l) != 1 {
		t.Fatalf("list live = %d", len(l))
	}
	if l, _ := s.ListSandboxes(true); len(l) != 2 || l[0].ID != a.ID {
		t.Fatalf("list all order")
	}
	if n, _ := s.PruneTombstones(time.Hour, now.Add(2*time.Hour)); n != 1 {
		t.Fatalf("pruned %d", n)
	}
	if v, _ := s.SchemaVersion(); v != 1 {
		t.Fatalf("schema version %d", v)
	}
}

func TestLeasesNeverExceedTwo(t *testing.T) {
	s := openTest(t)
	pool := &scheduler.SlotPool{Store: s.LeaseStore(), NodeID: "n1", Total: 2}
	ctx := context.Background()
	var held, max int32
	var wg sync.WaitGroup
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				id := fmt.Sprintf("sbx-%d-%d", w, i)
				if _, err := pool.Acquire(ctx, id); err == nil {
					n := atomic.AddInt32(&held, 1)
					for {
						m := atomic.LoadInt32(&max)
						if n <= m || atomic.CompareAndSwapInt32(&max, m, n) {
							break
						}
					}
					atomic.AddInt32(&held, -1)
					pool.Release(ctx, id)
				}
			}
		}(w)
	}
	wg.Wait()
	if max > 2 {
		t.Fatalf("%d concurrent leases", max)
	}
	l1, _ := pool.Acquire(ctx, "a")
	l2, _ := pool.Acquire(ctx, "b")
	if _, err := pool.Acquire(ctx, "c"); !sandbox.IsProblem(err, sandbox.ProblemMacOSSlots) {
		t.Fatalf("third lease: %v", err)
	}
	if again, _ := pool.Acquire(ctx, "a"); again.ID != l1.ID || l2.Epoch <= l1.Epoch {
		t.Fatal("acquire must be idempotent and epochs increasing")
	}
}

func TestKVForeignKeysEventsIdem(t *testing.T) {
	s := openTest(t)
	now := time.Now()
	s.SetForeign(1, now)
	if s.Foreign(now) != 1 || s.Foreign(now.Add(ForeignTTL+time.Second)) != 0 {
		t.Fatal("foreign TTL")
	}
	s.SetForeign(0, now)
	if s.Foreign(now) != 0 {
		t.Fatal("foreign clear")
	}

	k := APIKey{ID: "key1", Name: "ci", Hash: []byte{1, 2}, Scopes: []string{"sandbox:read", "sandbox:exec"}, Selector: map[string]string{"owner": "agent-7"}, CreatedAt: now}
	if err := s.InsertKey(k); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetKey("key1")
	if err != nil || len(got.Scopes) != 2 || got.Selector["owner"] != "agent-7" || string(got.Hash) != "\x01\x02" {
		t.Fatalf("key %+v %v", got, err)
	}
	if err := s.RevokeKey("key1", now); err != nil {
		t.Fatal(err)
	}
	if err := s.RevokeKey("key1", now); err == nil {
		t.Fatal("double revoke must fail")
	}

	for i := 0; i < 3; i++ {
		s.AppendEvent(Event{Time: now, Type: "sandbox.running", Subject: fmt.Sprint(i), Payload: json.RawMessage(`{"x":1}`)})
	}
	evs, _ := s.EventsSince(1, 10)
	if len(evs) != 2 || evs[0].Seq != 2 || string(evs[0].Payload) != `{"x":1}` {
		t.Fatalf("events %+v", evs)
	}

	s.PutIdem("key1", "abc", IdemRecord{RequestHash: "h", Status: 201, Body: []byte("{}"), CreatedAt: now})
	s.PutIdem("key1", "abc", IdemRecord{RequestHash: "other", Status: 500, Body: []byte("x"), CreatedAt: now})
	r, ok, _ := s.GetIdem("key1", "abc")
	if !ok || r.Status != 201 || r.RequestHash != "h" {
		t.Fatalf("idem first-writer-wins: %+v", r)
	}
	s.PurgeIdem(now.Add(time.Hour))
	if _, ok, _ := s.GetIdem("key1", "abc"); ok {
		t.Fatal("purge")
	}
	sn := &sandbox.Snapshot{ID: "snp-1", SandboxID: "sbx-x", Name: "n", CreatedAt: now}
	s.SaveSnapshot(sn)
	if l, _ := s.ListSnapshots("sbx-x"); len(l) != 1 {
		t.Fatal("snapshot list")
	}
	s.DeleteSnapshot("snp-1")
	if _, err := s.GetSnapshot("snp-1"); err == nil {
		t.Fatal("snapshot delete")
	}
	if err := s.Backup(filepath.Join(t.TempDir(), "b.db")); err != nil {
		t.Fatal(err)
	}
}

func TestImportFileStore(t *testing.T) {
	dir := t.TempDir()
	fs, _ := Open(dir)
	sb := mkSandbox("legacy", sandbox.Running, time.Now())
	fs.SaveSandbox(sb)
	fs.Leases().Acquire(context.Background(), "node-local", sb.ID, 2, time.Now())
	s := openTest(t)
	n, err := s.ImportFileStore(dir)
	if err != nil || n != 1 {
		t.Fatalf("import %d %v", n, err)
	}
	if _, err := s.GetSandbox("legacy"); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := s.LeaseStore().ForSandbox(context.Background(), sb.ID); !ok {
		t.Fatal("lease not imported")
	}
	if _, err := os.Stat(filepath.Join(dir, "sandboxes")); !os.IsNotExist(err) {
		t.Fatal("old dir should be renamed")
	}
	if n, _ := s.ImportFileStore(dir); n != 0 {
		t.Fatal("second import must be a no-op")
	}
}
