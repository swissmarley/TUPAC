package daemon_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"testing"

	"github.com/swissmarley/tupac/internal/api"
	"github.com/swissmarley/tupac/pkg/types"
)

func TestDashboardSessions(t *testing.T) {
	e := newEnv(t)
	jar, _ := cookiejar.New(nil)
	hc := &http.Client{Jar: jar}
	do := func(method, path string, body any, ui bool) (*http.Response, string) {
		var r io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			r = bytes.NewReader(b)
		}
		req, _ := http.NewRequest(method, e.tcpURL+path, r)
		if ui {
			req.Header.Set(api.UIHeader, "1")
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := hc.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp, string(b)
	}

	// Static assets are public and locked down by CSP; / redirects to /ui/.
	resp, body := do("GET", "/ui/", nil, false)
	if resp.StatusCode != 200 || !strings.Contains(body, "app.js") || !strings.Contains(resp.Header.Get("Content-Security-Policy"), "script-src 'self'") {
		t.Fatalf("ui: %d %v", resp.StatusCode, resp.Header)
	}
	if resp, _ := do("GET", "/ui/app.js", nil, false); resp.StatusCode != 200 {
		t.Fatal("app.js")
	}

	// One-time login link from the local admin (what `tupac dashboard` does).
	s, err := e.local.UISession(ctx(t))
	if err != nil || !strings.HasPrefix(s.Path, "/ui/#t=") {
		t.Fatalf("session: %+v %v", s, err)
	}
	if resp, _ := do("POST", "/v1/ui/login", types.UILoginRequest{Token: s.Token}, false); resp.StatusCode != 403 {
		t.Fatalf("login without the UI header: %d", resp.StatusCode)
	}
	resp, body = do("POST", "/v1/ui/login", types.UILoginRequest{Token: s.Token}, true)
	if resp.StatusCode != 200 || !strings.Contains(body, `"admin"`) {
		t.Fatalf("login: %d %s", resp.StatusCode, body)
	}
	var ck *http.Cookie
	for _, c := range resp.Cookies() {
		if c.Name == "tupac_ui" {
			ck = c
		}
	}
	if ck == nil || !ck.HttpOnly || ck.SameSite != http.SameSiteStrictMode {
		t.Fatalf("cookie: %+v", ck)
	}
	if resp, _ := do("POST", "/v1/ui/login", types.UILoginRequest{Token: s.Token}, true); resp.StatusCode != 401 {
		t.Fatal("a login link must be single-use")
	}
	// The cookie authorizes only together with the UI header (CSRF defence).
	if resp, _ := do("GET", "/v1/sandboxes", nil, true); resp.StatusCode != 200 {
		t.Fatalf("cookie + header: %d", resp.StatusCode)
	}
	if resp, _ := do("GET", "/v1/sandboxes", nil, false); resp.StatusCode != 401 {
		t.Fatalf("cookie without header must not authenticate: %d", resp.StatusCode)
	}
	do("POST", "/v1/ui/logout", nil, true)
	if resp, _ := do("GET", "/v1/ui/whoami", nil, true); resp.StatusCode != 401 {
		t.Fatalf("after logout: %d", resp.StatusCode)
	}

	// API-key login; revoking the key ends the browser session.
	k, err := e.local.CreateKey(ctx(t), types.CreateKeyRequest{Name: "web", Scopes: []string{"sandbox:read"}})
	if err != nil {
		t.Fatal(err)
	}
	if resp, body := do("POST", "/v1/ui/login", types.UILoginRequest{APIKey: k.Token}, true); resp.StatusCode != 200 || strings.Contains(body, "admin") {
		t.Fatalf("key login: %d %s", resp.StatusCode, body)
	}
	if resp, _ := do("GET", "/v1/admin/kill-switch", nil, true); resp.StatusCode != 403 {
		t.Fatalf("session keeps the key's scopes: %d", resp.StatusCode)
	}
	if err := e.local.RevokeKey(ctx(t), k.ID); err != nil {
		t.Fatal(err)
	}
	if resp, _ := do("GET", "/v1/sandboxes", nil, true); resp.StatusCode != 401 {
		t.Fatalf("revoked key's session must die: %d", resp.StatusCode)
	}
	if resp, _ := do("POST", "/v1/ui/login", types.UILoginRequest{APIKey: "tpc_bad_" + strings.Repeat("x", 40)}, true); resp.StatusCode != 401 {
		t.Fatal("bad key")
	}
	u, _ := url.Parse(e.tcpURL)
	if resp, _ := do("GET", "/", nil, false); resp.Request.URL.Path != "/ui/" || resp.Request.URL.Host != u.Host {
		t.Fatalf("root redirect: %v", resp.Request.URL)
	}
}
