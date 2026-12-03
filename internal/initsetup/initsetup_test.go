package initsetup

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/swissmarley/tupac/internal/config"
	"github.com/swissmarley/tupac/internal/execx"
)

func TestRunWritesUserConfigAndLayout(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	root := filepath.Join(t.TempDir(), "data")
	var out bytes.Buffer
	res, err := Run(context.Background(), Options{StorageRoot: root, Out: &out})
	if err != nil {
		t.Fatal(err)
	}
	if res.ConfigPath != filepath.Join(home, ".config", "tupac", "tupac.toml") {
		t.Fatalf("config path %s", res.ConfigPath)
	}
	c, err := config.LoadFile(res.ConfigPath, config.DefaultUser())
	if err != nil {
		t.Fatal(err)
	}
	if c.Storage.Root != root {
		t.Fatalf("storage root %s", c.Storage.Root)
	}
	if _, err := os.Stat(filepath.Join(root, "tupac", "sandboxes")); err != nil {
		t.Fatal("layout not created")
	}
	// Second run keeps the existing config.
	if _, err := Run(context.Background(), Options{StorageRoot: root, Out: &out}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "already exists") {
		t.Fatalf("expected no-overwrite notice, got %q", out.String())
	}
}

func TestRunRefusesMissingVolume(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	if _, err := Run(context.Background(), Options{StorageRoot: "/Volumes/NotAttached"}); err == nil {
		t.Fatal("expected error for an unattached volume")
	}
}

func TestEnsureServiceAccountPicksFreeID(t *testing.T) {
	f := execx.NewFake()
	f.SetResult("dscl . -read /Users/_tupac", execx.Result{ExitCode: 56})
	f.Set("dscl . -list /Users UniqueID", "root 0\n_www 70\n_x 450\n")
	f.Set("dscl . -list /Groups PrimaryGroupID", "wheel 0\n_y 451\n")
	for _, k := range []string{
		"dscl . -create /Groups/_tupac", "dscl . -create /Groups/_tupac PrimaryGroupID 452", "dscl . -create /Groups/_tupac RealName TUPAC",
		"dscl . -create /Users/_tupac", "dscl . -create /Users/_tupac UniqueID 452", "dscl . -create /Users/_tupac PrimaryGroupID 452",
		"dscl . -create /Users/_tupac UserShell /usr/bin/false", "dscl . -create /Users/_tupac RealName TUPAC service",
		"dscl . -create /Users/_tupac NFSHomeDirectory /var/empty", "dscl . -create /Users/_tupac IsHidden 1", "dscl . -create /Users/_tupac Password *",
	} {
		f.Set(k, "")
	}
	var out bytes.Buffer
	if err := ensureServiceAccount(context.Background(), f, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "452") {
		t.Fatalf("expected uid 452, got %q", out.String())
	}
}

func TestWriteResolverAndAuthKey(t *testing.T) {
	cfg := config.Default()
	dir := t.TempDir()
	p, err := writeResolver(dir, cfg)
	if err != nil || p != filepath.Join(dir, "tupac.internal") {
		t.Fatalf("%s %v", p, err)
	}
	b, _ := os.ReadFile(p)
	if !strings.Contains(string(b), "nameserver 127.0.0.1\nport 53535\n") {
		t.Fatalf("resolver: %q", b)
	}
	cfg.Preview.DNSListen = []string{"tailscale:53"}
	if p, err := writeResolver(dir, cfg); err != nil || p != "" {
		t.Fatalf("no local DNS listener: %q %v", p, err)
	}

	t.Setenv("HOME", t.TempDir())
	root := t.TempDir()
	res, err := Run(context.Background(), Options{StorageRoot: root, TailscaleAuthKey: " tskey-auth-abc \n"})
	if err != nil {
		t.Fatal(err)
	}
	kp := filepath.Join(root, "tupac", "state", "tsnet", "authkey")
	fi, err := os.Stat(kp)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("auth key file: %v %v (created %v)", fi, err, res.Created)
	}
}
