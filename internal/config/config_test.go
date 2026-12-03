package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseByteSize(t *testing.T) {
	cases := map[string]ByteSize{
		"4GiB": 4 * GiB, "512MiB": 512 * MiB, "1g": GiB, "25GB": 25e9,
		"1024": 1024, "3.5GiB": 3584 * MiB, " 2 KiB ": 2 * KiB,
	}
	for in, want := range cases {
		got, err := ParseByteSize(in)
		if err != nil || got != want {
			t.Errorf("ParseByteSize(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "abc", "-1GiB", "GiB"} {
		if _, err := ParseByteSize(bad); err == nil {
			t.Errorf("ParseByteSize(%q) should fail", bad)
		}
	}
}

func TestByteSizeRoundTrip(t *testing.T) {
	for _, v := range []ByteSize{4 * GiB, 3584 * MiB, 80 * GiB, 1536 * MiB, 7} {
		got, err := ParseByteSize(v.String())
		if err != nil || got != v {
			t.Errorf("round trip %d -> %q -> %d (%v)", v, v.String(), got, err)
		}
	}
}

func TestDefaultsValid(t *testing.T) {
	for name, c := range map[string]Config{"system": Default(), "user": DefaultUser()} {
		if err := c.Validate(); err != nil {
			t.Errorf("%s defaults invalid: %v", name, err)
		}
	}
}

func TestLoadFileClampsSlotsAndRejectsUnknownKeys(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "tupac.toml")
	if err := os.WriteFile(p, []byte(`
[storage]
root = "/Volumes/X"
min_free = "30GiB"
[compute.macos]
max_slots = 5
`), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := LoadFile(p, Default())
	if err != nil {
		t.Fatal(err)
	}
	if c.Compute.MacOS.MaxSlots != 2 {
		t.Errorf("max_slots not clamped: %d", c.Compute.MacOS.MaxSlots)
	}
	if c.Storage.MinFree != 30*GiB || c.Storage.Root != "/Volumes/X" {
		t.Errorf("unexpected storage: %+v", c.Storage)
	}

	if err := os.WriteFile(p, []byte("[storage]\nroot=\"/x\"\nbogus=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadFile(p, Default()); err == nil || !strings.Contains(err.Error(), "unknown keys") {
		t.Errorf("expected unknown key error, got %v", err)
	}
}

func TestValidateRejectsLongRuntimeDir(t *testing.T) {
	c := Default()
	c.Server.RuntimeDir = "/" + strings.Repeat("a", 90)
	if err := c.Validate(); err == nil {
		t.Fatal("expected error for long runtime dir")
	}
}

func TestEffectiveMemoryReserve(t *testing.T) {
	c := Default()
	if got := c.EffectiveMemoryReserve(uint64(16 * GiB)); got != uint64(3584*MiB) {
		t.Errorf("16GiB host reserve = %d", got)
	}
	if got := c.EffectiveMemoryReserve(uint64(64 * GiB)); got != uint64(64*GiB)/5 {
		t.Errorf("64GiB host reserve = %d", got)
	}
}

func TestEncodeDecode(t *testing.T) {
	c := Default()
	b, err := c.Encode()
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "c.toml")
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := LoadFile(p, Config{})
	if err != nil {
		t.Fatalf("decode encoded config: %v\n%s", err, b)
	}
	if got.Compute.MacOS.DefaultMemory != c.Compute.MacOS.DefaultMemory || got.Storage.Root != c.Storage.Root {
		t.Errorf("mismatch after round trip")
	}
}

func TestClusterDefaults(t *testing.T) {
	for _, c := range []Config{Default(), DefaultUser()} {
		if len(c.Cluster.Listen) != 1 || c.Cluster.Listen[0] != "tailscale:7444" ||
			len(c.Cluster.WorkerListen) != 1 || c.Cluster.WorkerListen[0] != "tailscale:7445" {
			t.Fatalf("cluster listeners: %+v", c.Cluster)
		}
		if c.Cluster.Heartbeat.D().Seconds() != 5 || c.Cluster.DownAfter.D().Seconds() != 30 {
			t.Fatalf("cluster timing: %+v", c.Cluster)
		}
	}
}

func TestPreviewDNSAvoidsMDNSPort(t *testing.T) {
	for _, l := range Default().Preview.DNSListen {
		if strings.HasSuffix(l, ":5353") {
			t.Fatalf("%s collides with mDNSResponder on macOS", l)
		}
	}
}
