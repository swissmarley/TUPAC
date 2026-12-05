// Package config defines TUPAC's configuration schema, defaults, loading and validation.
//
// Precedence (highest first): explicit flags (applied by callers) > TUPAC_* environment
// variables > configuration file > built-in defaults.
package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/BurntSushi/toml"
)

// MacOSMaxSlotsHardLimit is Apple's per-host limit of concurrently running macOS guests.
const MacOSMaxSlotsHardLimit = 2

// SystemConfigPath is where `tupac init` writes the daemon configuration.
const SystemConfigPath = "/Library/Application Support/TUPAC/tupac.toml"

// Config is the full TUPAC configuration.
type Config struct {
	Server    Server    `toml:"server"`
	Storage   Storage   `toml:"storage"`
	Images    Images    `toml:"images"`
	Compute   Compute   `toml:"compute"`
	Resources Resources `toml:"resources"`
	Network   Network   `toml:"network"`
	Tailscale Tailscale `toml:"tailscale"`
	Preview   Preview   `toml:"preview"`
	Cluster   Cluster   `toml:"cluster"`
	Logging   Logging   `toml:"logging"`
	VMM       VMM       `toml:"vmm"`
	Guest     Guest     `toml:"guest"`

	// Source is the file the configuration was loaded from ("" for defaults only).
	Source string `toml:"-"`
}

// Server configures listeners and the process role.
type Server struct {
	Listen     []string `toml:"listen"`
	Role       string   `toml:"role"` // all | controller | worker
	RuntimeDir string   `toml:"runtime_dir"`
	// TLSCert/TLSKey enable HTTPS on TCP listeners (required for non-loopback addresses).
	TLSCert string `toml:"tls_cert"`
	TLSKey  string `toml:"tls_key"`
	// RateLimit is API requests per second per key (0 = unlimited).
	RateLimit float64 `toml:"rate_limit"`
}

// Storage configures the storage root (must be a single APFS volume).
type Storage struct {
	Root              string   `toml:"root"`
	MinFree           ByteSize `toml:"min_free"`
	AllowedMountRoots []string `toml:"allowed_mount_roots"`
	TrashGrace        Duration `toml:"trash_grace"`
	// AllowCopyFallback permits byte copies when the volume cannot make CoW clones.
	// Development only (e.g. Linux CI); production requires APFS.
	AllowCopyFallback bool `toml:"allow_copy_fallback"`
}

// Images configures the local image cache.
type Images struct {
	KeepBlobs    *bool    `toml:"keep_blobs"` // nil = auto (false when the volume is < 500 GB)
	MaxCacheSize ByteSize `toml:"max_cache_size"`
}

// Compute groups per-OS compute settings.
type Compute struct {
	MacOS MacOS `toml:"macos"`
	Linux Linux `toml:"linux"`
}

// MacOS configures macOS guests.
type MacOS struct {
	MaxSlots      int      `toml:"max_slots"`
	DefaultCPU    int      `toml:"default_cpu"`
	DefaultMemory ByteSize `toml:"default_memory"`
	DefaultDisk   ByteSize `toml:"default_disk"`
	// BootTimeout bounds a macOS boot until the agent answers (first boots of a clone, and
	// external hard disks, are slow).
	BootTimeout Duration `toml:"boot_timeout"`
}

// Linux configures Linux microVMs.
type Linux struct {
	DefaultCPU    int        `toml:"default_cpu"`
	DefaultMemory ByteSize   `toml:"default_memory"`
	DefaultDisk   ByteSize   `toml:"default_disk"`
	WarmPool      []PoolSpec `toml:"warm_pool"`
	KernelPath    string     `toml:"kernel_path"`    // default: <root>/tupac/images/guest/current/vmlinux
	InitramfsPath string     `toml:"initramfs_path"` // default: <root>/tupac/images/guest/current/initramfs.cpio.gz
	BootTimeout   Duration   `toml:"boot_timeout"`
}

// PoolSpec describes one warm-pool class: Size Linux sandboxes of Image with CPU vCPUs and
// Memory RAM (default: compute.linux.default_cpu and default_memory), booted ahead of time
// and kept asleep until a create with the same image and resources takes one over.
type PoolSpec struct {
	Image  string   `toml:"image"`
	CPU    int      `toml:"cpu"`
	Memory ByteSize `toml:"memory"`
	Size   int      `toml:"size"`
}

// Resources configures host admission control.
type Resources struct {
	MemoryReserve    ByteSize `toml:"memory_reserve"` // effective reserve is max(this, 20% of RAM)
	OvercommitCPU    float64  `toml:"overcommit_cpu"`
	OvercommitMemory float64  `toml:"overcommit_memory"`
}

// Network configures default sandbox networking.
type Network struct {
	DefaultProfile string `toml:"default_profile"` // isolated | internet-only | bridge
	// Mode is "netstack" (default: every NIC goes through TUPAC's user-space network and
	// egress policy) or "nat" (Virtualization.framework NAT: faster, but no policy — only
	// bridge and isolated are allowed then).
	Mode string `toml:"mode"`
	// DNSUpstreams overrides the resolvers guests' queries are forwarded to ("ip:port").
	DNSUpstreams []string `toml:"dns_upstreams"`
	// AllowUnenforced (nat mode only) lets internet-only sandboxes run with plain NAT.
	// Development only: LAN access is NOT blocked.
	AllowUnenforced bool `toml:"allow_unenforced"`
}

// Tailscale configures tailnet integration.
type Tailscale struct {
	Mode     string `toml:"mode"` // tsnet | host | off
	Hostname string `toml:"hostname"`
	// AuthKeyFile holds a tailnet auth key for the first tsnet login (tsnet mode).
	AuthKeyFile string `toml:"auth_key_file"`
	// StateDir keeps the tsnet node identity (default <storage>/tupac/state/tsnet).
	StateDir string `toml:"state_dir"`
	// ControlURL selects a non-default coordination server (e.g. Headscale).
	ControlURL string `toml:"control_url"`
	// Identities maps tailnet login names ("alice@example.com") or tags ("tag:ci") to API
	// scopes for callers without an API key (RFC 0001 §8.6).
	Identities map[string][]string `toml:"identities"`
}

// Preview configures preview URL routing.
type Preview struct {
	Mode       string `toml:"mode"` // internal-ca | acme | tailnet-path
	BaseDomain string `toml:"base_domain"`
	// Listen are the preview proxy listeners: "host:port" or "tailscale:port" (the tailnet
	// address, in tsnet or host mode).
	Listen []string `toml:"listen"`
	// URLPort is the port preview URLs carry (0 = 443 with Tailscale, else the first
	// local listener's port).
	URLPort int `toml:"url_port"`
	// DNSListen serves A/AAAA records for *.<base_domain> (internal-ca and acme modes).
	DNSListen []string `toml:"dns_listen"`
	// CertFile/KeyFile override the certificate (any mode), e.g. an operator wildcard cert.
	CertFile string `toml:"cert_file"`
	KeyFile  string `toml:"key_file"`
	// SessionTTL is the lifetime of the browser session a one-time preview link grants.
	SessionTTL Duration `toml:"session_ttl"`
	ACME       ACME     `toml:"acme"`
}

// Cluster configures multi-node operation (RFC 0001 §12).
type Cluster struct {
	// Listen is the controller's gRPC endpoint for workers ("tailscale:7444" or host:port;
	// empty disables accepting workers).
	Listen []string `toml:"listen"`
	// WorkerListen is a worker's mTLS API listener, reachable only by the controller.
	WorkerListen []string `toml:"worker_listen"`
	// Advertise overrides the API URL a worker reports (default: from WorkerListen).
	Advertise string `toml:"advertise"`
	// Heartbeat interval and the silence after which a node is considered down.
	Heartbeat Duration `toml:"heartbeat"`
	DownAfter Duration `toml:"down_after"`
}

// ACME configures DNS-01 wildcard certificates (preview.mode = "acme").
type ACME struct {
	Email string `toml:"email"`
	// Provider is the DNS provider for DNS-01 ("cloudflare").
	Provider string `toml:"provider"`
	// TokenEnv names the environment variable holding the provider API token.
	TokenEnv string `toml:"token_env"`
	// Directory is the ACME directory URL (default Let's Encrypt production).
	Directory string `toml:"directory"`
}

// Logging configures structured logs.
type Logging struct {
	Level  string `toml:"level"`  // debug | info | warn | error
	Format string `toml:"format"` // json | text
}

// Guest locates guest-side binaries shipped with TUPAC.
type Guest struct {
	// DarwinAgent is the darwin/arm64 tupac-agent installed by `image seal`
	// (default: tupac-agent-darwin-arm64 next to the tupac binaries).
	DarwinAgent string `toml:"darwin_agent"`
}

// VMM locates the Swift tupac-vmm helper binary.
type VMM struct {
	Path string `toml:"path"`
}

// Default returns the built-in defaults, tuned for the reference host
// (Mac mini M1, 16 GB, 250 GB) as described in RFC 0001 §2.1.
func Default() Config {
	return Config{
		Server: Server{
			Listen:     []string{"unix:///var/tupac/run/tupacd.sock", "127.0.0.1:7443", "tailscale:7443"},
			Role:       "all",
			RuntimeDir: "/var/tupac/run",
			RateLimit:  50,
		},
		Storage: Storage{
			Root:       "/Volumes/TupacData",
			MinFree:    25 * GiB,
			TrashGrace: Duration(24 * 60 * 60 * 1e9),
		},
		Images: Images{MaxCacheSize: 80 * GiB},
		Compute: Compute{
			MacOS: MacOS{MaxSlots: 2, DefaultCPU: 4, DefaultMemory: 4 * GiB, DefaultDisk: 80 * GiB, BootTimeout: Duration(10 * 60 * 1e9)},
			Linux: Linux{
				DefaultCPU: 1, DefaultMemory: 1 * GiB, DefaultDisk: 10 * GiB,
				BootTimeout: Duration(30 * 1e9),
			},
		},
		Resources: Resources{MemoryReserve: 3584 * MiB, OvercommitCPU: 2.0, OvercommitMemory: 1.0},
		Network:   Network{DefaultProfile: "internet-only", Mode: "netstack"},
		Tailscale: Tailscale{Mode: "tsnet", Hostname: "tupac"},
		Preview: Preview{
			Mode: "internal-ca", BaseDomain: "tupac.internal",
			Listen:     []string{"127.0.0.1:8443", "tailscale:443"},
			DNSListen:  []string{"127.0.0.1:53535", "tailscale:53"}, // not 5353: mDNS on macOS
			SessionTTL: Duration(12 * 60 * 60 * 1e9),
			ACME:       ACME{Provider: "cloudflare", TokenEnv: "CLOUDFLARE_API_TOKEN"},
		},
		Cluster: Cluster{Listen: []string{"tailscale:7444"}, WorkerListen: []string{"tailscale:7445"},
			Heartbeat: Duration(5 * 1e9), DownAfter: Duration(30 * 1e9)},
		Logging: Logging{Level: "info", Format: "json"},
	}
}

// DefaultUser returns defaults for running unprivileged without `tupac init`
// (development mode): everything lives under the user's home directory.
func DefaultUser() Config {
	c := Default()
	home, err := os.UserHomeDir()
	if err != nil {
		home = os.TempDir()
	}
	c.Storage.Root = filepath.Join(home, ".tupac")
	// Unix socket paths are limited to 104 bytes on macOS, so keep the runtime dir short.
	c.Server.RuntimeDir = filepath.Join("/tmp", fmt.Sprintf("tupac-%d", os.Getuid()))
	c.Server.Listen = []string{"unix://" + filepath.Join(c.Server.RuntimeDir, "tupacd.sock"), "127.0.0.1:7443", "tailscale:7443"}
	c.Logging.Format = "text"
	return c
}

// CandidatePaths returns configuration file locations in lookup order.
func CandidatePaths() []string {
	var paths []string
	if p := os.Getenv("TUPAC_CONFIG"); p != "" {
		paths = append(paths, p)
	}
	paths = append(paths, SystemConfigPath)
	if home, err := os.UserHomeDir(); err == nil {
		paths = append(paths, filepath.Join(home, ".config", "tupac", "tupac.toml"))
	}
	return paths
}

// Load loads configuration. If explicitPath is non-empty it must exist; otherwise the
// first existing candidate path is used, falling back to user-mode defaults.
func Load(explicitPath string) (Config, error) {
	if explicitPath != "" {
		return LoadFile(explicitPath, Default())
	}
	for _, p := range CandidatePaths() {
		if _, err := os.Stat(p); err == nil {
			base := Default()
			if p != SystemConfigPath {
				base = DefaultUser()
			}
			return LoadFile(p, base)
		}
	}
	c := DefaultUser()
	applyEnv(&c)
	return c, c.Validate()
}

// LoadFile decodes the TOML file at path on top of base.
func LoadFile(path string, base Config) (Config, error) {
	c := base
	md, err := toml.DecodeFile(path, &c)
	if err != nil {
		return Config{}, fmt.Errorf("config %s: %w", path, err)
	}
	if undec := md.Undecoded(); len(undec) > 0 {
		keys := make([]string, 0, len(undec))
		for _, k := range undec {
			keys = append(keys, k.String())
		}
		return Config{}, fmt.Errorf("config %s: unknown keys: %s", path, strings.Join(keys, ", "))
	}
	c.Source = path
	applyEnv(&c)
	return c, c.Validate()
}

func applyEnv(c *Config) {
	if v := os.Getenv("TUPAC_STORAGE_ROOT"); v != "" {
		c.Storage.Root = v
	}
	if v := os.Getenv("TUPAC_RUNTIME_DIR"); v != "" {
		c.Server.RuntimeDir = v
	}
	if v := os.Getenv("TUPAC_LOG_LEVEL"); v != "" {
		c.Logging.Level = v
	}
	if v := os.Getenv("TUPAC_VMM_PATH"); v != "" {
		c.VMM.Path = v
	}
}

// Validate checks invariants and normalizes values (e.g. clamps macOS slots to 2).
func (c *Config) Validate() error {
	var errs []error
	if c.Compute.MacOS.MaxSlots > MacOSMaxSlotsHardLimit {
		c.Compute.MacOS.MaxSlots = MacOSMaxSlotsHardLimit
	}
	if c.Compute.MacOS.MaxSlots < 0 {
		errs = append(errs, errors.New("compute.macos.max_slots must be >= 0"))
	}
	if !filepath.IsAbs(c.Storage.Root) {
		errs = append(errs, fmt.Errorf("storage.root must be absolute, got %q", c.Storage.Root))
	}
	if !filepath.IsAbs(c.Server.RuntimeDir) {
		errs = append(errs, fmt.Errorf("server.runtime_dir must be absolute, got %q", c.Server.RuntimeDir))
	} else if n := len(filepath.Join(c.Server.RuntimeDir, "sbx-0000000000", "agent.sock")); n > 100 {
		errs = append(errs, fmt.Errorf("server.runtime_dir too long: socket paths would be %d bytes (macOS limit 104)", n))
	}
	switch c.Server.Role {
	case "all", "controller", "worker":
	default:
		errs = append(errs, fmt.Errorf("server.role must be all|controller|worker, got %q", c.Server.Role))
	}
	switch c.Network.DefaultProfile {
	case "isolated", "internet-only", "bridge":
	default:
		errs = append(errs, fmt.Errorf("network.default_profile must be isolated|internet-only|bridge, got %q", c.Network.DefaultProfile))
	}
	switch c.Network.Mode {
	case "netstack", "nat":
	case "":
		c.Network.Mode = "netstack"
	default:
		errs = append(errs, fmt.Errorf("network.mode must be netstack|nat, got %q", c.Network.Mode))
	}
	switch c.Tailscale.Mode {
	case "tsnet", "host", "off":
	default:
		errs = append(errs, fmt.Errorf("tailscale.mode must be tsnet|host|off, got %q", c.Tailscale.Mode))
	}
	switch c.Preview.Mode {
	case "internal-ca", "acme", "tailnet-path":
	default:
		errs = append(errs, fmt.Errorf("preview.mode must be internal-ca|acme|tailnet-path, got %q", c.Preview.Mode))
	}
	c.Preview.BaseDomain = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(c.Preview.BaseDomain), "."))
	if c.Preview.Mode != "tailnet-path" && (c.Preview.BaseDomain == "" || !strings.Contains(c.Preview.BaseDomain, ".")) {
		errs = append(errs, fmt.Errorf("preview.base_domain must be a domain with at least two labels, got %q", c.Preview.BaseDomain))
	}
	if c.Preview.Mode == "acme" && (c.Preview.ACME.Email == "" || c.Preview.ACME.Provider != "cloudflare") {
		errs = append(errs, errors.New("preview.acme needs email and provider = \"cloudflare\""))
	}
	if (c.Preview.CertFile == "") != (c.Preview.KeyFile == "") {
		errs = append(errs, errors.New("preview.cert_file and preview.key_file must be set together"))
	}
	if c.Compute.MacOS.BootTimeout <= 0 {
		c.Compute.MacOS.BootTimeout = Duration(10 * 60 * 1e9)
	}
	if c.Cluster.Heartbeat <= 0 {
		c.Cluster.Heartbeat = Duration(5 * 1e9)
	}
	if c.Cluster.DownAfter < 3*c.Cluster.Heartbeat {
		c.Cluster.DownAfter = 6 * c.Cluster.Heartbeat
	}
	if c.Preview.SessionTTL <= 0 {
		c.Preview.SessionTTL = Duration(12 * 60 * 60 * 1e9)
	}
	if c.Resources.OvercommitCPU < 1 || c.Resources.OvercommitMemory < 1 {
		errs = append(errs, errors.New("resources.overcommit_* must be >= 1.0"))
	}
	if c.Compute.MacOS.DefaultCPU < 1 || c.Compute.Linux.DefaultCPU < 1 {
		errs = append(errs, errors.New("compute.*.default_cpu must be >= 1"))
	}
	for i := range c.Compute.Linux.WarmPool {
		p := &c.Compute.Linux.WarmPool[i]
		if p.CPU == 0 {
			p.CPU = c.Compute.Linux.DefaultCPU
		}
		if p.Memory == 0 {
			p.Memory = c.Compute.Linux.DefaultMemory
		}
		switch {
		case strings.TrimSpace(p.Image) == "":
			errs = append(errs, fmt.Errorf("compute.linux.warm_pool[%d]: image is required", i))
		case p.CPU < 1 || p.Memory < 128*MiB:
			errs = append(errs, fmt.Errorf("compute.linux.warm_pool[%d]: cpu must be >= 1 and memory >= 128MiB", i))
		case p.Size < 0:
			errs = append(errs, fmt.Errorf("compute.linux.warm_pool[%d]: size must be >= 0", i))
		}
	}
	for _, r := range c.Storage.AllowedMountRoots {
		if !filepath.IsAbs(r) {
			errs = append(errs, fmt.Errorf("storage.allowed_mount_roots entry %q must be absolute", r))
		}
	}
	return errors.Join(errs...)
}

// EffectiveMemoryReserve returns max(configured reserve, 20% of total host memory).
func (c *Config) EffectiveMemoryReserve(hostTotal uint64) uint64 {
	r := uint64(c.Resources.MemoryReserve)
	if fifth := hostTotal / 5; fifth > r {
		r = fifth
	}
	return r
}

// KeepBlobs resolves the images.keep_blobs auto setting against a volume size.
func (c *Config) KeepBlobs(volumeSize uint64) bool {
	if c.Images.KeepBlobs != nil {
		return *c.Images.KeepBlobs
	}
	return volumeSize >= 500e9
}

// Encode renders the configuration as TOML.
// DaemonPIDFile is where tupacd records its process ID. It lives in the runtime directory
// so that `tupac down` finds the daemon even when the storage volume is gone.
func (c Config) DaemonPIDFile() string { return filepath.Join(c.Server.RuntimeDir, "tupacd.pid") }

func (c Config) Encode() ([]byte, error) {
	var sb strings.Builder
	if err := toml.NewEncoder(&sb).Encode(c); err != nil {
		return nil, err
	}
	return []byte(sb.String()), nil
}
