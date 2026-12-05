package storage

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// volumesDir is where macOS mounts external volumes (a variable for tests).
var volumesDir = "/Volumes"

// CheckRoot reports whether a storage root can be used. A root on /Volumes/<name> needs that
// volume mounted: with the disk detached or erased, /Volumes/<name> is missing, or is a plain
// directory on the boot disk that must not receive TUPAC's data.
func CheckRoot(root string) error {
	vol := VolumeOf(root)
	if vol == "" {
		return nil
	}
	fi, err := os.Stat(vol)
	if err != nil {
		return fmt.Errorf("storage root %s is not available: the volume %s is not mounted (attach the disk, or run `tupac init --storage-root <path>` for another one)", root, vol)
	}
	parent, err := os.Stat(filepath.Dir(vol))
	if err == nil && sameDevice(fi, parent) {
		return fmt.Errorf("storage root %s is not available: %s is a folder on the startup disk, not a mounted volume (attach the disk, or run `tupac init --storage-root <path>` for another one)", root, vol)
	}
	return nil
}

// VolumeOf returns /Volumes/<name> for a path on it, else "".
func VolumeOf(root string) string {
	rel, err := filepath.Rel(volumesDir, filepath.Clean(root))
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return ""
	}
	name, _, _ := strings.Cut(rel, string(filepath.Separator))
	return filepath.Join(volumesDir, name)
}

func sameDevice(a, b os.FileInfo) bool {
	sa, ok1 := a.Sys().(*syscall.Stat_t)
	sb, ok2 := b.Sys().(*syscall.Stat_t)
	return ok1 && ok2 && sa.Dev == sb.Dev
}
