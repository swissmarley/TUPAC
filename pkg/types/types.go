// Package types defines the TUPAC REST API wire format (api/openapi/tupac.v1.yaml).
// It is shared by the server, the Go SDK (pkg/client) and the CLI.
package types

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Duration is a time.Duration encoded as a Go duration string ("15m", "4h"). On input a
// plain number is accepted as seconds.
type Duration time.Duration

// MarshalJSON implements json.Marshaler.
func (d Duration) MarshalJSON() ([]byte, error) {
	if d == 0 {
		return []byte(`""`), nil
	}
	return json.Marshal(time.Duration(d).String())
}

// UnmarshalJSON implements json.Unmarshaler.
func (d *Duration) UnmarshalJSON(b []byte) error {
	s := strings.TrimSpace(string(b))
	if s == "null" || s == `""` {
		*d = 0
		return nil
	}
	if n, err := strconv.ParseFloat(s, 64); err == nil {
		*d = Duration(n * float64(time.Second))
		return nil
	}
	var str string
	if err := json.Unmarshal(b, &str); err != nil {
		return fmt.Errorf("duration: %w", err)
	}
	v, err := time.ParseDuration(str)
	if err != nil {
		return fmt.Errorf("duration %q: %w", str, err)
	}
	*d = Duration(v)
	return nil
}

// D returns the time.Duration.
func (d Duration) D() time.Duration { return time.Duration(d) }

// Resources are a sandbox's virtual hardware.
type Resources struct {
	CPU       int    `json:"cpu,omitempty"`
	MemoryMiB uint64 `json:"memoryMiB,omitempty"`
	DiskGiB   uint64 `json:"diskGiB,omitempty"`
}

// Network configures sandbox networking.
type Network struct {
	Profile string  `json:"profile,omitempty"` // isolated | internet-only | bridge
	Egress  *Egress `json:"egress,omitempty"`
}

// Egress refines a profile with rules: CIDRs ("10.1.2.0/24"), IPs, domains
// ("pypi.org", "*.github.com") optionally with ":port". Deny wins over allow; an allow list
// turns the profile into "only these". Applied live when patched.
type Egress struct {
	Allow          []string `json:"allow,omitempty"`
	Deny           []string `json:"deny,omitempty"`
	LogConnections bool     `json:"logConnections,omitempty"`
}

// PreviewSpec requests a preview of a guest port.
type PreviewSpec struct {
	Port   int    `json:"port"`
	Access string `json:"access,omitempty"` // private (default) | tailnet | public
}

// Preview is an HTTPS URL routed to a guest port.
type Preview struct {
	ID        string    `json:"id"`
	SandboxID string    `json:"sandboxId"`
	Port      int       `json:"port"`
	Access    string    `json:"access"`
	Hostname  string    `json:"hostname"`
	URL       string    `json:"url"`
	CreatedAt time.Time `json:"createdAt"`
}

// PreviewList lists previews.
type PreviewList struct {
	Items []Preview `json:"items"`
}

// PreviewLink is a one-time login link that opens a private preview in a browser.
type PreviewLink struct {
	URL       string    `json:"url"`
	ExpiresAt time.Time `json:"expiresAt"`
}

// ListeningPort is a TCP port listening inside a sandbox.
type ListeningPort struct {
	Port     int    `json:"port"`
	Address  string `json:"address"`
	Protocol string `json:"protocol"`
	PID      int    `json:"pid,omitempty"`
	Process  string `json:"process,omitempty"`
	// Reachable: bound to a non-loopback address, so a preview can reach it.
	Reachable bool `json:"reachable"`
	// Preview is the URL of this port's preview, if one exists.
	Preview string `json:"preview,omitempty"`
}

// PortList lists listening ports.
type PortList struct {
	Items []ListeningPort `json:"items"`
}

// Mount is a virtio-fs share.
type Mount struct {
	Volume   string `json:"volume,omitempty"`
	HostPath string `json:"hostPath,omitempty"`
	Target   string `json:"target"`
	ReadOnly bool   `json:"readOnly,omitempty"`
}

// Lifecycle configures expiry and sleeping.
type Lifecycle struct {
	TTL            Duration `json:"ttl,omitempty"`
	AutoSleepAfter Duration `json:"autoSleepAfter,omitempty"`
	RestartPolicy  string   `json:"restartPolicy,omitempty"`
	// WakeOnRequest (default true): preview traffic starts a sleeping/stopped sandbox.
	WakeOnRequest *bool `json:"wakeOnRequest,omitempty"`
}

// Scheduling configures capacity behaviour.
type Scheduling struct {
	OnCapacity   string   `json:"onCapacity,omitempty"` // reject | queue
	QueueTimeout Duration `json:"queueTimeout,omitempty"`
	Priority     int      `json:"priority,omitempty"`
	// Node pins the sandbox to a cluster node (ID or name).
	Node string `json:"node,omitempty"`
}

// Source selects what the sandbox disk is created from.
type Source struct {
	Snapshot string `json:"snapshot,omitempty"`
}

// CreateSandboxRequest is the body of POST /v1/sandboxes.
type CreateSandboxRequest struct {
	Name       string            `json:"name,omitempty"`
	Image      string            `json:"image,omitempty"`
	OS         string            `json:"os,omitempty"`
	Resources  Resources         `json:"resources,omitempty"`
	Network    Network           `json:"network,omitempty"`
	Mounts     []Mount           `json:"mounts,omitempty"`
	Toolchains []string          `json:"toolchains,omitempty"`
	Env        map[string]string `json:"env,omitempty"`
	Lifecycle  Lifecycle         `json:"lifecycle,omitempty"`
	Scheduling Scheduling        `json:"scheduling,omitempty"`
	Labels     map[string]string `json:"labels,omitempty"`
	Rosetta    bool              `json:"rosetta,omitempty"`
	Source     *Source           `json:"source,omitempty"`
	Previews   []PreviewSpec     `json:"previews,omitempty"`
}

// Sandbox is a sandbox as returned by the API. Environment values are never returned
// (they may hold secrets); only their names are.
type Sandbox struct {
	ID             string            `json:"id"`
	Name           string            `json:"name,omitempty"`
	OS             string            `json:"os"`
	State          string            `json:"state"`
	StateReason    string            `json:"stateReason,omitempty"`
	DesiredState   string            `json:"desiredState,omitempty"`
	Image          string            `json:"image"`
	Resources      Resources         `json:"resources"`
	Network        Network           `json:"network"`
	Mounts         []Mount           `json:"mounts,omitempty"`
	Toolchains     []string          `json:"toolchains,omitempty"`
	EnvKeys        []string          `json:"envKeys,omitempty"`
	Lifecycle      Lifecycle         `json:"lifecycle"`
	Scheduling     Scheduling        `json:"scheduling"`
	Labels         map[string]string `json:"labels,omitempty"`
	Rosetta        bool              `json:"rosetta,omitempty"`
	Source         *Source           `json:"source,omitempty"`
	GuestIP        string            `json:"guestIP,omitempty"`
	NodeID         string            `json:"nodeId,omitempty"`
	QueuePosition  int               `json:"queuePosition,omitempty"`
	CreatedAt      time.Time         `json:"createdAt"`
	UpdatedAt      time.Time         `json:"updatedAt"`
	ExpiresAt      *time.Time        `json:"expiresAt,omitempty"`
	LastActivityAt *time.Time        `json:"lastActivityAt,omitempty"`
	StartedAt      *time.Time        `json:"startedAt,omitempty"`
	// Restarts is set once the restart policy has acted on the sandbox.
	Restarts *RestartStatus `json:"restarts,omitempty"`
}

// RestartStatus reports automatic restarts (lifecycle.restartPolicy).
type RestartStatus struct {
	Count int `json:"count"`
	// NextAt is when the next automatic restart is due.
	NextAt *time.Time `json:"nextAt,omitempty"`
	// LastError is why the last automatic restart failed, if it did.
	LastError string `json:"lastError,omitempty"`
}

// SandboxList is a page of sandboxes.
type SandboxList struct {
	Items      []Sandbox `json:"items"`
	NextCursor string    `json:"nextCursor,omitempty"`
}

// PatchSandboxRequest is the body of PATCH /v1/sandboxes/{id}. Label values set to "" are
// removed.
type PatchSandboxRequest struct {
	Labels    map[string]string `json:"labels,omitempty"`
	Lifecycle *LifecyclePatch   `json:"lifecycle,omitempty"`
	// Network.Egress replaces the egress rules (applied live); the profile cannot change.
	Network *NetworkPatch `json:"network,omitempty"`
}

// LifecyclePatch updates lifecycle settings; nil fields are unchanged.
type LifecyclePatch struct {
	TTL            *Duration `json:"ttl,omitempty"`
	AutoSleepAfter *Duration `json:"autoSleepAfter,omitempty"`
	WakeOnRequest  *bool     `json:"wakeOnRequest,omitempty"`
}

// NetworkPatch updates network settings.
type NetworkPatch struct {
	Egress *Egress `json:"egress,omitempty"`
}

// ExecRequest is the body of POST /v1/sandboxes/{id}/exec.
type ExecRequest struct {
	// Cmd is an argv; alternatively Command is run through /bin/sh -lc.
	Cmd     []string          `json:"cmd,omitempty"`
	Command string            `json:"command,omitempty"`
	Cwd     string            `json:"cwd,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
	User    string            `json:"user,omitempty"`
	Timeout Duration          `json:"timeout,omitempty"`
	Stdin   string            `json:"stdin,omitempty"`
	// StdinBase64 carries binary stdin.
	StdinBase64 string `json:"stdinBase64,omitempty"`
	TTY         bool   `json:"tty,omitempty"`
}

// ExecResult is the synchronous exec response.
type ExecResult struct {
	ExitCode   int    `json:"exitCode"`
	Signal     int    `json:"signal,omitempty"`
	TimedOut   bool   `json:"timedOut,omitempty"`
	Stdout     string `json:"stdout"`
	Stderr     string `json:"stderr"`
	Encoding   string `json:"encoding,omitempty"` // "base64" when output is not valid UTF-8
	Truncated  bool   `json:"truncated,omitempty"`
	DurationMs int64  `json:"durationMs"`
}

// ExecFrame is one line of an application/x-ndjson exec stream.
type ExecFrame struct {
	Type     string `json:"type"`           // stdout | stderr | exit | error
	Data     string `json:"data,omitempty"` // base64 for stdout/stderr
	ExitCode int    `json:"exitCode,omitempty"`
	Signal   int    `json:"signal,omitempty"`
	TimedOut bool   `json:"timedOut,omitempty"`
	Message  string `json:"message,omitempty"`
}

// WebSocket exec channels (first byte of each binary message).
const (
	ChanStdin   byte = 0
	ChanStdout  byte = 1
	ChanStderr  byte = 2
	ChanControl byte = 3
)

// ControlMessage is a JSON control message on ChanControl.
type ControlMessage struct {
	Type     string `json:"type"` // client: resize | signal | eof ; server: exit | error
	Rows     uint32 `json:"rows,omitempty"`
	Cols     uint32 `json:"cols,omitempty"`
	Signal   int    `json:"signal,omitempty"`
	ExitCode int    `json:"exitCode,omitempty"`
	TimedOut bool   `json:"timedOut,omitempty"`
	Message  string `json:"message,omitempty"`
}

// StartProcessRequest is the body of POST /v1/sandboxes/{id}/processes.
type StartProcessRequest struct {
	Command string            `json:"command"`
	Cwd     string            `json:"cwd,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
	User    string            `json:"user,omitempty"`
}

// Process is a background process in a sandbox.
type Process struct {
	ID       string `json:"id"`
	PID      int    `json:"pid"`
	Command  string `json:"command,omitempty"`
	Running  bool   `json:"running"`
	ExitCode *int   `json:"exitCode,omitempty"`
}

// FileInfo describes a file in a sandbox.
type FileInfo struct {
	Name       string    `json:"name"`
	Path       string    `json:"path"`
	Size       int64     `json:"size"`
	Mode       string    `json:"mode"` // octal permission bits, e.g. "0644"
	ModTime    time.Time `json:"modTime"`
	IsDir      bool      `json:"isDir"`
	IsSymlink  bool      `json:"isSymlink,omitempty"`
	LinkTarget string    `json:"linkTarget,omitempty"`
}

// DirListing is the response for GET /files on a directory.
type DirListing struct {
	Path      string     `json:"path"`
	Entries   []FileInfo `json:"entries"`
	Truncated bool       `json:"truncated,omitempty"`
}

// MkdirRequest is the body of POST /files/mkdir.
type MkdirRequest struct {
	Path    string `json:"path"`
	Parents bool   `json:"parents,omitempty"`
	Mode    string `json:"mode,omitempty"`
}

// MoveRequest is the body of POST /files/move.
type MoveRequest struct {
	From      string `json:"from"`
	To        string `json:"to"`
	Overwrite bool   `json:"overwrite,omitempty"`
}

// SnapshotRequest is the body of POST /v1/sandboxes/{id}/snapshot.
type SnapshotRequest struct {
	Name          string `json:"name,omitempty"`
	IncludeMemory bool   `json:"includeMemory,omitempty"`
}

// RestoreRequest is the body of POST /v1/sandboxes/{id}/restore.
type RestoreRequest struct {
	SnapshotID string `json:"snapshotId"`
	Start      bool   `json:"start,omitempty"`
}

// Snapshot is a sandbox snapshot.
type Snapshot struct {
	ID        string    `json:"id"`
	SandboxID string    `json:"sandboxId"`
	Name      string    `json:"name,omitempty"`
	OS        string    `json:"os"`
	Image     string    `json:"image"`
	Resources Resources `json:"resources"`
	HasMemory bool      `json:"hasMemory"`
	SizeBytes uint64    `json:"sizeBytes"`
	CreatedAt time.Time `json:"createdAt"`
}

// Image is a local base image.
type Image struct {
	Ref       string     `json:"ref"`
	Digest    string     `json:"digest"`
	OS        string     `json:"os"`
	Arch      string     `json:"arch"`
	SizeBytes int64      `json:"sizeBytes"`
	PulledAt  time.Time  `json:"pulledAt"`
	LastUsed  *time.Time `json:"lastUsed,omitempty"` // last sandbox created from it
	Source    string     `json:"source,omitempty"`
}

// PullImageRequest is the body of POST /v1/images.
type PullImageRequest struct {
	Ref string `json:"ref"`
}

// SealImageRequest is the body of POST /v1/images/{id}/seal.
type SealImageRequest struct {
	As          string `json:"as"`
	SSHUser     string `json:"sshUser,omitempty"`
	SSHPassword string `json:"sshPassword,omitempty"`
}

// Operation reports an asynchronous image operation.
type Operation struct {
	ID     string `json:"id"`
	Kind   string `json:"kind"`
	Target string `json:"target"`
	Status string `json:"status"` // running | succeeded | failed
	Error  string `json:"error,omitempty"`
	Result any    `json:"result,omitempty"`
	// Progress of a running transfer (image pulls); Total is 0 when unknown.
	Progress *OperationProgress `json:"progress,omitempty"`
	// StartedAt is when the operation began.
	StartedAt time.Time `json:"startedAt"`
}

// OperationProgress reports bytes transferred by a running operation.
type OperationProgress struct {
	DoneBytes  int64 `json:"doneBytes"`
	TotalBytes int64 `json:"totalBytes,omitempty"`
}

// CreateKeyRequest is the body of POST /v1/keys.
type CreateKeyRequest struct {
	Name     string            `json:"name"`
	Scopes   []string          `json:"scopes"`
	Selector map[string]string `json:"selector,omitempty"`
	TTL      Duration          `json:"ttl,omitempty"`
}

// APIKey is an API key record. Token is only set in the create response.
type APIKey struct {
	ID         string            `json:"id"`
	Name       string            `json:"name"`
	Scopes     []string          `json:"scopes"`
	Selector   map[string]string `json:"selector,omitempty"`
	CreatedBy  string            `json:"createdBy,omitempty"`
	CreatedAt  time.Time         `json:"createdAt"`
	ExpiresAt  *time.Time        `json:"expiresAt,omitempty"`
	LastUsedAt *time.Time        `json:"lastUsedAt,omitempty"`
	RevokedAt  *time.Time        `json:"revokedAt,omitempty"`
	Token      string            `json:"token,omitempty"`
}

// Event is an entry of the event stream.
type Event struct {
	Seq     int64           `json:"seq"`
	Time    time.Time       `json:"time"`
	Type    string          `json:"type"`
	Subject string          `json:"subject,omitempty"`
	Actor   string          `json:"actor,omitempty"`
	Payload json.RawMessage `json:"payload,omitempty"`
}

// Slots describes macOS VM slot usage.
type Slots struct {
	Total   int `json:"total"`
	Used    int `json:"used"`
	Foreign int `json:"foreign"`
	Queued  int `json:"queued"`
}

// Capacity is the response of GET /v1/capacity.
type Capacity struct {
	MacOSSlots     Slots      `json:"macosSlots"`
	CPUs           int        `json:"cpus"`
	MemoryBytes    uint64     `json:"memoryBytes"`
	MemoryBudget   uint64     `json:"memoryBudget"`
	MemoryPressure string     `json:"memoryPressure"`
	DiskAvail      uint64     `json:"diskAvailBytes"`
	UsedVCPUs      int        `json:"usedVCPUs"`
	UsedMemory     uint64     `json:"usedMemoryBytes"`
	Drivers        []Driver   `json:"drivers"`
	Frozen         bool       `json:"frozen,omitempty"`
	WarmPools      []WarmPool `json:"warmPools,omitempty"`
}

// PrunedImage is an image removed by the image cache policy or by POST /v1/images/prune.
type PrunedImage struct {
	Digest string   `json:"digest"`
	Refs   []string `json:"refs,omitempty"`
	OS     string   `json:"os"`
	Bytes  uint64   `json:"bytes"`
}

// PruneImagesResponse is the response of POST /v1/images/prune.
type PruneImagesResponse struct {
	Removed    []PrunedImage `json:"removed"`
	FreedBytes uint64        `json:"freedBytes"`
}

// WarmPool reports one warm-pool class (compute.linux.warm_pool): sandboxes booted ahead of
// time and kept asleep, which a matching create takes over.
type WarmPool struct {
	Image     string `json:"image"`
	CPU       int    `json:"cpu"`
	MemoryMiB uint64 `json:"memoryMiB"`
	Size      int    `json:"size"`
	Ready     int    `json:"ready"`
}

// Driver describes a compute driver.
type Driver struct {
	Name      string `json:"name"`
	OS        string `json:"os"`
	Available bool   `json:"available"`
	Reason    string `json:"reason,omitempty"`
}

// Info is the response of GET /v1/info.
type Info struct {
	Version  string   `json:"version"`
	Commit   string   `json:"commit"`
	HostOS   string   `json:"hostOS"`
	HostArch string   `json:"hostArch"`
	Features []string `json:"features"`
	NodeID   string   `json:"nodeId"`
	Uptime   Duration `json:"uptime"`
	Caller   string   `json:"caller"`
	Scopes   []string `json:"scopes"`
}

// KillSwitchRequest is the body of POST /v1/admin/kill-switch.
type KillSwitchRequest struct {
	Mode string `json:"mode"` // freeze | stop | kill
}

// KillSwitch is the kill switch status.
type KillSwitch struct {
	Engaged   bool       `json:"engaged"`
	Mode      string     `json:"mode,omitempty"`
	EngagedAt *time.Time `json:"engagedAt,omitempty"`
	Affected  []string   `json:"affected,omitempty"`
}

// Stats are guest resource statistics.
type Stats struct {
	Load1        float64 `json:"load1"`
	Load5        float64 `json:"load5"`
	Load15       float64 `json:"load15"`
	MemTotal     uint64  `json:"memTotalBytes"`
	MemAvailable uint64  `json:"memAvailableBytes"`
	DiskTotal    uint64  `json:"diskTotalBytes"`
	DiskFree     uint64  `json:"diskFreeBytes"`
	Processes    uint32  `json:"processes"`
	UptimeSec    int64   `json:"uptimeSec"`
}

// Problem is an RFC 9457 problem details document.
type Problem struct {
	Type     string         `json:"type"`
	Title    string         `json:"title"`
	Status   int            `json:"status"`
	Detail   string         `json:"detail,omitempty"`
	Instance string         `json:"instance,omitempty"`
	Slots    *Slots         `json:"slots,omitempty"`
	Extra    map[string]any `json:"-"`
}

// Node is a cluster member (the local node included).
type Node struct {
	ID       string     `json:"id"`
	Name     string     `json:"name"`
	State    string     `json:"state"` // ready | draining | down
	Local    bool       `json:"local,omitempty"`
	APIURL   string     `json:"apiUrl,omitempty"`
	Version  string     `json:"version,omitempty"`
	Cordoned bool       `json:"cordoned,omitempty"`
	Frozen   bool       `json:"frozen,omitempty"`
	JoinedAt time.Time  `json:"joinedAt"`
	LastSeen *time.Time `json:"lastSeen,omitempty"`
	Capacity *Capacity  `json:"capacity,omitempty"`
	// Sandboxes is the number of non-destroyed sandboxes on the node.
	Sandboxes int `json:"sandboxes"`
}

// NodeList lists nodes.
type NodeList struct {
	Items []Node `json:"items"`
}

// CreateJoinTokenRequest is the body of POST /v1/nodes/join-tokens.
type CreateJoinTokenRequest struct {
	TTL Duration `json:"ttl,omitempty"` // default 1h
}

// JoinToken is a one-time token for `tupac node join`. It embeds the controller's cluster
// endpoints and the cluster CA fingerprint, so it is all a new worker needs.
type JoinToken struct {
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expiresAt"`
	Command   string    `json:"command"`
}

// DrainRequest is the body of POST /v1/nodes/{id}/drain.
type DrainRequest struct {
	// Sleep also puts the node's running sandboxes to sleep.
	Sleep bool `json:"sleep,omitempty"`
}

// UISession is a one-time dashboard login (POST /v1/ui/sessions). Open
// <API base URL> + Path in a browser within two minutes.
type UISession struct {
	Token     string    `json:"token"`
	Path      string    `json:"path"`
	ExpiresAt time.Time `json:"expiresAt"`
}

// UILoginRequest exchanges a one-time token or an API key for a dashboard session cookie.
type UILoginRequest struct {
	Token  string `json:"token,omitempty"`
	APIKey string `json:"apiKey,omitempty"`
}

// Whoami describes the caller of the dashboard.
type Whoami struct {
	Name     string            `json:"name"`
	Scopes   []string          `json:"scopes"`
	Selector map[string]string `json:"selector,omitempty"`
}
