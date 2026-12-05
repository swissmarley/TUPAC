package platform

import (
	"os"
	"path/filepath"
)

// ExecutableDirs lists the directories where TUPAC looks for its companion binaries
// (tupacd, tupac-vmm, guest agents): the directory of the running executable, the
// directory of its symlink target (e.g. /usr/local/bin/tupac -> ~/TUPAC/bin/tupac), and
// ../libexec/tupac next to each.
func ExecutableDirs() []string {
	exe, err := os.Executable()
	if err != nil {
		return nil
	}
	var dirs []string
	add := func(d string) {
		for _, x := range dirs {
			if x == d {
				return
			}
		}
		dirs = append(dirs, d)
	}
	bases := []string{filepath.Dir(exe)}
	if real, err := filepath.EvalSymlinks(exe); err == nil {
		bases = append(bases, filepath.Dir(real))
	}
	for _, b := range bases {
		add(b)
	}
	for _, b := range bases {
		add(filepath.Join(b, "..", "libexec", "tupac"))
	}
	return dirs
}

// FindSibling returns the first existing name in ExecutableDirs ("" if none).
func FindSibling(name string) string {
	for _, d := range ExecutableDirs() {
		p := filepath.Join(d, name)
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
			return p
		}
	}
	return ""
}

// FindShared returns the first existing <dir>/../share/tupac/<rel> for the directories of
// the running executable ("" if none): the data a release ships next to its binaries, such
// as the Linux guest kernel (share/tupac/guest/Image).
func FindShared(rel string) string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	return findShared(exe, rel)
}

func findShared(exe, rel string) string {
	bases := []string{filepath.Dir(exe)}
	if real, err := filepath.EvalSymlinks(exe); err == nil && filepath.Dir(real) != bases[0] {
		bases = append(bases, filepath.Dir(real))
	}
	for _, b := range bases {
		p := filepath.Join(b, "..", "share", "tupac", filepath.FromSlash(rel))
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
			return filepath.Clean(p)
		}
	}
	return ""
}
