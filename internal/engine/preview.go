package engine

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	agentv1 "github.com/swissmarley/tupac/api/gen/agent/v1"
	"github.com/swissmarley/tupac/internal/ids"
	"github.com/swissmarley/tupac/internal/sandbox"
	"github.com/swissmarley/tupac/internal/state"
)

// PreviewStore persists previews (implemented by SQLiteStore).
type PreviewStore interface {
	SavePreview(*sandbox.Preview) error
	GetPreview(id string) (*sandbox.Preview, error)
	ListPreviews(sandboxID string) ([]*sandbox.Preview, error)
	DeletePreviews(sandboxID, id string) error
}

var errNoPreviews = &sandbox.Problem{Type: "feature/unsupported", Title: "Previews unsupported", Status: 501,
	Detail: "previews need the daemon's state store and network.mode = \"netstack\""}

// GuestDialer opens TCP connections to a guest port from inside its virtual network.
type GuestDialer interface {
	DialGuest(ctx context.Context, id string, port uint16) (net.Conn, error)
}

var previewBase atomic.Pointer[string]

// SetPreviewBase overrides preview.base_domain at runtime (tailnet-path mode learns the
// node's MagicDNS name only once Tailscale is up).
func (e *Engine) SetPreviewBase(base string) { previewBase.Store(&base) }

// PreviewHostname returns the hostname and URL of a sandbox port's preview.
func (e *Engine) PreviewHostname(sandboxID string, port int) (host, url string) {
	p := e.Cfg.Preview
	if b := previewBase.Load(); b != nil {
		p.BaseDomain = *b
	}
	urlPort := p.URLPort
	if urlPort == 0 {
		urlPort = 443
		if e.Cfg.Tailscale.Mode == "off" {
			for _, l := range p.Listen {
				if !strings.HasPrefix(l, "tailscale:") {
					if _, ps, err := net.SplitHostPort(l); err == nil {
						urlPort, _ = strconv.Atoi(ps)
					}
					break
				}
			}
		}
	}
	suffix := ""
	if urlPort != 443 {
		suffix = ":" + strconv.Itoa(urlPort)
	}
	if p.Mode == "tailnet-path" {
		host = p.BaseDomain // the node's MagicDNS name
		return host, fmt.Sprintf("https://%s%s/preview/%s/%d/", host, suffix, sandboxID, port)
	}
	host = fmt.Sprintf("%d-%s.%s", port, sandboxID, p.BaseDomain)
	return host, "https://" + host + suffix + "/"
}

func (e *Engine) previews() (PreviewStore, error) {
	ps, ok := e.Store.(PreviewStore)
	if !ok || e.Cfg.Network.Mode == "nat" {
		return nil, errNoPreviews
	}
	return ps, nil
}

// CreatePreview exposes a guest port through the preview proxy.
func (e *Engine) CreatePreview(idOrName string, spec sandbox.PreviewSpec) (*sandbox.Preview, error) {
	ps, err := e.previews()
	if err != nil {
		return nil, err
	}
	sb, err := e.Get(idOrName)
	if err != nil {
		return nil, err
	}
	if sb.State == sandbox.Destroyed || sb.State == sandbox.Destroying {
		return nil, sandbox.ErrState(fmt.Errorf("sandbox %s is %s", sb.ID, sb.State))
	}
	if spec.Access == "" {
		spec.Access = sandbox.AccessPrivate
	}
	if err := spec.Validate(); err != nil {
		return nil, sandbox.ErrInvalid(err)
	}
	p := &sandbox.Preview{ID: ids.New(ids.Preview), SandboxID: sb.ID, Port: spec.Port, Access: spec.Access, CreatedAt: e.Now().UTC()}
	p.Hostname, p.URL = e.PreviewHostname(sb.ID, p.Port)
	if err := ps.SavePreview(p); err != nil {
		if errors.Is(err, state.ErrConflict) {
			return nil, &sandbox.Problem{Type: "preview/exists", Title: "Preview exists", Status: 409, Detail: err.Error()}
		}
		return nil, err
	}
	e.emit("preview.created", sb.ID, p)
	return p, nil
}

// ListPreviews lists a sandbox's previews ("" = all sandboxes).
func (e *Engine) ListPreviews(idOrName string) ([]*sandbox.Preview, error) {
	ps, err := e.previews()
	if err != nil {
		return nil, err
	}
	id := ""
	if idOrName != "" {
		sb, err := e.Get(idOrName)
		if err != nil {
			return nil, err
		}
		id = sb.ID
	}
	out, err := ps.ListPreviews(id)
	for _, p := range out { // hostnames follow the current configuration
		p.Hostname, p.URL = e.PreviewHostname(p.SandboxID, p.Port)
	}
	return out, err
}

// FindPreview returns the preview of a sandbox port; port 0 selects the primary preview
// (the lowest port).
func (e *Engine) FindPreview(sandboxID string, port int) (*sandbox.Preview, error) {
	ps, err := e.previews()
	if err != nil {
		return nil, err
	}
	all, err := ps.ListPreviews(sandboxID)
	if err != nil {
		return nil, err
	}
	for _, p := range all {
		if port == 0 || p.Port == port {
			p.Hostname, p.URL = e.PreviewHostname(p.SandboxID, p.Port)
			return p, nil
		}
	}
	return nil, sandbox.ErrNotFound("preview", fmt.Sprintf("%s port %d", sandboxID, port))
}

// DeletePreview removes one preview.
func (e *Engine) DeletePreview(idOrName, previewID string) error {
	ps, err := e.previews()
	if err != nil {
		return err
	}
	sb, err := e.Get(idOrName)
	if err != nil {
		return err
	}
	p, err := ps.GetPreview(previewID)
	if err != nil || p.SandboxID != sb.ID {
		return sandbox.ErrNotFound("preview", previewID)
	}
	if err := ps.DeletePreviews(sb.ID, previewID); err != nil {
		return err
	}
	e.emit("preview.deleted", sb.ID, p)
	return nil
}

func (e *Engine) createSpecPreviews(sb *sandbox.Sandbox) {
	for _, ps := range sb.Spec.Previews {
		if _, err := e.CreatePreview(sb.ID, ps); err != nil {
			e.Log.Warn("create preview", "sandbox", sb.ID, "port", ps.Port, "err", err)
		}
	}
}

func (e *Engine) dropPreviews(id string) {
	if ps, ok := e.Store.(PreviewStore); ok {
		_ = ps.DeletePreviews(id, "")
	}
}

// Ports lists the TCP ports listening inside a running sandbox.
func (e *Engine) Ports(ctx context.Context, idOrName string) ([]*agentv1.ListeningPort, error) {
	_, ac, err := e.agentFor(idOrName)
	if err != nil {
		return nil, err
	}
	defer ac.Close()
	resp, err := ac.API.ListPorts(ctx, &agentv1.Empty{})
	if err != nil {
		return nil, err
	}
	return resp.Ports, nil
}

var wakeMu sync.Map // sandbox ID -> *sync.Mutex: one wake at a time per sandbox

// DialGuest connects to a guest TCP port through the sandbox's virtual network. With wake,
// a sleeping or stopped sandbox is started first (lifecycle.wakeOnRequest permitting).
func (e *Engine) DialGuest(ctx context.Context, idOrName string, port int, wake bool) (net.Conn, error) {
	gd, ok := e.Network.(GuestDialer)
	if e.Network == nil || !ok {
		return nil, errNoPreviews
	}
	if port < 1 || port > 65535 {
		return nil, sandbox.ErrInvalid(fmt.Errorf("port %d out of range", port))
	}
	sb, err := e.Get(idOrName)
	if err != nil {
		return nil, err
	}
	if sb.State != sandbox.Running {
		if !wake || !sb.Spec.Lifecycle.Wakes() || (sb.State != sandbox.Sleeping && sb.State != sandbox.Stopped && sb.State != sandbox.Starting) {
			return nil, sandbox.ErrState(fmt.Errorf("sandbox %s is %s", sb.ID, sb.State))
		}
		mu, _ := wakeMu.LoadOrStore(sb.ID, &sync.Mutex{})
		mu.(*sync.Mutex).Lock()
		cur, err := e.Get(sb.ID)
		if err == nil && cur.State != sandbox.Running {
			e.Log.Info("waking sandbox for preview", "sandbox", sb.ID, "state", cur.State)
			if cur.State == sandbox.Starting {
				err = e.waitRunning(ctx, sb.ID)
			} else {
				_, err = e.Start(ctx, sb.ID)
			}
		}
		mu.(*sync.Mutex).Unlock()
		if err != nil {
			return nil, err
		}
	}
	c, err := gd.DialGuest(ctx, sb.ID, uint16(port))
	if err != nil {
		return nil, &sandbox.Problem{Type: "preview/unreachable", Title: "Guest port unreachable", Status: 502,
			Detail: fmt.Sprintf("nothing accepted a connection on port %d of %s: %v", port, sb.ID, err)}
	}
	e.noteActivity(sb.ID)
	return c, nil
}

func (e *Engine) waitRunning(ctx context.Context, id string) error {
	for {
		sb, err := e.Get(id)
		if err != nil {
			return err
		}
		switch sb.State {
		case sandbox.Running:
			return nil
		case sandbox.Starting, sandbox.Provisioning:
		default:
			return sandbox.ErrState(fmt.Errorf("sandbox %s is %s", id, sb.State))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

var lastTouch sync.Map // sandbox ID -> time.Time

// noteActivity records preview/port-forward traffic for auto-sleep (at most every 30 s).
func (e *Engine) noteActivity(id string) {
	now := e.Now()
	if v, ok := lastTouch.Load(id); ok && now.Sub(v.(time.Time)) < 30*time.Second {
		return
	}
	lastTouch.Store(id, now)
	e.touch(&sandbox.Sandbox{ID: id})
}
