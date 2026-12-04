package image

import (
	"os"
	"path/filepath"
	"testing"
)

func TestMacOSMachineID(t *testing.T) {
	dir := t.TempDir()
	if _, ok := MacOSMachineID(dir); ok {
		t.Fatal("empty dir has no machine id")
	}
	// Tart config: base64 of "tart-ecid".
	if err := os.WriteFile(filepath.Join(dir, "tart-config.json"), []byte(`{"version":1,"ecid":"dGFydC1lY2lk","hardwareModel":"aHc="}`), 0o640); err != nil {
		t.Fatal(err)
	}
	if b, ok := MacOSMachineID(dir); !ok || string(b) != "tart-ecid" {
		t.Fatalf("from Tart config: %q %v", b, ok)
	}
	// A sealed image's own file wins.
	if err := os.WriteFile(filepath.Join(dir, MachineIDFile), []byte("sealed-id"), 0o640); err != nil {
		t.Fatal(err)
	}
	if b, ok := MacOSMachineID(dir); !ok || string(b) != "sealed-id" {
		t.Fatalf("from machine-id.bin: %q %v", b, ok)
	}
	// A config without an ecid yields nothing.
	other := t.TempDir()
	os.WriteFile(filepath.Join(other, "tart-config.json"), []byte(`{"version":1}`), 0o640)
	if _, ok := MacOSMachineID(other); ok {
		t.Fatal("config without ecid")
	}
}
