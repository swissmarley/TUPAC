package client

import (
	"context"

	"github.com/swissmarley/tupac/pkg/types"
)

// ListNodes lists cluster nodes (the local node included).
func (c *Client) ListNodes(ctx context.Context) ([]types.Node, error) {
	var out types.NodeList
	return out.Items, c.do(ctx, "GET", "/v1/nodes", nil, &out)
}

// GetNode returns one node (by ID or name).
func (c *Client) GetNode(ctx context.Context, id string) (types.Node, error) {
	var out types.Node
	return out, c.do(ctx, "GET", "/v1/nodes/"+esc(id), nil, &out)
}

// CreateJoinToken mints a one-time token for `tupac node join`.
func (c *Client) CreateJoinToken(ctx context.Context, ttl types.Duration) (types.JoinToken, error) {
	var out types.JoinToken
	return out, c.do(ctx, "POST", "/v1/nodes/join-tokens", types.CreateJoinTokenRequest{TTL: ttl}, &out)
}

// DrainNode stops placing sandboxes on a node (optionally sleeping its sandboxes).
func (c *Client) DrainNode(ctx context.Context, id string, sleep bool) (types.Node, error) {
	var out types.Node
	return out, c.do(ctx, "POST", "/v1/nodes/"+esc(id)+"/drain", types.DrainRequest{Sleep: sleep}, &out)
}

// UncordonNode makes a drained node schedulable again.
func (c *Client) UncordonNode(ctx context.Context, id string) (types.Node, error) {
	var out types.Node
	return out, c.do(ctx, "POST", "/v1/nodes/"+esc(id)+"/uncordon", nil, &out)
}

// RemoveNode removes a drained node from the cluster.
func (c *Client) RemoveNode(ctx context.Context, id string, force bool) error {
	var opts []Option
	if force {
		opts = append(opts, Query("force", "true"))
	}
	return c.do(ctx, "DELETE", "/v1/nodes/"+esc(id), nil, nil, opts...)
}

// UISession creates a one-time dashboard login; open BaseURL()+Path in a browser.
func (c *Client) UISession(ctx context.Context) (types.UISession, error) {
	var out types.UISession
	return out, c.do(ctx, "POST", "/v1/ui/sessions", nil, &out)
}
