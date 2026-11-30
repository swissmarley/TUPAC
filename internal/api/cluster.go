package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/swissmarley/tupac/internal/auth"
	"github.com/swissmarley/tupac/internal/engine"
	"github.com/swissmarley/tupac/internal/image"
	"github.com/swissmarley/tupac/internal/sandbox"
	"github.com/swissmarley/tupac/internal/version"
	"github.com/swissmarley/tupac/pkg/types"
)

// ClusterRouter is the controller side of multi-node TUPAC (implemented in the daemon).
type ClusterRouter interface {
	// Locate finds a sandbox on a remote node (by ID or name).
	Locate(idOrName string) (nodeID string, sb *types.Sandbox, ok bool)
	LocateSnapshot(id string) (nodeID string, ok bool)
	// Forward proxies a request to a node's API; actor names the caller for audit.
	Forward(w http.ResponseWriter, r *http.Request, nodeID, actor string) error
	// Place picks the node for a new sandbox ("" = this node).
	Place(ctx context.Context, req types.CreateSandboxRequest) (nodeID string, err error)
	// EnsureImage pulls an image on a node that does not have it yet.
	EnsureImage(ctx context.Context, nodeID, ref, actor string) error
	RemoteSandboxes() []types.Sandbox
	RemoteSnapshots() []types.Snapshot
	Nodes(ctx context.Context) ([]types.Node, error)
	JoinToken(createdBy string, ttl time.Duration) (types.JoinToken, error)
	SetCordoned(ctx context.Context, nodeID string, cordon, sleep bool) error
	RemoveNode(ctx context.Context, nodeID string, force bool) error
	// RemotePreview finds a preview of a remote sandbox (links are signed by this proxy).
	RemotePreview(sandboxID, previewID string) (*sandbox.Preview, bool)
	// KillSwitch relays the kill switch to every worker (mode "" = release).
	KillSwitch(ctx context.Context, mode string) map[string]error
}

// Header set on requests the controller forwards to a worker: never forward again.
const viaHeader = "X-Tupac-Via"

func (s *Server) registerClusterRoutes() {
	s.handle("GET", "/v1/nodes", auth.ScopeNodeRead, s.listNodes)
	s.handle("GET", "/v1/nodes/{nodeId}", auth.ScopeNodeRead, s.getNode)
	s.handle("POST", "/v1/nodes/join-tokens", auth.ScopeNodeAdmin, s.createJoinToken)
	s.handle("POST", "/v1/nodes/{nodeId}/drain", auth.ScopeNodeAdmin, s.drainNode)
	s.handle("POST", "/v1/nodes/{nodeId}/uncordon", auth.ScopeNodeAdmin, s.uncordonNode)
	s.handle("DELETE", "/v1/nodes/{nodeId}", auth.ScopeNodeAdmin, s.deleteNode)
}

// routeRemote forwards sandbox- and snapshot-scoped requests whose target lives on another
// node. It runs after authentication and the scope check. Returns true if handled.
func (s *Server) routeRemote(w http.ResponseWriter, r *http.Request, p *auth.Principal, path string) bool {
	if s.Cluster == nil || r.Header.Get(viaHeader) != "" {
		return false
	}
	id := r.PathValue("id")
	if id == "" {
		return false
	}
	var node string
	switch {
	case strings.HasPrefix(path, "/v1/sandboxes/{id}"):
		if path == "/v1/sandboxes/{id}/previews/{previewId}/link" {
			return false // the login link must be signed by this node's preview proxy
		}
		if _, err := s.Engine.Get(id); err == nil {
			return false // local wins (IDs are unique; names may collide)
		}
		n, sb, ok := s.Cluster.Locate(id)
		if !ok {
			return false
		}
		if len(p.Selector) > 0 && (sb == nil || !p.CanAccess(sb.Labels)) {
			s.problem(w, r, sandbox.ErrNotFound("sandbox", id))
			return true
		}
		node = n
		if sb != nil && sb.ID != id { // addressed by name: forward by ID
			r.URL.Path = strings.Replace(r.URL.Path, "/"+id, "/"+sb.ID, 1)
			r.URL.RawPath = ""
		}
	case strings.HasPrefix(path, "/v1/snapshots/{id}"):
		if _, err := s.Engine.GetSnapshot(id); err == nil {
			return false
		}
		n, ok := s.Cluster.LocateSnapshot(id)
		if !ok {
			return false
		}
		if len(p.Selector) > 0 {
			s.problem(w, r, sandbox.ErrNotFound("snapshot", id))
			return true
		}
		node = n
	default:
		return false
	}
	if err := s.Cluster.Forward(w, r, node, p.ID()); err != nil {
		s.problem(w, r, &sandbox.Problem{Type: "node/unreachable", Title: "Node unreachable", Status: http.StatusServiceUnavailable, Detail: err.Error()})
	}
	return true
}

// forwardCreate places a new sandbox on a remote node when placement says so.
func (s *Server) forwardCreate(w http.ResponseWriter, r *http.Request, p *auth.Principal, req types.CreateSandboxRequest) (bool, error) {
	if s.Cluster == nil || r.Header.Get(viaHeader) != "" {
		return false, nil
	}
	node, err := s.Cluster.Place(r.Context(), req)
	if err != nil || node == "" {
		return false, err
	}
	if req.Image != "" && (req.Source == nil || req.Source.Snapshot == "") {
		if err := s.Cluster.EnsureImage(r.Context(), node, req.Image, p.ID()); err != nil {
			return true, err
		}
	}
	body, err := json.Marshal(req) // labels from the key's selector are already merged in
	if err != nil {
		return true, err
	}
	r.Body = http.NoBody
	r.ContentLength = int64(len(body))
	r.Body = readCloser(body)
	r.Header.Set("Content-Type", "application/json")
	s.Bus.Publish("audit.sandbox.create", "", p.ID(), map[string]any{"image": req.Image, "node": node})
	if err := s.Cluster.Forward(w, r, node, p.ID()); err != nil {
		return true, &sandbox.Problem{Type: "node/unreachable", Title: "Node unreachable", Status: http.StatusServiceUnavailable, Detail: err.Error()}
	}
	return true, nil
}

// LocalNode returns this node's description (also used when there is no cluster).
func (s *Server) LocalNode(ctx context.Context) (types.Node, error) {
	c, err := s.localCapacity(ctx)
	if err != nil {
		return types.Node{}, err
	}
	n := 0
	if list, err := s.Engine.List(false); err == nil {
		n = len(list)
	}
	now := time.Now().UTC()
	st := "ready"
	if c.Frozen {
		st = "draining"
	}
	return types.Node{ID: engine.NodeID, Name: s.nodeName(), State: st, Local: true, Version: s.version(), Frozen: c.Frozen,
		JoinedAt: s.Started.UTC(), LastSeen: &now, Capacity: &c, Sandboxes: n}, nil
}

func (s *Server) listNodes(w http.ResponseWriter, r *http.Request, _ *auth.Principal) error {
	if s.Cluster != nil {
		nodes, err := s.Cluster.Nodes(r.Context())
		if err != nil {
			return err
		}
		return writeJSON(w, http.StatusOK, types.NodeList{Items: nodes})
	}
	n, err := s.LocalNode(r.Context())
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, types.NodeList{Items: []types.Node{n}})
}

func (s *Server) getNode(w http.ResponseWriter, r *http.Request, _ *auth.Principal) error {
	var nodes []types.Node
	if s.Cluster != nil {
		var err error
		if nodes, err = s.Cluster.Nodes(r.Context()); err != nil {
			return err
		}
	} else if n, err := s.LocalNode(r.Context()); err == nil {
		nodes = []types.Node{n}
	}
	for _, n := range nodes {
		if n.ID == r.PathValue("nodeId") || n.Name == r.PathValue("nodeId") {
			return writeJSON(w, http.StatusOK, n)
		}
	}
	return sandbox.ErrNotFound("node", r.PathValue("nodeId"))
}

func (s *Server) requireCluster() error {
	if s.Cluster == nil {
		return &sandbox.Problem{Type: "feature/unsupported", Title: "Not a cluster controller", Status: 501,
			Detail: "this daemon is a worker or has cluster.listen disabled"}
	}
	return nil
}

func (s *Server) createJoinToken(w http.ResponseWriter, r *http.Request, p *auth.Principal) error {
	if err := s.requireCluster(); err != nil {
		return err
	}
	var req types.CreateJoinTokenRequest
	if r.ContentLength != 0 {
		if err := decodeJSON(r, &req); err != nil {
			return err
		}
	}
	tok, err := s.Cluster.JoinToken(p.ID(), req.TTL.D())
	if err != nil {
		return sandbox.ErrInvalid(err)
	}
	s.Bus.Publish("audit.node.join-token", "", p.ID(), map[string]any{"expiresAt": tok.ExpiresAt})
	return writeJSON(w, http.StatusCreated, tok)
}

func (s *Server) nodeAction(w http.ResponseWriter, r *http.Request, p *auth.Principal, fn func(ctx context.Context, id string) error) error {
	if err := s.requireCluster(); err != nil {
		return err
	}
	id := r.PathValue("nodeId")
	if id == engine.NodeID {
		return sandbox.ErrInvalid(errors.New("the controller's own node is drained with `tupac panic` or by freezing admissions"))
	}
	if err := fn(r.Context(), id); err != nil {
		if strings.Contains(err.Error(), "unknown node") {
			return sandbox.ErrNotFound("node", id)
		}
		return &sandbox.Problem{Type: "node/action-failed", Title: "Node action failed", Status: http.StatusConflict, Detail: err.Error()}
	}
	s.Bus.Publish("audit.node."+strings.ToLower(r.Method)+strings.TrimPrefix(r.URL.Path, "/v1/nodes/"+id), id, p.ID(), nil)
	nodes, _ := s.Cluster.Nodes(r.Context())
	for _, n := range nodes {
		if n.ID == id {
			return writeJSON(w, http.StatusOK, n)
		}
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Server) drainNode(w http.ResponseWriter, r *http.Request, p *auth.Principal) error {
	var req types.DrainRequest
	if r.ContentLength != 0 {
		if err := decodeJSON(r, &req); err != nil {
			return err
		}
	}
	return s.nodeAction(w, r, p, func(ctx context.Context, id string) error { return s.Cluster.SetCordoned(ctx, id, true, req.Sleep) })
}

func (s *Server) uncordonNode(w http.ResponseWriter, r *http.Request, p *auth.Principal) error {
	return s.nodeAction(w, r, p, func(ctx context.Context, id string) error { return s.Cluster.SetCordoned(ctx, id, false, false) })
}

func (s *Server) deleteNode(w http.ResponseWriter, r *http.Request, p *auth.Principal) error {
	force := r.URL.Query().Get("force") == "true"
	return s.nodeAction(w, r, p, func(ctx context.Context, id string) error { return s.Cluster.RemoveNode(ctx, id, force) })
}

// NodeReport describes this node for the controller's heartbeat (worker side).
func (s *Server) NodeReport(ctx context.Context) (types.Capacity, []types.Sandbox, []types.Preview, []types.Snapshot, []string, error) {
	c, err := s.localCapacity(ctx)
	if err != nil {
		return c, nil, nil, nil, nil, err
	}
	var sbs []types.Sandbox
	list, err := s.Engine.List(false)
	if err != nil {
		return c, nil, nil, nil, nil, err
	}
	for _, sb := range list {
		sbs = append(sbs, s.withQueue(sb))
	}
	var pvs []types.Preview
	if ps, err := s.Engine.ListPreviews(""); err == nil {
		for _, p := range ps {
			pvs = append(pvs, toPreview(p))
		}
	}
	var sns []types.Snapshot
	if l, err := s.Engine.ListSnapshots(""); err == nil {
		for _, sn := range l {
			sns = append(sns, toSnapshot(sn))
		}
	}
	var imgs []string
	if l, err := s.Engine.Images.List(); err == nil {
		for _, i := range l {
			imgs = append(imgs, i.OS+":"+image.NormalizeRef(i.Ref))
		}
	}
	return c, sbs, pvs, sns, imgs, nil
}

func readCloser(b []byte) io.ReadCloser { return io.NopCloser(bytes.NewReader(b)) }

func (s *Server) nodeName() string {
	h, err := os.Hostname()
	if err != nil {
		return engine.NodeID
	}
	return strings.TrimSuffix(h, ".local")
}

func (s *Server) version() string { return version.Get().Version }
