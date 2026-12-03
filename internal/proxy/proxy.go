// Package proxy is the preview proxy (RFC 0001 §5.3, §8.4): it routes
// https://{port}-{sandboxId}.{baseDomain} (or /preview/{id}/{port}/ in tailnet-path mode) to
// the guest port through the sandbox's own virtual network — no host port is ever opened —
// enforcing the preview's access mode and waking sleeping sandboxes on demand.
package proxy

import (
	"context"
	"errors"
	"fmt"
	"html"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/swissmarley/tupac/internal/auth"
	"github.com/swissmarley/tupac/internal/sandbox"
	"github.com/swissmarley/tupac/internal/tailscale"
)

// Backend is what the proxy needs from the engine.
type Backend interface {
	Get(idOrName string) (*sandbox.Sandbox, error)
	FindPreview(sandboxID string, port int) (*sandbox.Preview, error)
	DialGuest(ctx context.Context, idOrName string, port int, wake bool) (net.Conn, error)
}

// Server is the preview proxy handler.
type Server struct {
	Backend Backend
	// Verify checks an API key (nil: bearer auth disabled).
	Verify func(token string) (*auth.Principal, error)
	// WhoIs identifies tailnet callers (nil without Tailscale).
	WhoIs func(ctx context.Context, remoteAddr string) (*tailscale.Identity, error)
	// Identities maps tailnet logins/tags to scopes.
	Identities map[string][]string
	Mode       string // internal-ca | acme | tailnet-path
	BaseDomain string
	SessionTTL time.Duration
	Log        *slog.Logger
	Now        func() time.Time

	sig *signer
	rp  *httputil.ReverseProxy
}

// LinkTTL is how long a one-time preview login link stays valid.
const LinkTTL = 5 * time.Minute

const (
	loginPath    = "/__tupac/login"
	hostCookie   = "__Host-tupac_preview"
	pathCookiePf = "tupac_preview_"
)

// New builds a proxy; keyPath holds its signing key (created on first use).
func New(b Backend, keyPath string, log *slog.Logger) (*Server, error) {
	key, err := loadKey(keyPath)
	if err != nil {
		return nil, err
	}
	s := &Server{Backend: b, Log: log, Now: time.Now, SessionTTL: 12 * time.Hour, Mode: "internal-ca", sig: &signer{key: key}}
	tr := &http.Transport{
		DialContext:           s.dialTarget,
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       90 * time.Second,
		ExpectContinueTimeout: time.Second,
		ForceAttemptHTTP2:     false, // guests speak HTTP/1.1 (h2c is not negotiated)
	}
	s.rp = &httputil.ReverseProxy{
		Transport:     tr,
		FlushInterval: -1,                              // stream (SSE, long polls) immediately
		Rewrite:       func(*httputil.ProxyRequest) {}, // replaced per request in serveTarget
		ErrorHandler:  s.proxyError,
	}
	return s, nil
}

type target struct {
	sandboxID string
	port      int
	prefix    string // tailnet-path prefix, "" in host mode
}

var (
	hostLabel = regexp.MustCompile(`^(?:([0-9]{1,5})-)?(sbx-[a-z0-9]{6,32})$`)
	pathRoute = regexp.MustCompile(`^/preview/(sbx-[a-z0-9]{6,32})/([0-9]{1,5})(/.*)?$`)
)

// ParseHost maps a preview hostname to (sandbox, port); port 0 = primary preview.
func ParseHost(host, base string) (string, int, bool) {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	label, ok := strings.CutSuffix(host, "."+base)
	if !ok || strings.Contains(label, ".") {
		return "", 0, false
	}
	m := hostLabel.FindStringSubmatch(label)
	if m == nil {
		return "", 0, false
	}
	port := 0
	if m[1] != "" {
		p, err := strconv.Atoi(m[1])
		if err != nil || p < 1 || p > 65535 {
			return "", 0, false
		}
		port = p
	}
	return m[2], port, true
}

func (s *Server) route(r *http.Request) (target, bool) {
	if id, port, ok := ParseHost(r.Host, s.BaseDomain); ok && s.Mode != "tailnet-path" {
		return target{sandboxID: id, port: port}, true
	}
	if m := pathRoute.FindStringSubmatch(r.URL.Path); m != nil {
		p, err := strconv.Atoi(m[2])
		if err == nil && p >= 1 && p <= 65535 {
			return target{sandboxID: m[1], port: p, prefix: "/preview/" + m[1] + "/" + m[2]}, true
		}
	}
	return target{}, false
}

// ServeHTTP implements http.Handler.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	t, ok := s.route(r)
	if !ok {
		s.page(w, http.StatusNotFound, "No preview here", "This host is not a TUPAC preview URL.")
		return
	}
	p, err := s.Backend.FindPreview(t.sandboxID, t.port)
	if err != nil {
		s.page(w, http.StatusNotFound, "Preview not found", "There is no preview for this sandbox port. Create one with `tupac sandbox preview create`.")
		return
	}
	t.port = p.Port
	path := strings.TrimPrefix(r.URL.Path, t.prefix)
	if path == "" && t.prefix != "" {
		http.Redirect(w, r, t.prefix+"/", http.StatusFound)
		return
	}
	if path == loginPath {
		s.login(w, r, t)
		return
	}
	if !s.allowed(r, t, p) {
		s.page(w, http.StatusUnauthorized, "Sign-in required",
			"This preview is private. Open it with `tupac sandbox preview open "+t.sandboxID+" "+strconv.Itoa(t.port)+
				"`, or send an API key with sandbox:read as `Authorization: Bearer …`.")
		return
	}
	s.serveTarget(w, r, t)
}

func (s *Server) cookieName(t target) string {
	if t.prefix != "" {
		return pathCookiePf + t.sandboxID + "_" + strconv.Itoa(t.port)
	}
	return hostCookie
}

func (s *Server) login(w http.ResponseWriter, r *http.Request, t target) {
	subject, err := s.sig.redeem(r.URL.Query().Get("t"), t.sandboxID, t.port, s.Now())
	if err != nil {
		s.page(w, http.StatusUnauthorized, "Link expired", "This preview link is invalid, expired or was already used: "+err.Error()+". Ask for a new one.")
		return
	}
	exp := s.Now().Add(s.SessionTTL)
	path := "/"
	if t.prefix != "" {
		path = t.prefix + "/"
	}
	http.SetCookie(w, &http.Cookie{
		Name: s.cookieName(t), Value: s.sig.session(t.sandboxID, t.port, subject, exp),
		Path: path, Expires: exp, Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode,
	})
	next := r.URL.Query().Get("next")
	if !strings.HasPrefix(next, "/") || strings.HasPrefix(next, "//") {
		next = path
	}
	s.Log.Info("preview session started", "sandbox", t.sandboxID, "port", t.port, "subject", subject)
	http.Redirect(w, r, next, http.StatusFound)
}

// Link returns a one-time login URL for a preview, valid for LinkTTL.
func (s *Server) Link(p *sandbox.Preview, subject string) string {
	tok := s.sig.link(p.SandboxID, p.Port, subject, s.Now().Add(LinkTTL))
	u := strings.TrimSuffix(p.URL, "/") + loginPath + "?t=" + url.QueryEscape(tok)
	return u
}

func remoteAddr(r *http.Request) netip.Addr {
	ap, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return netip.Addr{}
	}
	return ap.Addr().Unmap()
}

func (s *Server) allowed(r *http.Request, t target, p *sandbox.Preview) bool {
	switch p.Access {
	case sandbox.AccessPublic:
		return true
	case sandbox.AccessTailnet:
		if a := remoteAddr(r); a.IsLoopback() || tailscale.IsTailnetAddr(a) {
			return true
		}
	}
	if c, err := r.Cookie(s.cookieName(t)); err == nil && s.sig.checkSession(c.Value, t.sandboxID, t.port, s.Now()) {
		return true
	}
	sb, err := s.Backend.Get(t.sandboxID)
	if err != nil {
		return false
	}
	if tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok && s.Verify != nil {
		if pr, err := s.Verify(strings.TrimSpace(tok)); err == nil && pr.Has(auth.ScopeSandboxRead) && pr.CanAccess(sb.Spec.Labels) {
			return true
		}
	}
	if s.WhoIs != nil && tailscale.IsTailnetAddr(remoteAddr(r)) {
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		defer cancel()
		if id, err := s.WhoIs(ctx, r.RemoteAddr); err == nil {
			for _, k := range id.Keys() {
				for _, sc := range s.Identities[k] {
					if sc == auth.ScopeSandboxRead || sc == auth.ScopeAdmin {
						return true
					}
				}
			}
		}
	}
	return false
}

// dialTarget opens the guest connection; the URL host encodes the target so the transport
// pools connections per sandbox port: "<port>.<sandboxID>.guest".
func (s *Server) dialTarget(ctx context.Context, _, addr string) (net.Conn, error) {
	host, _, _ := net.SplitHostPort(addr)
	portS, rest, _ := strings.Cut(host, ".")
	id := strings.TrimSuffix(rest, ".guest")
	port, err := strconv.Atoi(portS)
	if err != nil {
		return nil, fmt.Errorf("proxy: bad target %q", addr)
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute) // includes waking a sleeping VM
	defer cancel()
	return s.Backend.DialGuest(ctx, id, port, true)
}

func (s *Server) serveTarget(w http.ResponseWriter, r *http.Request, t target) {
	prefix, cookie := t.prefix, s.cookieName(t)
	clientHost := r.Host
	rp := *s.rp
	rp.Rewrite = func(pr *httputil.ProxyRequest) {
		pr.Out.URL.Scheme = "http"
		pr.Out.URL.Host = fmt.Sprintf("%d.%s.guest", t.port, t.sandboxID)
		if prefix != "" {
			pr.Out.URL.Path = strings.TrimPrefix(pr.In.URL.Path, prefix)
			pr.Out.URL.RawPath = ""
			pr.Out.Header.Set("X-Forwarded-Prefix", prefix)
		}
		pr.Out.Host = clientHost // apps see the public hostname (CORS, redirects)
		pr.SetXForwarded()
		pr.Out.Header.Set("X-Forwarded-Proto", "https")
		// Never hand TUPAC credentials to the (untrusted) guest.
		pr.Out.Header.Del("Authorization")
		stripCookie(pr.Out.Header, cookie)
	}
	rp.ModifyResponse = func(resp *http.Response) error {
		resp.Header.Set("X-Tupac-Sandbox", t.sandboxID)
		if prefix != "" {
			if loc := resp.Header.Get("Location"); strings.HasPrefix(loc, "/") && !strings.HasPrefix(loc, "//") {
				resp.Header.Set("Location", prefix+loc)
			}
		}
		return nil
	}
	rp.ServeHTTP(w, r)
}

func stripCookie(h http.Header, name string) {
	cs := h.Values("Cookie")
	h.Del("Cookie")
	for _, line := range cs {
		var keep []string
		for _, part := range strings.Split(line, ";") {
			if k, _, _ := strings.Cut(strings.TrimSpace(part), "="); k != name && k != "" {
				keep = append(keep, strings.TrimSpace(part))
			}
		}
		if len(keep) > 0 {
			h.Add("Cookie", strings.Join(keep, "; "))
		}
	}
}

func (s *Server) proxyError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, context.Canceled) {
		return
	}
	if p, ok := sandbox.AsProblem(err); ok {
		status := p.Status
		if p.Type == sandbox.ProblemTransition || strings.HasPrefix(p.Type, "capacity/") {
			status = http.StatusServiceUnavailable
		}
		s.page(w, status, p.Title, p.Detail)
		return
	}
	s.Log.Warn("preview proxy error", "host", r.Host, "err", err)
	s.page(w, http.StatusBadGateway, "Sandbox not responding", err.Error())
}

func (s *Server) page(w http.ResponseWriter, status int, title, msg string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	fmt.Fprintf(w, `<!doctype html><meta charset="utf-8"><meta name="viewport" content="width=device-width"><title>%s · TUPAC</title>
<style>body{font:16px/1.5 -apple-system,system-ui,sans-serif;max-width:40rem;margin:4rem auto;padding:0 1rem;color:#222}
@media(prefers-color-scheme:dark){body{background:#111;color:#ddd}}code{font-size:.9em}</style>
<h1>%s</h1><p>%s</p><p><small>TUPAC preview proxy · %d</small></p>`, html.EscapeString(title), html.EscapeString(title), html.EscapeString(msg), status)
}

// Configure applies configuration-derived settings.
func (s *Server) Configure(mode, base string, sessionTTL time.Duration) {
	s.Mode, s.BaseDomain = mode, strings.ToLower(base)
	if sessionTTL > 0 {
		s.SessionTTL = sessionTTL
	}
}
