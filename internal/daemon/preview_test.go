package daemon_test

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/swissmarley/tupac/pkg/client"
	"github.com/swissmarley/tupac/pkg/types"
)

// previewClient speaks HTTPS to the local preview listener, trusting only the TUPAC CA and
// resolving every preview hostname to that listener (like /etc/resolver would).
func previewClient(t *testing.T, e *env, ca []byte) *http.Client {
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca) {
		t.Fatal("bad CA PEM")
	}
	addr := e.d.PreviewAddrs[0]
	jar, _ := cookiejar.New(nil)
	return &http.Client{
		Jar:     jar,
		Timeout: 30 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: pool},
			DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, network, addr)
			},
		},
	}
}

func get(t *testing.T, c *http.Client, u string) (int, string) {
	t.Helper()
	resp, err := c.Get(u)
	if err != nil {
		t.Fatalf("GET %s: %v", u, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestPreviewsOverHTTPSWithInternalCA(t *testing.T) {
	e := newEnv(t)
	c := e.local
	sb := e.linux(t, c, func(r *types.CreateSandboxRequest) {
		r.Previews = []types.PreviewSpec{{Port: 8080}}
	})
	pvs, err := c.ListPreviews(ctx(t), sb.ID)
	if err != nil || len(pvs) != 1 {
		t.Fatalf("previews: %+v %v", pvs, err)
	}
	pv := pvs[0]
	wantHost := "8080-" + sb.ID + ".tupac.internal"
	if pv.Hostname != wantHost || pv.URL != "https://"+wantHost+"/" || pv.Access != "private" {
		t.Fatalf("preview: %+v", pv)
	}
	if _, err := c.CreatePreview(ctx(t), sb.ID, types.PreviewSpec{Port: 8080}); client.StatusOf(err) != 409 {
		t.Fatalf("duplicate preview: %v", err)
	}
	ca, err := c.CACert(ctx(t))
	if err != nil || !strings.Contains(string(ca), "BEGIN CERTIFICATE") {
		t.Fatalf("ca: %v", err)
	}
	hc := previewClient(t, e, ca)

	// Private: refused without a session, opened by the one-time link, then cookie-based.
	if code, _ := get(t, hc, pv.URL); code != 401 {
		t.Fatalf("anonymous private preview: %d", code)
	}
	link, err := c.PreviewLink(ctx(t), sb.ID, pv.ID)
	if err != nil {
		t.Fatal(err)
	}
	if code, body := get(t, hc, link.URL); code != 200 || !strings.Contains(body, "hello from "+sb.ID) {
		t.Fatalf("after login: %d %s", code, body)
	}
	if code, body := get(t, hc, pv.URL+"some/path"); code != 200 || !strings.Contains(body, "path=/some/path") {
		t.Fatalf("session cookie: %d %s", code, body)
	}
	if code, _ := get(t, previewClient(t, e, ca), link.URL); code != 401 {
		t.Fatal("one-time link was accepted twice")
	}

	// A public preview for the same port needs admin (the local socket is admin).
	pub, err := c.CreatePreview(ctx(t), sb.ID, types.PreviewSpec{Port: 8081, Access: "public"})
	if err != nil {
		t.Fatal(err)
	}
	if code, _ := get(t, previewClient(t, e, ca), pub.URL); code != 502 {
		t.Fatalf("nothing listens on 8081: want 502, got %d", code)
	}
	if err := c.DeletePreview(ctx(t), sb.ID, pub.ID); err != nil {
		t.Fatal(err)
	}

	// Port-forward over the API WebSocket (no host port).
	conn, err := c.PortForward(ctx(t), sb.ID, 8080)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprintf(conn, "GET /pf HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n")
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	conn.Close()
	if !strings.Contains(string(b), "path=/pf") {
		t.Fatalf("port-forward: %s", b)
	}

	// Ports: the agent reports listeners (the fake guest shares the host's view).
	if ports, err := c.ListPorts(ctx(t), sb.ID); err != nil || ports == nil {
		t.Fatalf("ports: %v %v", ports, err)
	}

	// Wake on request: a sleeping sandbox is resumed by preview traffic.
	if _, err := c.Action(ctx(t), sb.ID, "sleep", client.Wait("sleeping")); err != nil {
		t.Fatal(err)
	}
	if code, body := get(t, hc, pv.URL+"woken"); code != 200 || !strings.Contains(body, "path=/woken") {
		t.Fatalf("wake on request: %d %s", code, body)
	}
	if got, _ := c.GetSandbox(ctx(t), sb.ID); got.State != "running" {
		t.Fatalf("sandbox should be running after wake: %s", got.State)
	}

	// Live egress update through PATCH.
	upd, err := c.SetEgress(ctx(t), sb.ID, types.Egress{Deny: []string{"10.0.0.0/8"}, LogConnections: true})
	if err != nil || upd.Network.Egress == nil || upd.Network.Egress.Deny[0] != "10.0.0.0/8" {
		t.Fatalf("egress patch: %+v %v", upd.Network, err)
	}
	if _, err := c.SetEgress(ctx(t), sb.ID, types.Egress{Allow: []string{"bad rule!"}}); client.StatusOf(err) != 422 {
		t.Fatalf("invalid egress rule: %v", err)
	}

	// DNS responder for the base domain.
	m := new(dns.Msg)
	m.SetQuestion(wantHost+".", dns.TypeA)
	r, _, err := (&dns.Client{Timeout: 3 * time.Second}).Exchange(m, e.d.DNSAddrs[0])
	if err != nil || len(r.Answer) != 1 || r.Answer[0].(*dns.A).A.String() != "127.0.0.1" {
		t.Fatalf("dns: %v %v", r, err)
	}

	// Destroy removes previews.
	if _, err := c.DeleteSandbox(ctx(t), sb.ID, client.Wait("destroyed")); err != nil {
		t.Fatal(err)
	}
	if code, _ := get(t, hc, pv.URL); code != 404 {
		t.Fatalf("preview after destroy: %d", code)
	}
}
