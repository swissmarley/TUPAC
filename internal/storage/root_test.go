package storage

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCheckRoot(t *testing.T) {
	old := volumesDir
	t.Cleanup(func() { volumesDir = old })
	volumesDir = filepath.Join(t.TempDir(), "Volumes")
	if err := os.MkdirAll(filepath.Join(volumesDir, "Stale"), 0o755); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		root, want string
	}{
		{filepath.Join(volumesDir, "Gone"), "is not mounted"},
		{filepath.Join(volumesDir, "Gone", "data"), "volume " + filepath.Join(volumesDir, "Gone") + " is not mounted"},
		{filepath.Join(volumesDir, "Stale"), "not a mounted volume"},
		{filepath.Join(volumesDir, "Stale", "data"), "not a mounted volume"},
		{volumesDir, ""},
		{t.TempDir(), ""},
	}
	for _, c := range cases {
		err := CheckRoot(c.root)
		switch {
		case c.want == "" && err != nil:
			t.Errorf("CheckRoot(%s) = %v, want nil", c.root, err)
		case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
			t.Errorf("CheckRoot(%s) = %v, want %q", c.root, err, c.want)
		}
	}
}

func TestCheckRootAcceptsAMountedVolume(t *testing.T) {
	old := volumesDir
	t.Cleanup(func() { volumesDir = old })
	volumesDir = "/"
	root, _ := os.Stat("/")
	for _, mnt := range []string{"/dev", "/proc", "/sys"} {
		if fi, err := os.Stat(mnt); err == nil && !sameDevice(fi, root) {
			if err := CheckRoot(filepath.Join(mnt, "tupac")); err != nil {
				t.Fatalf("CheckRoot on the mount %s: %v", mnt, err)
			}
			return
		}
	}
	t.Skip("no mount point other than / found")
}
