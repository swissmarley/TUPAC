package auth

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/swissmarley/tupac/internal/state"
)

func newSvc(t *testing.T) *Service {
	st, err := state.OpenSQLite(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	s, err := NewService(st, filepath.Join(t.TempDir(), "pepper"))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestCreateVerifyRevoke(t *testing.T) {
	s := newSvc(t)
	tok, k, err := s.Create(CreateRequest{Name: "agent", Scopes: []string{"sandbox:exec", "sandbox:read", "sandbox:read"}, Selector: map[string]string{"owner": "a7"}}, "test")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(tok, "tpc_"+k.ID+"_") || len(k.Scopes) != 2 {
		t.Fatalf("token %q key %+v", tok, k)
	}
	p, err := s.Verify(tok)
	if err != nil || !p.Has(ScopeSandboxExec) || p.Has(ScopeSandboxWrite) || p.Has(ScopeAdmin) {
		t.Fatalf("principal %+v %v", p, err)
	}
	if !p.CanAccess(map[string]string{"owner": "a7", "x": "y"}) || p.CanAccess(map[string]string{"owner": "other"}) {
		t.Fatal("selector")
	}
	for _, bad := range []string{"", "tpc_", tok + "x", strings.Replace(tok, k.ID, "zzzzzzzzzz", 1), "Bearer " + tok} {
		if _, err := s.Verify(bad); err == nil {
			t.Errorf("token %q accepted", bad)
		}
	}
	s.Store.RevokeKey(k.ID, time.Now())
	if _, err := s.Verify(tok); err == nil {
		t.Fatal("revoked key accepted")
	}
}

func TestExpiryAndScopes(t *testing.T) {
	s := newSvc(t)
	tok, _, err := s.Create(CreateRequest{Name: "short", Scopes: []string{"admin"}, TTL: time.Minute}, "")
	if err != nil {
		t.Fatal(err)
	}
	s.Now = func() time.Time { return time.Now().Add(2 * time.Minute) }
	if _, err := s.Verify(tok); err == nil {
		t.Fatal("expired key accepted")
	}
	if _, _, err := s.Create(CreateRequest{Scopes: []string{"root"}}, ""); err == nil {
		t.Fatal("unknown scope accepted")
	}
	if _, _, err := s.Create(CreateRequest{}, ""); err == nil {
		t.Fatal("empty scopes accepted")
	}
}

func TestNoEscalation(t *testing.T) {
	restricted := &Principal{Scopes: []string{ScopeKeyAdmin, ScopeSandboxRead}, Selector: map[string]string{"team": "a"}}
	if restricted.Covers([]string{ScopeSandboxWrite}, map[string]string{"team": "a"}) {
		t.Fatal("must not grant a scope it lacks")
	}
	if restricted.Covers([]string{ScopeSandboxRead}, nil) {
		t.Fatal("must not drop its own selector")
	}
	if !restricted.Covers([]string{ScopeSandboxRead}, map[string]string{"team": "a", "x": "1"}) {
		t.Fatal("narrower key should be allowed")
	}
	if !LocalPrincipal(0).Covers(AllScopes, nil) {
		t.Fatal("local admin covers everything")
	}
}

func TestPepperPersistsAndPeerUID(t *testing.T) {
	dir := t.TempDir()
	st, _ := state.OpenSQLite(filepath.Join(dir, "db"))
	defer st.Close()
	s1, _ := NewService(st, filepath.Join(dir, "pepper"))
	tok, _, _ := s1.Create(CreateRequest{Scopes: []string{"admin"}}, "")
	s2, _ := NewService(st, filepath.Join(dir, "pepper"))
	if _, err := s2.Verify(tok); err != nil {
		t.Fatal("pepper must persist across restarts")
	}
	if fi, _ := os.Stat(filepath.Join(dir, "pepper")); fi.Mode().Perm() != 0o600 {
		t.Fatalf("pepper mode %v", fi.Mode())
	}

	sock := filepath.Join(dir, "s.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() { c, _ := net.Dial("unix", sock); time.Sleep(200 * time.Millisecond); c.Close() }()
	c, err := l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	uid, ok := PeerUID(c)
	if !ok || uid != os.Getuid() {
		t.Fatalf("peer uid %d %v", uid, ok)
	}
}
