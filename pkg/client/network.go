package client

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"

	"github.com/coder/websocket"

	"github.com/swissmarley/tupac/pkg/types"
)

// ListPorts lists TCP ports listening inside a running sandbox.
func (c *Client) ListPorts(ctx context.Context, id string) ([]types.ListeningPort, error) {
	var out types.PortList
	return out.Items, c.do(ctx, "GET", "/v1/sandboxes/"+esc(id)+"/ports", nil, &out)
}

// ListPreviews lists a sandbox's previews.
func (c *Client) ListPreviews(ctx context.Context, id string) ([]types.Preview, error) {
	var out types.PreviewList
	return out.Items, c.do(ctx, "GET", "/v1/sandboxes/"+esc(id)+"/previews", nil, &out)
}

// CreatePreview exposes a guest port as an HTTPS preview URL.
func (c *Client) CreatePreview(ctx context.Context, id string, req types.PreviewSpec, opts ...Option) (types.Preview, error) {
	var out types.Preview
	return out, c.do(ctx, "POST", "/v1/sandboxes/"+esc(id)+"/previews", req, &out, opts...)
}

// DeletePreview removes a preview.
func (c *Client) DeletePreview(ctx context.Context, id, previewID string) error {
	return c.do(ctx, "DELETE", "/v1/sandboxes/"+esc(id)+"/previews/"+esc(previewID), nil, nil)
}

// PreviewLink returns a one-time browser login link for a private preview.
func (c *Client) PreviewLink(ctx context.Context, id, previewID string) (types.PreviewLink, error) {
	var out types.PreviewLink
	return out, c.do(ctx, "POST", "/v1/sandboxes/"+esc(id)+"/previews/"+esc(previewID)+"/link", nil, &out)
}

// SetEgress replaces a sandbox's egress rules (applied to the running VM immediately).
func (c *Client) SetEgress(ctx context.Context, id string, eg types.Egress) (types.Sandbox, error) {
	return c.PatchSandbox(ctx, id, types.PatchSandboxRequest{Network: &types.NetworkPatch{Egress: &eg}})
}

// CACert downloads the internal preview CA certificate (PEM).
func (c *Client) CACert(ctx context.Context) ([]byte, error) {
	resp, err := c.raw(ctx, "GET", "/v1/ca.crt", nil, "", "application/x-pem-file")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	return io.ReadAll(io.LimitReader(resp.Body, 1<<20))
}

func (c *Client) dialTunnel(ctx context.Context, path string, q url.Values, subprotocols []string) (net.Conn, error) {
	u := *c.base
	if u.Scheme == "https" {
		u.Scheme = "wss"
	} else {
		u.Scheme = "ws"
	}
	u.Path, u.RawQuery = path, q.Encode()
	h := http.Header{}
	if c.token != "" {
		h.Set("Authorization", "Bearer "+c.token)
	}
	conn, resp, err := websocket.Dial(ctx, u.String(), &websocket.DialOptions{HTTPClient: c.HTTP, HTTPHeader: h, Subprotocols: subprotocols})
	if err != nil {
		if resp != nil && resp.StatusCode >= 400 {
			return nil, decodeError(resp)
		}
		return nil, err
	}
	conn.SetReadLimit(1 << 24)
	// The returned net.Conn outlives ctx (which only bounds the dial).
	return websocket.NetConn(context.Background(), conn, websocket.MessageBinary), nil
}

// PortForward opens a TCP connection to a guest port, tunnelled over WebSocket. No host
// port is opened on the TUPAC machine.
func (c *Client) PortForward(ctx context.Context, id string, port int) (net.Conn, error) {
	return c.dialTunnel(ctx, "/v1/sandboxes/"+url.PathEscape(id)+"/port-forward/ws", url.Values{"port": {strconv.Itoa(port)}}, nil)
}

// VNC opens a tunnel to a macOS sandbox's Screen Sharing (RFB) server.
func (c *Client) VNC(ctx context.Context, id string) (net.Conn, error) {
	return c.dialTunnel(ctx, "/v1/sandboxes/"+url.PathEscape(id)+"/vnc/ws", nil, []string{"binary"})
}
