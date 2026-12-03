package cluster

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// DataPlane reaches workers' APIs over mutual TLS (RFC 0001 §12.2): the controller presents
// its cluster certificate and accepts only the expected node's identity. Requests for remote
// sandboxes are forwarded verbatim, so every REST/WebSocket feature works across nodes.
type DataPlane struct {
	Ctrl *Controller

	mu         sync.Mutex
	transports map[string]*http.Transport
}

// NewDataPlane returns a data plane for ctrl.
func NewDataPlane(ctrl *Controller) *DataPlane {
	return &DataPlane{Ctrl: ctrl, transports: map[string]*http.Transport{}}
}

func (d *DataPlane) transport(nodeID string) *http.Transport {
	d.mu.Lock()
	defer d.mu.Unlock()
	if t, ok := d.transports[nodeID]; ok {
		return t
	}
	t := &http.Transport{
		TLSClientConfig:       ClientTLS(d.Ctrl.CA.ControllerCertificate, d.Ctrl.CA.Pool(), NodeURI(nodeID)),
		ForceAttemptHTTP2:     false, // WebSocket upgrades need HTTP/1.1
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 0, // long polls, ?wait=, streams
	}
	d.transports[nodeID] = t
	return t
}

// Client returns an HTTP client for a node.
func (d *DataPlane) Client(nodeID string) *http.Client {
	return &http.Client{Transport: d.transport(nodeID)}
}

func (d *DataPlane) base(nodeID string) (*url.URL, error) {
	raw, err := d.Ctrl.APIURL(nodeID)
	if err != nil {
		return nil, err
	}
	return url.Parse(raw)
}

// Forward proxies r to the node's API. actor names the original caller for the worker's
// audit log. TUPAC credentials are not forwarded: the worker trusts the controller's mTLS
// identity, and the controller has already authorized the request.
func (d *DataPlane) Forward(w http.ResponseWriter, r *http.Request, nodeID, actor string, modify func(*http.Response) error) error {
	u, err := d.base(nodeID)
	if err != nil {
		return err
	}
	rp := &httputil.ReverseProxy{
		Transport:     d.transport(nodeID),
		FlushInterval: -1,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(u)
			pr.Out.Host = u.Host
			pr.Out.Header.Del("Authorization")
			pr.Out.Header.Del("Cookie")
			pr.Out.Header.Set("X-Tupac-Actor", actor)
			pr.Out.Header.Set("X-Tupac-Via", "controller")
		},
		ModifyResponse: modify,
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusBadGateway)
			fmt.Fprintf(w, `{"type":"https://tupac.dev/problems/node/unreachable","title":"Node unreachable","status":502,"detail":%q}`, "node "+nodeID+": "+err.Error())
		},
	}
	rp.ServeHTTP(w, r)
	return nil
}

// DialPort opens a TCP stream to a guest port of a remote sandbox (through the worker's
// port-forward WebSocket). Used by the preview proxy and port-forwards on the controller.
func (d *DataPlane) DialPort(ctx context.Context, nodeID, sandboxID string, port int) (net.Conn, error) {
	u, err := d.base(nodeID)
	if err != nil {
		return nil, err
	}
	ws := *u
	ws.Scheme = "wss"
	ws.Path = "/v1/sandboxes/" + url.PathEscape(sandboxID) + "/port-forward/ws"
	ws.RawQuery = url.Values{"port": {strconv.Itoa(port)}}.Encode()
	c, resp, err := websocket.Dial(ctx, ws.String(), &websocket.DialOptions{HTTPClient: d.Client(nodeID),
		HTTPHeader: http.Header{"X-Tupac-Via": {"controller"}}})
	if err != nil {
		if resp != nil && resp.Body != nil {
			b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			return nil, fmt.Errorf("node %s: %s: %s", nodeID, resp.Status, b)
		}
		return nil, err
	}
	c.SetReadLimit(1 << 24)
	return websocket.NetConn(context.Background(), c, websocket.MessageBinary), nil
}
