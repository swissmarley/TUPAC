// Package initsetup implements `tupac init`: storage layout, configuration file, runtime
// directory and (optionally) the _tupac service account.
package initsetup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"github.com/swissmarley/tupac/internal/config"
	"github.com/swissmarley/tupac/internal/execx"
	"github.com/swissmarley/tupac/internal/platform"
	"github.com/swissmarley/tupac/internal/storage"
)

// Options configures Run.
type Options struct {
	StorageRoot string
	// System writes the daemon configuration (requires root); otherwise a per-user
	// development configuration is written to ~/.config/tupac/tupac.toml.
	System         bool
	ServiceAccount bool
	Force          bool
	// TailscaleAuthKey is stored (0600) for the embedded tsnet node's first login.
	TailscaleAuthKey string
	// ResolverDir is where macOS per-domain resolver files live ("" = /etc/resolver;
	// written only with System).
	ResolverDir string
	Out         io.Writer
	Runner      execx.Runner
}

// Result describes what Run did.
type Result struct {
	ConfigPath string
	Config     config.Config
	Created    []string
}

// ServiceUser is the daemon's service account.
const ServiceUser = "_tupac"

// Run performs initialization.
func Run(ctx context.Context, opt Options) (Result, error) {
	if opt.Out == nil {
		opt.Out = io.Discard
	}
	if opt.Runner == nil {
		opt.Runner = execx.OS{}
	}
	var res Result
	cfg := config.DefaultUser()
	res.ConfigPath = userConfigPath()
	if opt.System {
		if os.Geteuid() != 0 {
			return res, errors.New("init --system must run as root (sudo tupac init --system ...)")
		}
		cfg = config.Default()
		res.ConfigPath = config.SystemConfigPath
	}
	if opt.StorageRoot != "" {
		cfg.Storage.Root = opt.StorageRoot
	}
	root, err := filepath.Abs(cfg.Storage.Root)
	if err != nil {
		return res, err
	}
	cfg.Storage.Root = root
	if fi, err := os.Stat(root); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return res, err
		}
		// Only create the directory if its parent exists (never invent /Volumes/X).
		if _, perr := os.Stat(filepath.Dir(root)); perr != nil || strings.HasPrefix(root, "/Volumes/") && strings.Count(root, "/") == 2 {
			return res, fmt.Errorf("storage root %s does not exist: attach/format the volume first", root)
		}
		if err := os.MkdirAll(root, 0o750); err != nil {
			return res, err
		}
		res.Created = append(res.Created, root)
	} else if !fi.IsDir() {
		return res, fmt.Errorf("storage root %s is not a directory", root)
	}
	if fs, err := platform.StatFS(root); err == nil && runtime.GOOS == "darwin" && fs.Type != "apfs" {
		return res, fmt.Errorf("storage root %s is on %s; TUPAC needs an APFS volume for copy-on-write clones", root, fs.Type)
	}
	if runtime.GOOS != "darwin" {
		cfg.Storage.AllowCopyFallback = storage.ProbeClone(root) != nil
	}
	l := storage.NewLayout(root)
	if err := l.Ensure(); err != nil {
		return res, err
	}
	res.Created = append(res.Created, l.Root)
	if err := os.MkdirAll(cfg.Server.RuntimeDir, 0o700); err != nil {
		return res, fmt.Errorf("runtime dir %s: %w", cfg.Server.RuntimeDir, err)
	}
	if err := cfg.Validate(); err != nil {
		return res, err
	}

	if _, err := os.Stat(res.ConfigPath); err == nil && !opt.Force {
		fmt.Fprintf(opt.Out, "config %s already exists (use --force to overwrite); leaving it unchanged\n", res.ConfigPath)
		loaded, lerr := config.LoadFile(res.ConfigPath, cfg)
		if lerr == nil {
			cfg = loaded
		}
	} else {
		b, err := cfg.Encode()
		if err != nil {
			return res, err
		}
		if err := os.MkdirAll(filepath.Dir(res.ConfigPath), 0o755); err != nil {
			return res, err
		}
		header := "# TUPAC configuration — written by `tupac init`. See docs/rfc/0001-architecture.md §11.3.\n"
		if err := os.WriteFile(res.ConfigPath, append([]byte(header), b...), 0o640); err != nil {
			return res, err
		}
		res.Created = append(res.Created, res.ConfigPath)
	}

	if opt.TailscaleAuthKey != "" {
		dir := cfg.Tailscale.StateDir
		if dir == "" {
			dir = filepath.Join(l.State(), "tsnet")
		}
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return res, err
		}
		kp := filepath.Join(dir, "authkey")
		if err := os.WriteFile(kp, []byte(strings.TrimSpace(opt.TailscaleAuthKey)+"\n"), 0o600); err != nil {
			return res, err
		}
		res.Created = append(res.Created, kp)
		fmt.Fprintln(opt.Out, "stored the Tailscale auth key; tupacd joins the tailnet on its next start (the key file is deleted after login)")
	}
	if opt.System && runtime.GOOS == "darwin" && cfg.Preview.Mode == "internal-ca" {
		if p, err := writeResolver(opt.ResolverDir, cfg); err != nil {
			fmt.Fprintln(opt.Out, "warning: could not write the preview resolver:", err)
		} else if p != "" {
			res.Created = append(res.Created, p)
		}
	}

	if opt.ServiceAccount {
		if runtime.GOOS != "darwin" || os.Geteuid() != 0 {
			return res, errors.New("--service-account requires macOS and root")
		}
		if err := ensureServiceAccount(ctx, opt.Runner, opt.Out); err != nil {
			return res, err
		}
		for _, p := range []string{l.Root, cfg.Server.RuntimeDir} {
			if r, err := opt.Runner.Run(ctx, "chown", "-R", ServiceUser+":"+ServiceUser, p); err != nil || r.ExitCode != 0 {
				return res, fmt.Errorf("chown %s: %v %s", p, err, r.Stderr)
			}
		}
	}
	res.Config = cfg
	return res, nil
}

// writeResolver points macOS at TUPAC's DNS responder for the preview base domain
// (/etc/resolver/<base>: "nameserver 127.0.0.1", "port <n>"), so preview URLs resolve on
// the host itself. Remote clients use Tailscale split DNS instead.
func writeResolver(dir string, cfg config.Config) (string, error) {
	if dir == "" {
		dir = "/etc/resolver"
	}
	for _, l := range cfg.Preview.DNSListen {
		host, port, err := net.SplitHostPort(l)
		if err != nil || strings.HasPrefix(l, "tailscale:") {
			continue
		}
		if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
			continue
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return "", err
		}
		p := filepath.Join(dir, cfg.Preview.BaseDomain)
		body := fmt.Sprintf("# written by tupac init: preview URLs resolve via tupacd\nnameserver %s\nport %s\n", host, port)
		return p, os.WriteFile(p, []byte(body), 0o644)
	}
	return "", nil
}

func userConfigPath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return "tupac.toml"
	}
	return filepath.Join(home, ".config", "tupac", "tupac.toml")
}

// ensureServiceAccount creates the hidden _tupac user and group with dscl if missing.
func ensureServiceAccount(ctx context.Context, run execx.Runner, out io.Writer) error {
	if r, err := run.Run(ctx, "dscl", ".", "-read", "/Users/"+ServiceUser); err == nil && r.ExitCode == 0 {
		fmt.Fprintln(out, "service account", ServiceUser, "already exists")
		return nil
	}
	used := map[int]bool{}
	for _, kind := range []string{"Users UniqueID", "Groups PrimaryGroupID"} {
		args := append([]string{".", "-list", "/" + strings.Fields(kind)[0]}, strings.Fields(kind)[1])
		r, err := run.Run(ctx, "dscl", args...)
		if err != nil {
			return err
		}
		for _, line := range strings.Split(r.Stdout, "\n") {
			f := strings.Fields(line)
			if len(f) == 2 {
				if n, err := strconv.Atoi(f[1]); err == nil {
					used[n] = true
				}
			}
		}
	}
	id := 0
	for c := 450; c < 500; c++ { // system range below 500 keeps the account off the login window
		if !used[c] {
			id = c
			break
		}
	}
	if id == 0 {
		return errors.New("no free UID/GID between 450 and 499")
	}
	sid := strconv.Itoa(id)
	cmds := [][]string{
		{"dscl", ".", "-create", "/Groups/" + ServiceUser},
		{"dscl", ".", "-create", "/Groups/" + ServiceUser, "PrimaryGroupID", sid},
		{"dscl", ".", "-create", "/Groups/" + ServiceUser, "RealName", "TUPAC"},
		{"dscl", ".", "-create", "/Users/" + ServiceUser},
		{"dscl", ".", "-create", "/Users/" + ServiceUser, "UniqueID", sid},
		{"dscl", ".", "-create", "/Users/" + ServiceUser, "PrimaryGroupID", sid},
		{"dscl", ".", "-create", "/Users/" + ServiceUser, "UserShell", "/usr/bin/false"},
		{"dscl", ".", "-create", "/Users/" + ServiceUser, "RealName", "TUPAC service"},
		{"dscl", ".", "-create", "/Users/" + ServiceUser, "NFSHomeDirectory", "/var/empty"},
		{"dscl", ".", "-create", "/Users/" + ServiceUser, "IsHidden", "1"},
		{"dscl", ".", "-create", "/Users/" + ServiceUser, "Password", "*"},
	}
	for _, c := range cmds {
		if r, err := run.Run(ctx, c[0], c[1:]...); err != nil || r.ExitCode != 0 {
			return fmt.Errorf("%s: %v %s", strings.Join(c, " "), err, r.Stderr)
		}
	}
	fmt.Fprintf(out, "created service account %s (uid/gid %s)\n", ServiceUser, sid)
	return nil
}
