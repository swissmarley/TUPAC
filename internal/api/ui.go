package api

import (
	"embed"
	"io/fs"
	"net/http"
	"net/url"
	"strings"

	"github.com/swissmarley/tupac/internal/auth"
	"github.com/swissmarley/tupac/internal/sandbox"
	"github.com/swissmarley/tupac/pkg/types"
)

//go:embed ui
var uiFS embed.FS

const uiCookie = "tupac_ui"

// UIHeader must accompany cookie-authenticated requests. A cross-site page cannot set it
// without a CORS preflight (which this server never approves), so it blocks CSRF.
const UIHeader = "X-Tupac-UI"

func (s *Server) registerUIRoutes() {
	s.handle("POST", "/v1/ui/sessions", "", s.createUISession)
	s.handle("POST", "/v1/ui/login", "-", s.uiLogin)
	s.handle("POST", "/v1/ui/logout", "-", s.uiLogout)
	s.handle("GET", "/v1/ui/whoami", "", s.whoami)

	sub, _ := fs.Sub(uiFS, "ui")
	files := http.FileServer(http.FS(sub))
	s.mux.Handle("GET /ui/", http.StripPrefix("/ui/", uiHeaders(files)))
	s.mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/ui/", http.StatusFound)
	})
}

func uiHeaders(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hd := w.Header()
		hd.Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data:; style-src 'self'; script-src 'self'; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		hd.Set("X-Content-Type-Options", "nosniff")
		hd.Set("Referrer-Policy", "no-referrer")
		hd.Set("X-Frame-Options", "DENY")
		hd.Set("Cache-Control", "no-cache")
		h.ServeHTTP(w, r)
	})
}

func (s *Server) createUISession(w http.ResponseWriter, r *http.Request, p *auth.Principal) error {
	if s.Sessions == nil {
		return &sandbox.Problem{Type: "feature/unsupported", Title: "Dashboard sessions unavailable", Status: 501}
	}
	tok, exp := s.Sessions.LoginToken(p)
	s.Bus.Publish("audit.ui.session", "", p.ID(), nil)
	return writeJSON(w, http.StatusCreated, types.UISession{Token: tok, Path: "/ui/#t=" + url.QueryEscape(tok), ExpiresAt: exp.UTC()})
}

func (s *Server) setUICookie(w http.ResponseWriter, r *http.Request, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{Name: uiCookie, Value: value, Path: "/", MaxAge: maxAge, HttpOnly: true,
		Secure: r.TLS != nil, SameSite: http.SameSiteStrictMode})
}

func (s *Server) uiLogin(w http.ResponseWriter, r *http.Request, _ *auth.Principal) error {
	if s.Sessions == nil {
		return &sandbox.Problem{Type: "feature/unsupported", Title: "Dashboard sessions unavailable", Status: 501}
	}
	if r.Header.Get(UIHeader) == "" {
		return forbidden("missing " + UIHeader + " header")
	}
	var req types.UILoginRequest
	if err := decodeJSON(r, &req); err != nil {
		return err
	}
	var cookie string
	var p *auth.Principal
	switch {
	case req.Token != "":
		var err error
		if cookie, p, _, err = s.Sessions.Redeem(req.Token); err != nil {
			return &sandbox.Problem{Type: "auth/unauthenticated", Title: "Login link invalid or expired", Status: 401,
				Detail: "run `tupac dashboard` again for a new link"}
		}
	case req.APIKey != "" && s.Auth != nil:
		var err error
		if p, err = s.Auth.Verify(strings.TrimSpace(req.APIKey)); err != nil {
			return &sandbox.Problem{Type: "auth/unauthenticated", Title: "Invalid API key", Status: 401}
		}
		cookie, _ = s.Sessions.SessionFor(p)
	default:
		return badRequest("token or apiKey is required")
	}
	s.setUICookie(w, r, cookie, int(auth.SessionTTL.Seconds()))
	s.Bus.Publish("audit.ui.login", "", p.ID(), nil)
	return writeJSON(w, http.StatusOK, types.Whoami{Name: p.Name, Scopes: p.Scopes, Selector: p.Selector})
}

func (s *Server) uiLogout(w http.ResponseWriter, r *http.Request, _ *auth.Principal) error {
	s.setUICookie(w, r, "", -1)
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Server) whoami(w http.ResponseWriter, _ *http.Request, p *auth.Principal) error {
	return writeJSON(w, http.StatusOK, types.Whoami{Name: p.Name, Scopes: p.Scopes, Selector: p.Selector})
}

// uiPrincipal authenticates a dashboard request by its session cookie.
func (s *Server) uiPrincipal(r *http.Request) *auth.Principal {
	if s.Sessions == nil || r.Header.Get(UIHeader) == "" {
		return nil
	}
	c, err := r.Cookie(uiCookie)
	if err != nil {
		return nil
	}
	p, err := s.Sessions.Check(c.Value)
	if err != nil {
		return nil
	}
	return p
}
