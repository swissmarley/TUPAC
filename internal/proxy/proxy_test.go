package proxy

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/swissmarley/tupac/internal/auth"
	"github.com/swissmarley/tupac/internal/logging"
	"github.com/swissmarley/tupac/internal/sandbox"
	"github.com/swissmarley/tupac/internal/tailscale"
)

const sbx = "sbx-abcdef1234"

type fakeBackend struct {
	guest    string // address of the "guest" app
	previews map[int]*sandbox.Preview
	woke     int
}

func (f *fakeBackend) Get(id string) (*sandbox.Sandbox, error) {
	if id != sbx {
		return nil, sandbox.ErrNotFound("sandbox", id)
	}
	return &sandbox.Sandbox{ID: sbx, Spec: sandbox.Spec{Labels: map[string]string{"team": "a"}}}, nil
}

func (f *fakeBackend) FindPreview(id string, port int) (*sandbox.Preview, error) {
	if id == sbx {
		if port == 0 {
			port = 3000
		}
		if p := f.previews[port]; p != nil {
			return p, nil
		}
	}
	return nil, sandbox.ErrNotFound("preview", id)
}

func (f *fakeBackend) DialGuest(ctx context.Context, id string, port int, wake bool) (net.Conn, error) {
	if port == 9999 {
		return nil, &sandbox.Problem{Type: sandbox.ProblemTransition, Title: "Sandbox not running", Status: 409}
	}
	f.woke++
	var d net.Dialer
	return d.DialContext(ctx, "tcp", f.guest)
}

func guestApp(t *testing.T) string {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "path=%s host=%s auth=%q cookie=%q prefix=%s", r.URL.Path, r.Host, r.Header.Get("Authorization"), r.Header.Get("Cookie"), r.Header.Get("X-Forwarded-Prefix"))
	})
	mux.HandleFunc("/redirect", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/login", http.StatusFound) })
	mux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Upgrade") != "websocket" {
			http.Error(w, "no upgrade", 400)
			return
		}
		c, brw, _ := w.(http.Hijacker).Hijack()
		defer c.Close()
		brw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
		brw.Flush()
		line, _ := brw.ReadString('\n')
		brw.WriteString("echo:" + line)
		brw.Flush()
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv.Listener.Addr().String()
}

func newProxy(t *testing.T, mode string) (*Server, *fakeBackend) {
	b := &fakeBackend{guest: guestApp(t), previews: map[int]*sandbox.Preview{}}
	for port, access := range map[int]string{3000: "private", 8080: "public", 5000: "tailnet", 9999: "public"} {
		p := &sandbox.Preview{ID: fmt.Sprintf("prv-%d", port), SandboxID: sbx, Port: port, Access: access}
		if mode == "tailnet-path" {
			p.URL = fmt.Sprintf("https://tupac.example.ts.net/preview/%s/%d/", sbx, port)
		} else {
			p.URL = fmt.Sprintf("https://%d-%s.tupac.internal/", port, sbx)
		}
		b.previews[port] = p
	}
	s, err := New(b, filepath.Join(t.TempDir(), "preview.key"), logging.Discard())
	if err != nil {
		t.Fatal(err)
	}
	s.Configure(mode, "tupac.internal", time.Hour)
	s.Verify = func(tok string) (*auth.Principal, error) {
		switch tok {
		case "good":
			return &auth.Principal{Scopes: []string{auth.ScopeSandboxRead}, Selector: map[string]string{"team": "a"}}, nil
		case "otherteam":
			return &auth.Principal{Scopes: []string{auth.ScopeSandboxRead}, Selector: map[string]string{"team": "b"}}, nil
		}
		return nil, errors.New("bad key")
	}
	s.WhoIs = func(_ context.Context, remote string) (*tailscale.Identity, error) {
		if strings.HasPrefix(remote, "100.100.1.1:") {
			return &tailscale.Identity{Login: "alice@example.com"}, nil
		}
		return &tailscale.Identity{Login: "mallory@example.com"}, nil
	}
	s.Identities = map[string][]string{"alice@example.com": {"sandbox:read"}}
	return s, b
}

func do(s *Server, method, rawURL, remote string, hdr map[string]string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, rawURL, nil)
	r.RemoteAddr = remote
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	return w
}

func TestParseHost(t *testing.T) {
	for host, want := range map[string]string{
		"3000-sbx-abcdef1234.tupac.internal":       "sbx-abcdef1234:3000",
		"sbx-abcdef1234.tupac.internal:8443":       "sbx-abcdef1234:0",
		"SBX-ABCDEF1234.Tupac.Internal.":           "sbx-abcdef1234:0",
		"70000-sbx-abcdef1234.tupac.internal":      "",
		"x.3000-sbx-abcdef1234.tupac.internal":     "",
		"3000-sbx-abcdef1234.tupac.internal.evil":  "",
		"3000-sbx-abcdef1234.eviltupac.internal":   "",
		"3000-notasandbox.tupac.internal":          "",
		"3000-sbx-abcdef1234.tupac.internal.co.uk": "",
	} {
		id, port, ok := ParseHost(host, "tupac.internal")
		got := ""
		if ok {
			got = fmt.Sprintf("%s:%d", id, port)
		}
		if got != want {
			t.Errorf("%s: got %q want %q", host, got, want)
		}
	}
}

func TestAccessModes(t *testing.T) {
	s, _ := newProxy(t, "internal-ca")
	lan := "192.168.1.50:5555"
	// public: anyone; credentials never reach the guest.
	w := do(s, "GET", "https://8080-"+sbx+".tupac.internal/hi", lan, map[string]string{"Authorization": "Bearer good", "Cookie": hostCookie + "=x; app=1"})
	if w.Code != 200 || !strings.Contains(w.Body.String(), `path=/hi host=8080-`+sbx+`.tupac.internal auth="" cookie="app=1"`) {
		t.Fatalf("public: %d %s", w.Code, w.Body)
	}
	if w.Header().Get("X-Tupac-Sandbox") != sbx {
		t.Fatal("missing X-Tupac-Sandbox")
	}
	// private: denied without credentials, from LAN and tailnet alike.
	priv := "https://3000-" + sbx + ".tupac.internal/"
	for _, remote := range []string{lan, "100.100.9.9:1"} {
		if w := do(s, "GET", priv, remote, nil); w.Code != 401 {
			t.Fatalf("private without creds from %s: %d", remote, w.Code)
		}
	}
	if w := do(s, "GET", priv, lan, map[string]string{"Authorization": "Bearer good"}); w.Code != 200 {
		t.Fatalf("private with API key: %d", w.Code)
	}
	if w := do(s, "GET", priv, lan, map[string]string{"Authorization": "Bearer otherteam"}); w.Code != 401 {
		t.Fatalf("key restricted to another label selector must be denied: %d", w.Code)
	}
	// Primary preview: sbx host without port goes to the lowest-port... here 3000.
	if w := do(s, "GET", "https://"+sbx+".tupac.internal/", lan, map[string]string{"Authorization": "Bearer good"}); w.Code != 200 {
		t.Fatalf("primary preview: %d", w.Code)
	}
	// Mapped tailnet identity.
	if w := do(s, "GET", priv, "100.100.1.1:4000", nil); w.Code != 200 {
		t.Fatalf("mapped tailnet identity: %d", w.Code)
	}
	// tailnet access: tailnet and loopback yes, LAN no.
	tn := "https://5000-" + sbx + ".tupac.internal/"
	if do(s, "GET", tn, "100.100.9.9:1", nil).Code != 200 || do(s, "GET", tn, "127.0.0.1:1", nil).Code != 200 || do(s, "GET", tn, lan, nil).Code != 401 {
		t.Fatal("tailnet access mode")
	}
	// Unknown host / preview.
	if do(s, "GET", "https://example.com/", lan, nil).Code != 404 || do(s, "GET", "https://4444-"+sbx+".tupac.internal/", lan, nil).Code != 404 {
		t.Fatal("unknown routes must 404")
	}
	// Engine problems map to error pages.
	if w := do(s, "GET", "https://9999-"+sbx+".tupac.internal/", lan, nil); w.Code != 503 {
		t.Fatalf("stopped sandbox: %d %s", w.Code, w.Body)
	}
}

func TestOneTimeLinkLogin(t *testing.T) {
	s, b := newProxy(t, "internal-ca")
	link := s.Link(b.previews[3000], "key:test")
	u, _ := url.Parse(link)
	lan := "192.168.1.50:5555"
	w := do(s, "GET", link+"&next=/app", lan, nil)
	if w.Code != 302 || w.Header().Get("Location") != "/app" {
		t.Fatalf("login: %d %v", w.Code, w.Header())
	}
	ck := w.Result().Cookies()
	if len(ck) != 1 || ck[0].Name != hostCookie || !ck[0].Secure || !ck[0].HttpOnly {
		t.Fatalf("cookie: %+v", ck)
	}
	if w := do(s, "GET", "https://"+u.Host+"/app", lan, map[string]string{"Cookie": ck[0].Name + "=" + ck[0].Value}); w.Code != 200 || strings.Contains(w.Body.String(), ck[0].Value) {
		t.Fatalf("session: %d %s", w.Code, w.Body)
	}
	// Single use.
	if w := do(s, "GET", link, lan, nil); w.Code != 401 {
		t.Fatalf("reused link: %d", w.Code)
	}
	// A session cookie for port 3000 does not open port 5000 (it is host-scoped anyway).
	if !s.sig.checkSession(ck[0].Value, sbx, 3000, time.Now()) || s.sig.checkSession(ck[0].Value, sbx, 5000, time.Now()) {
		t.Fatal("session scoping")
	}
	// Link for another port, tampered, or expired.
	other := s.Link(b.previews[3000], "x")
	tok := strings.SplitN(other, "?t=", 2)[1]
	if w := do(s, "GET", "https://5000-"+sbx+".tupac.internal"+loginPath+"?t="+tok, lan, nil); w.Code != 401 {
		t.Fatalf("cross-preview link: %d", w.Code)
	}
	if w := do(s, "GET", "https://3000-"+sbx+".tupac.internal"+loginPath+"?t=x"+tok, lan, nil); w.Code != 401 {
		t.Fatalf("tampered link: %d", w.Code)
	}
	s.Now = func() time.Time { return time.Now().Add(LinkTTL + time.Minute) }
	if w := do(s, "GET", other, lan, nil); w.Code != 401 {
		t.Fatalf("expired link: %d", w.Code)
	}
	// Open redirects are refused.
	s.Now = time.Now
	l3 := s.Link(b.previews[3000], "x")
	if w := do(s, "GET", l3+"&next=//evil.com", lan, nil); w.Header().Get("Location") != "/" {
		t.Fatalf("open redirect: %v", w.Header().Get("Location"))
	}
}

func TestTailnetPathMode(t *testing.T) {
	s, _ := newProxy(t, "tailnet-path")
	base := "https://tupac.example.ts.net/preview/" + sbx + "/8080"
	if w := do(s, "GET", base, "100.100.9.9:1", nil); w.Code != 302 || w.Header().Get("Location") != "/preview/"+sbx+"/8080/" {
		t.Fatalf("prefix redirect: %d %v", w.Code, w.Header())
	}
	w := do(s, "GET", base+"/x/y", "100.100.9.9:1", nil)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "path=/x/y") || !strings.Contains(w.Body.String(), "prefix=/preview/"+sbx+"/8080") {
		t.Fatalf("path mode: %d %s", w.Code, w.Body)
	}
	if w := do(s, "GET", base+"/redirect", "100.100.9.9:1", nil); w.Header().Get("Location") != "/preview/"+sbx+"/8080/login" {
		t.Fatalf("location rewrite: %v", w.Header().Get("Location"))
	}
	// Host routing is disabled in path mode.
	if do(s, "GET", "https://8080-"+sbx+".tupac.internal/", "100.100.9.9:1", nil).Code != 404 {
		t.Fatal("host routing must be off in tailnet-path mode")
	}
}

func TestWebSocketUpgrade(t *testing.T) {
	s, _ := newProxy(t, "internal-ca")
	srv := httptest.NewServer(s)
	defer srv.Close()
	c, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	fmt.Fprintf(c, "GET /ws HTTP/1.1\r\nHost: 8080-%s.tupac.internal\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: x\r\nSec-WebSocket-Version: 13\r\n\r\n", sbx)
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, nil)
	if err != nil || resp.StatusCode != 101 {
		t.Fatalf("upgrade: %v %v", resp, err)
	}
	io.WriteString(c, "ping\n")
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	line, _ := br.ReadString('\n')
	if line != "echo:ping\n" {
		t.Fatalf("ws echo: %q", line)
	}
}

func TestDNSResponder(t *testing.T) {
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	d := &DNSResponder{Base: "tupac.internal", Addrs: func(local netip.Addr) []netip.Addr {
		if local.IsLoopback() {
			return []netip.Addr{netip.MustParseAddr("127.0.0.1"), netip.MustParseAddr("::1")}
		}
		return nil
	}}
	go d.Serve(pc)
	defer pc.Close()
	c := &dns.Client{Timeout: 3 * time.Second}
	q := func(name string, typ uint16) *dns.Msg {
		m := new(dns.Msg)
		m.SetQuestion(dns.Fqdn(name), typ)
		r, _, err := c.Exchange(m, pc.LocalAddr().String())
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	if r := q("3000-sbx-abcdef1234.tupac.internal", dns.TypeA); len(r.Answer) != 1 || r.Answer[0].(*dns.A).A.String() != "127.0.0.1" {
		t.Fatalf("A: %v", r)
	}
	if r := q("tupac.internal", dns.TypeAAAA); len(r.Answer) != 1 || r.Answer[0].(*dns.AAAA).AAAA.String() != "::1" {
		t.Fatalf("AAAA: %v", r)
	}
	if r := q("example.com", dns.TypeA); r.Rcode != dns.RcodeRefused {
		t.Fatalf("outside base must be refused: %v", r)
	}
}
