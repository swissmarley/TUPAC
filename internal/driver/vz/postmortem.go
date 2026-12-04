package vz

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"howett.net/plist"
)

// A macOS guest that never brought its agent up cannot be asked why. Its disk can: once the
// VM is stopped, the disk image is attached read-only on the host and the guest's own logs
// are read from its Data volume. This only runs for a sandbox that never reached running, so
// the disk holds the image's content plus what the image's own code wrote while booting;
// a disk that a sandbox's workload could have written to is never attached on the host.

// postMortem returns a report on a failed macOS boot, read from the guest disk. It is a
// variable so tests can replace it.
var postMortem = hdiutilPostMortem

var postMortemMu sync.Mutex // clones share volume UUIDs: attach one guest disk at a time

func hdiutilPostMortem(ctx context.Context, disk string, since time.Time) string {
	if runtime.GOOS != "darwin" {
		return ""
	}
	postMortemMu.Lock()
	defer postMortemMu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	mnt, err := os.MkdirTemp("", "tupac-postmortem-")
	if err != nil {
		return "(could not read the guest disk: " + err.Error() + ")"
	}
	defer os.RemoveAll(mnt)
	// Raw image (not UDIF); read-only; not shown in Finder; owners off so a daemon running as
	// a user can read the guest's root-owned logs.
	out, err := exec.CommandContext(ctx, "hdiutil", "attach", "-imagekey", "diskimage-class=CRawDiskImage",
		"-readonly", "-nobrowse", "-noverify", "-noautofsck", "-noautoopen", "-owners", "off",
		"-mountrandom", mnt, "-plist", disk).Output()
	if err != nil {
		return "(could not attach the guest disk read-only: " + execErr(err) + ")"
	}
	devs, mounts := parseAttach(out)
	defer func() {
		dctx, dcancel := context.WithTimeout(context.Background(), time.Minute)
		defer dcancel()
		for _, dev := range devs {
			if exec.CommandContext(dctx, "hdiutil", "detach", dev).Run() != nil {
				_ = exec.CommandContext(dctx, "hdiutil", "detach", "-force", dev).Run()
			}
		}
	}()
	for _, m := range mounts {
		if fi, err := os.Stat(filepath.Join(m, "private", "var", "log")); err == nil && fi.IsDir() {
			return postMortemReport(m, since)
		}
	}
	return fmt.Sprintf("(attached the guest disk, but found no Data volume among %d mounted volumes)", len(mounts))
}

func execErr(err error) string {
	if ee, ok := err.(*exec.ExitError); ok && len(ee.Stderr) > 0 {
		return strings.TrimSpace(string(ee.Stderr))
	}
	return err.Error()
}

// parseAttach returns, from `hdiutil attach -plist` output, the whole-disk devices to detach
// and the mount points of the attached volumes.
func parseAttach(out []byte) (devs, mounts []string) {
	var res struct {
		Entities []struct {
			Dev   string `plist:"dev-entry"`
			Mount string `plist:"mount-point"`
		} `plist:"system-entities"`
	}
	if _, err := plist.Unmarshal(out, &res); err != nil {
		return nil, nil
	}
	whole := regexp.MustCompile(`^/dev/disk[0-9]+$`)
	for _, e := range res.Entities {
		if whole.MatchString(e.Dev) {
			devs = append(devs, e.Dev)
		}
		if e.Mount != "" {
			mounts = append(mounts, e.Mount)
		}
	}
	return devs, mounts
}

// postMortemReport summarizes the guest's logs under root, the guest's Data volume. since is
// when this boot started: a log last written before it was not touched by this boot.
func postMortemReport(root string, since time.Time) string {
	var b strings.Builder
	at := func(t time.Time) string { return t.Local().Format("15:04:05") }
	fmt.Fprintf(&b, "guest disk post-mortem (this boot started at %s):\n", at(since))

	agentLog := filepath.Join(root, "private", "var", "log", "tupac-agent.log")
	launchdLog := filepath.Join(root, "private", "var", "log", "com.apple.xpc.launchd", "launchd.log")
	reached := false
	for _, f := range []struct{ name, path string }{{"launchd log", launchdLog}, {"agent log", agentLog}} {
		fi, err := os.Stat(f.path)
		switch {
		case os.IsNotExist(err):
			fmt.Fprintf(&b, "- %s: missing\n", f.name)
		case err != nil:
			reached = true // unknown: do not claim the boot stopped early
			fmt.Fprintf(&b, "- %s: cannot read (%s)\n", f.name, errNoPath(err))
		case fi.ModTime().Before(since):
			fmt.Fprintf(&b, "- %s: last written %s, before this boot\n", f.name, at(fi.ModTime()))
		default:
			reached = true
			fmt.Fprintf(&b, "- %s: written during this boot, last at %s\n", f.name, at(fi.ModTime()))
		}
	}
	if !reached {
		b.WriteString("=> this boot wrote no log: macOS did not get as far as starting its services (stuck in early boot, boot picker or recovery)\n")
	}
	if lines := grepTail(launchdLog, regexp.MustCompile(`(?i)initiat|reboot|halt|userspace|tupac`), regexp.MustCompile(`exited due to`), 20); lines != "" {
		b.WriteString("--- launchd: restarts, shutdowns and the agent\n" + lines)
	}
	if lines := grepTail(agentLog, nil, nil, 12); lines != "" {
		b.WriteString("--- agent log\n" + lines)
	}
	if reports := newestFiles(filepath.Join(root, "Library", "Logs", "DiagnosticReports"), since, 8); reports != "" {
		b.WriteString("--- crash, panic and shutdown reports written during this boot\n" + reports)
	}
	const max = 6000
	if s := b.String(); len(s) > max {
		return s[:max] + "\n(truncated)"
	}
	return b.String()
}

func errNoPath(err error) string {
	if pe, ok := err.(*os.PathError); ok {
		return pe.Err.Error()
	}
	return err.Error()
}

// grepTail returns the last n lines of path matching match (nil: every line) and not skip.
func grepTail(path string, match, skip *regexp.Regexp, n int) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	if fi, err := f.Stat(); err == nil && fi.Size() > 4<<20 {
		_, _ = f.Seek(fi.Size()-4<<20, 0) // the end of a large log is what matters
	}
	var keep []string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		line := sc.Bytes()
		if (match == nil || match.Match(line)) && (skip == nil || !skip.Match(line)) {
			if len(line) > 300 {
				line = append(line[:300:300], "…"...)
			}
			keep = append(keep, string(bytes.TrimSpace(line)))
			if len(keep) > n {
				keep = keep[1:]
			}
		}
	}
	if len(keep) == 0 {
		return ""
	}
	return strings.Join(keep, "\n") + "\n"
}

// newestFiles lists up to n files in dir modified at or after since, newest first.
func newestFiles(dir string, since time.Time, n int) string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	type file struct {
		name string
		mod  time.Time
	}
	var files []file
	for _, e := range entries {
		if fi, err := e.Info(); err == nil && !e.IsDir() && !fi.ModTime().Before(since) {
			files = append(files, file{e.Name(), fi.ModTime()})
		}
	}
	sort.Slice(files, func(i, j int) bool { return files[i].mod.After(files[j].mod) })
	if len(files) > n {
		files = files[:n]
	}
	var b strings.Builder
	for _, f := range files {
		fmt.Fprintf(&b, "%s  %s\n", f.mod.Local().Format("15:04:05"), f.name)
	}
	return b.String()
}
