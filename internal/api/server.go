// Package api implements the TUPAC REST/WebSocket/SSE API (api/openapi/tupac.v1.yaml).
package api

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"

	"github.com/swissmarley/tupac/internal/auth"
	"github.com/swissmarley/tupac/internal/config"
	"github.com/swissmarley/tupac/internal/engine"
	"github.com/swissmarley/tupac/internal/events"
	"github.com/swissmarley/tupac/internal/image"
	"github.com/swissmarley/tupac/internal/sandbox"
	"github.com/swissmarley/tupac/internal/state"
	"github.com/swissmarley/tupac/internal/tailscale"
)

// IdemStore persists idempotency records (implemented by state.SQLiteStore).
type IdemStore interface {
	GetIdem(principal, key string) (state.IdemRecord, bool, error)
	PutIdem(principal, key string, r state.IdemRecord) error
}

// Server serves the API.
type Server struct {
	Engine  *engine.Engine
	Auth    *auth.Service
	Bus     *events.Bus
	Idem    IdemStore
	Cfg     config.Config
	Log     *slog.Logger
	Started time.Time
	// RateLimit is requests per second per principal (burst 4x); 0 disables limiting.
	RateLimit float64
	// Previews issues one-time preview login links (nil: preview links unavailable).
	Previews PreviewLinker
	// CACert returns the internal CA certificate (nil unless preview.mode = internal-ca).
	CACert func() []byte
	// Sessions issues dashboard sessions (nil: dashboard login disabled).
	Sessions *auth.Sessions
	// NodeID is this node's cluster identity when it is a worker ("" otherwise).
	NodeID string
	// Cluster routes requests for sandboxes on other nodes (nil: single node or worker).
	Cluster ClusterRouter
	// WhoIs maps tailnet callers without an API key to scopes (cfg tailscale.identities).
	WhoIs func(ctx context.Context, remoteAddr string) (*tailscale.Identity, error)

	mux      *http.ServeMux
	routes   []Route
	limiters sync.Map // principal ID -> *rate.Limiter
	ops      sync.Map // operation ID -> *operation
	idemMu   sync.Map // principal|key -> *sync.Mutex
}

// Route is a registered endpoint (used by the OpenAPI conformance test).
type Route struct {
	Method, Path, Scope string
}

type handlerFunc func(w http.ResponseWriter, r *http.Request, p *auth.Principal) error

// New builds a server and registers every route.
func New(e *engine.Engine, a *auth.Service, bus *events.Bus, idem IdemStore, cfg config.Config, log *slog.Logger) *Server {
	s := &Server{Engine: e, Auth: a, Bus: bus, Idem: idem, Cfg: cfg, Log: log, Started: time.Now(), RateLimit: cfg.Server.RateLimit, mux: http.NewServeMux()}
	s.registerRoutes()
	return s
}

// Routes returns every registered route.
func (s *Server) Routes() []Route { return append([]Route(nil), s.routes...) }

// handle registers pattern ("METHOD /path") requiring scope ("" = any authenticated caller,
// "-" = no authentication).
func (s *Server) handle(method, path, scope string, h handlerFunc) {
	s.routes = append(s.routes, Route{Method: method, Path: path, Scope: scope})
	s.mux.HandleFunc(method+" "+path, func(w http.ResponseWriter, r *http.Request) {
		var p *auth.Principal
		if scope != "-" {
			p = auth.FromContext(r.Context())
			if p == nil {
				s.problem(w, r, &sandbox.Problem{Type: "auth/unauthenticated", Title: "Authentication required", Status: 401,
					Detail: "send Authorization: Bearer <api key>, or use the local Unix socket"})
				return
			}
			if scope != "" && !p.Has(scope) {
				s.problem(w, r, &sandbox.Problem{Type: "auth/forbidden", Title: "Missing scope", Status: 403, Detail: "this request requires scope " + scope})
				return
			}
			if !s.allow(p) {
				w.Header().Set("Retry-After", "1")
				s.problem(w, r, &sandbox.Problem{Type: "rate-limit/exceeded", Title: "Rate limit exceeded", Status: 429, Detail: "slow down"})
				return
			}
		}
		if p != nil && s.routeRemote(w, r, p, path) {
			return
		}
		if err := h(w, r, p); err != nil {
			s.problem(w, r, err)
		}
	})
}

func (s *Server) allow(p *auth.Principal) bool {
	if s.RateLimit <= 0 || p.Local {
		return true
	}
	v, _ := s.limiters.LoadOrStore(p.ID(), rate.NewLimiter(rate.Limit(s.RateLimit), int(s.RateLimit*4)))
	return v.(*rate.Limiter).Allow()
}

type ctxPeer struct{}

// ConnContext records the Unix-socket peer uid of each connection (http.Server.ConnContext).
func ConnContext(ctx context.Context, c net.Conn) context.Context {
	if uid, ok := auth.PeerUID(c); ok {
		return context.WithValue(ctx, ctxPeer{}, uid)
	}
	return ctx
}

// Handler returns the full middleware chain.
func (s *Server) Handler() http.Handler {
	return s.withRecovery(s.withRequestID(s.withLogging(s.withAuth(s.mux))))
}

func (s *Server) withRequestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get("X-Request-Id")
		if id == "" || len(id) > 128 {
			var b [8]byte
			_, _ = rand.Read(b[:])
			id = hex.EncodeToString(b[:])
		}
		w.Header().Set("X-Request-Id", id)
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxReqID{}, id)))
	})
}

type ctxReqID struct{}

func requestID(r *http.Request) string { id, _ := r.Context().Value(ctxReqID{}).(string); return id }

type statusRecorder struct {
	http.ResponseWriter
	status int
	bytes  int64
}

func (r *statusRecorder) WriteHeader(code int) {
	if r.status == 0 {
		r.status = code
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Write(b []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	n, err := r.ResponseWriter.Write(b)
	r.bytes += int64(n)
	return n, err
}

// Flush supports streaming responses through the recorder.
func (r *statusRecorder) Flush() {
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

// Hijack supports WebSocket upgrades through the recorder.
func (r *statusRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	hj, ok := r.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, errors.New("hijacking not supported")
	}
	if r.status == 0 {
		r.status = http.StatusSwitchingProtocols
	}
	return hj.Hijack()
}

// callerHolder lets the logging middleware (outermost) learn the principal resolved later.
type callerHolder struct{ id string }

type ctxCaller struct{}

func (s *Server) withLogging(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t0 := time.Now()
		rec := &statusRecorder{ResponseWriter: w}
		holder := &callerHolder{}
		next.ServeHTTP(rec, r.WithContext(context.WithValue(r.Context(), ctxCaller{}, holder)))
		caller := holder.id
		level := slog.LevelInfo
		if r.URL.Path == "/v1/health" {
			level = slog.LevelDebug
		}
		// Query strings are not logged: they may carry paths or commands.
		s.Log.Log(r.Context(), level, "http", "request_id", requestID(r), "method", r.Method, "path", r.URL.Path,
			"status", rec.status, "bytes", rec.bytes, "duration_ms", time.Since(t0).Milliseconds(), "caller", caller)
	})
}

func (s *Server) withRecovery(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if v := recover(); v != nil {
				if v == http.ErrAbortHandler {
					panic(v)
				}
				s.Log.Error("panic", "request_id", requestID(r), "panic", fmt.Sprint(v), "stack", string(debug.Stack()))
				s.problem(w, r, errors.New("internal error"))
			}
		}()
		next.ServeHTTP(w, r)
	})
}

// withAuth resolves the principal: a bearer token always wins; otherwise a Unix-socket peer
// running as the daemon's uid (or root) is a local admin. TCP callers without a token stay
// anonymous and only reach unauthenticated routes.
func (s *Server) withAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if auth.FromContext(r.Context()) != nil {
			// Already authenticated by the transport (cluster mTLS: the controller).
		} else if h := r.Header.Get("Authorization"); h != "" {
			tok, ok := strings.CutPrefix(h, "Bearer ")
			if !ok || s.Auth == nil {
				s.problem(w, r, &sandbox.Problem{Type: "auth/unauthenticated", Title: "Invalid Authorization header", Status: 401})
				return
			}
			p, err := s.Auth.Verify(strings.TrimSpace(tok))
			if err != nil {
				s.problem(w, r, &sandbox.Problem{Type: "auth/unauthenticated", Title: "Invalid API key", Status: 401})
				return
			}
			r = r.WithContext(auth.WithPrincipal(r.Context(), p))
		} else if p := s.uiPrincipal(r); p != nil {
			r = r.WithContext(auth.WithPrincipal(r.Context(), p))
		} else if uid, ok := r.Context().Value(ctxPeer{}).(int); ok && (uid == 0 || uid == os.Geteuid()) {
			r = r.WithContext(auth.WithPrincipal(r.Context(), auth.LocalPrincipal(uid)))
		} else if p := s.tailnetPrincipal(r); p != nil {
			r = r.WithContext(auth.WithPrincipal(r.Context(), p))
		}
		if h, ok := r.Context().Value(ctxCaller{}).(*callerHolder); ok {
			if p := auth.FromContext(r.Context()); p != nil {
				h.id = p.ID()
			}
		}
		next.ServeHTTP(w, r)
	})
}

// tailnetPrincipal maps a tailnet caller's identity (login or tags) to configured scopes.
func (s *Server) tailnetPrincipal(r *http.Request) *auth.Principal {
	if s.WhoIs == nil || len(s.Cfg.Tailscale.Identities) == 0 {
		return nil
	}
	ap, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil || !tailscale.IsTailnetAddr(ap.Addr()) {
		return nil
	}
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	id, err := s.WhoIs(ctx, r.RemoteAddr)
	if err != nil {
		return nil
	}
	var scopes []string
	name := ""
	for _, k := range id.Keys() {
		if sc, ok := s.Cfg.Tailscale.Identities[k]; ok && k != "" {
			scopes = append(scopes, sc...)
			if name == "" {
				name = k
			}
		}
	}
	if len(scopes) == 0 {
		return nil
	}
	return &auth.Principal{Name: "tailnet:" + name, Scopes: scopes}
}

// ServeHTTP implements http.Handler.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) { s.Handler().ServeHTTP(w, r) }

func writeJSON(w http.ResponseWriter, status int, v any) error {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	return enc.Encode(v)
}

// maxJSONBody bounds JSON request bodies.
const maxJSONBody = 1 << 20

func decodeJSON(r *http.Request, v any) error {
	if r.Body == nil {
		return sandbox.ErrInvalid(errors.New("request body required"))
	}
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, maxJSONBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return &sandbox.Problem{Type: "validation/invalid-json", Title: "Invalid JSON body", Status: 400, Detail: err.Error()}
	}
	return nil
}

// problem maps any error to an RFC 9457 response.
func (s *Server) problem(w http.ResponseWriter, r *http.Request, err error) {
	p, ok := sandbox.AsProblem(err)
	switch {
	case ok:
	case errors.Is(err, state.ErrNotFound):
		p = &sandbox.Problem{Type: sandbox.ProblemNotFound, Title: "Not found", Status: 404, Detail: err.Error()}
	case errors.Is(err, image.ErrNotFound):
		p = &sandbox.Problem{Type: sandbox.ProblemNotFound, Title: "Image not found", Status: 404, Detail: err.Error()}
	case errors.Is(err, context.Canceled):
		p = &sandbox.Problem{Type: "request/cancelled", Title: "Request cancelled", Status: 499}
	case errors.Is(err, context.DeadlineExceeded):
		p = &sandbox.Problem{Type: "request/timeout", Title: "Timed out", Status: 504, Detail: err.Error()}
	default:
		s.Log.Error("request failed", "request_id", requestID(r), "path", r.URL.Path, "err", err)
		p = &sandbox.Problem{Type: "internal", Title: "Internal error", Status: 500, Detail: err.Error()}
	}
	body := map[string]any{"type": p.URI(), "title": p.Title, "status": p.Status, "instance": r.URL.Path, "requestId": requestID(r)}
	if p.Detail != "" {
		body["detail"] = p.Detail
	}
	for k, v := range p.Extensions {
		body[k] = v
	}
	if p.RetryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(int(p.RetryAfter.Seconds()+0.5)))
	}
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(p.Status)
	_ = json.NewEncoder(w).Encode(body)
}

func forbidden(detail string) error {
	return &sandbox.Problem{Type: "auth/forbidden", Title: "Forbidden", Status: 403, Detail: detail}
}

func badRequest(detail string) error {
	return &sandbox.Problem{Type: "validation/invalid-request", Title: "Invalid request", Status: 400, Detail: detail}
}
