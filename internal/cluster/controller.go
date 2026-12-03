package cluster

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"

	clusterv1 "github.com/swissmarley/tupac/api/gen/cluster/v1"
	"github.com/swissmarley/tupac/internal/ids"
	"github.com/swissmarley/tupac/internal/state"
	"github.com/swissmarley/tupac/pkg/types"
)

// Store persists cluster membership (implemented by state.SQLiteStore).
type Store interface {
	SaveNode(state.Node) error
	GetNode(id string) (state.Node, error)
	ListNodes() ([]state.Node, error)
	DeleteNode(id string) error
	InsertJoinToken(id string, hash []byte, createdBy string, now, expires time.Time) error
	RedeemJoinToken(id string, hash []byte, nodeID string, now time.Time) error
	SetSandboxNode(sandboxID, nodeID string, now time.Time) error
	SandboxNodes() (map[string]string, error)
}

// Node states.
const (
	NodeReady    = "ready"
	NodeDraining = "draining"
	NodeDown     = "down"
)

// Controller accepts workers and tracks their telemetry.
type Controller struct {
	clusterv1.UnimplementedClusterServer

	CA        *CA
	Store     Store
	Log       *slog.Logger
	Version   string
	Heartbeat time.Duration
	DownAfter time.Duration
	// Endpoints returns the cluster endpoints (host:port) embedded in join tokens.
	Endpoints func() []string
	// Emit publishes controller events (node.joined, node.down, …) and forwarded worker
	// events (actor = node ID).
	Emit func(typ, subject, actor string, payload json.RawMessage)
	Now  func() time.Time

	mu         sync.RWMutex
	live       map[string]*liveNode
	placements map[string]string
	// observed: sandboxes reported through the data plane, kept until a heartbeat taken
	// after their creation lists them (a heartbeat in flight may predate them).
	observed map[string]observation
}

type observation struct {
	node string
	sb   types.Sandbox
	at   time.Time
}

const observeGrace = 30 * time.Second

type liveNode struct {
	rec       state.Node
	connected bool
	lastSeen  time.Time
	down      bool
	send      chan *clusterv1.ControllerMessage
	capacity  *types.Capacity
	sandboxes []types.Sandbox
	previews  []types.Preview
	snapshots []types.Snapshot
	images    []string
	frozen    bool
	pending   map[string]chan string
}

// NewController builds a controller over store.
func NewController(ca *CA, store Store, log *slog.Logger) (*Controller, error) {
	c := &Controller{CA: ca, Store: store, Log: log, Heartbeat: 5 * time.Second, DownAfter: 30 * time.Second,
		Now: time.Now, live: map[string]*liveNode{}, placements: map[string]string{}, observed: map[string]observation{}}
	nodes, err := store.ListNodes()
	if err != nil {
		return nil, err
	}
	for _, n := range nodes {
		c.live[n.ID] = &liveNode{rec: n, lastSeen: n.LastSeen, down: true, pending: map[string]chan string{}}
	}
	if c.placements, err = store.SandboxNodes(); err != nil {
		return nil, err
	}
	return c, nil
}

func (c *Controller) emit(typ, subject string, payload any) {
	if c.Emit == nil {
		return
	}
	b, _ := json.Marshal(payload)
	c.Emit(typ, subject, "", b)
}

// ServerTLS is the TLS configuration of the cluster gRPC listener: the controller cert, and
// client certificates verified against the cluster CA when presented (Join has none).
func (c *CA) ServerTLS() *tls.Config {
	return &tls.Config{
		MinVersion: tls.VersionTLS13,
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
			return c.ControllerCertificate()
		},
		ClientAuth: tls.VerifyClientCertIfGiven,
		ClientCAs:  c.Pool(),
		NextProtos: []string{"h2"},
	}
}

// GRPCServer returns a gRPC server serving this controller.
func (c *Controller) GRPCServer() *grpc.Server {
	s := grpc.NewServer(grpc.Creds(credentials.NewTLS(c.CA.ServerTLS())))
	clusterv1.RegisterClusterServer(s, c)
	return s
}

// CreateJoinToken mints a one-time join token valid for ttl.
func (c *Controller) CreateJoinToken(createdBy string, ttl time.Duration) (types.JoinToken, error) {
	if ttl <= 0 {
		ttl = time.Hour
	}
	if ttl > 7*24*time.Hour {
		return types.JoinToken{}, errors.New("ttl must be at most 7 days")
	}
	var eps []string
	if c.Endpoints != nil {
		eps = c.Endpoints()
	}
	if len(eps) == 0 {
		return types.JoinToken{}, errors.New("the controller has no cluster endpoint yet (cluster.listen; with tailscale:<port> wait until Tailscale is up)")
	}
	id, secret := ids.New("jtk"), newSecret()
	now := c.Now().UTC()
	if err := c.Store.InsertJoinToken(id, hashSecret(secret), createdBy, now, now.Add(ttl)); err != nil {
		return types.JoinToken{}, err
	}
	tok := encodeToken(tokenBody{ID: id, Secret: secret, CA: c.CA.Fingerprint(), Endpoints: eps})
	return types.JoinToken{Token: tok, ExpiresAt: now.Add(ttl), Command: "sudo tupac node join --token " + tok}, nil
}

// Join implements clusterv1.ClusterServer.
func (c *Controller) Join(ctx context.Context, req *clusterv1.JoinRequest) (*clusterv1.JoinResponse, error) {
	nodeID := ids.New("node")
	now := c.Now().UTC()
	if err := c.Store.RedeemJoinToken(req.TokenId, hashSecret(req.Secret), nodeID, now); err != nil {
		c.Log.Warn("cluster join refused", "token", req.TokenId, "err", err)
		return nil, status.Error(codes.PermissionDenied, err.Error())
	}
	certPEM, err := c.CA.SignCSR(req.CsrDer, nodeID)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	name := req.Name
	if name == "" {
		name = nodeID
	}
	rec := state.Node{ID: nodeID, Name: name, APIURL: req.ApiUrl, JoinedAt: now}
	if err := c.Store.SaveNode(rec); err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	c.mu.Lock()
	c.live[nodeID] = &liveNode{rec: rec, down: true, pending: map[string]chan string{}}
	c.mu.Unlock()
	c.Log.Info("node joined", "node", nodeID, "name", name, "api", req.ApiUrl)
	c.emit("node.joined", nodeID, map[string]any{"name": name, "apiUrl": req.ApiUrl})
	return &clusterv1.JoinResponse{NodeId: nodeID, CertPem: certPEM, CaPem: c.CA.PEM(), HeartbeatMs: uint32(c.Heartbeat / time.Millisecond)}, nil
}

func peerNodeID(ctx context.Context, ca *CA) (string, error) {
	p, ok := peer.FromContext(ctx)
	if !ok {
		return "", errors.New("no peer")
	}
	ti, ok := p.AuthInfo.(credentials.TLSInfo)
	if !ok || len(ti.State.PeerCertificates) == 0 {
		return "", errors.New("client certificate required")
	}
	var raw [][]byte
	for _, c := range ti.State.PeerCertificates {
		raw = append(raw, c.Raw)
	}
	uri, err := PeerID(raw, ca.Pool())
	if err != nil {
		return "", err
	}
	id := NodeIDFromURI(uri)
	if id == "" {
		return "", errors.New("not a node certificate")
	}
	return id, nil
}

// Session implements clusterv1.ClusterServer.
func (c *Controller) Session(stream clusterv1.Cluster_SessionServer) error {
	nodeID, err := peerNodeID(stream.Context(), c.CA)
	if err != nil {
		return status.Error(codes.Unauthenticated, err.Error())
	}
	c.mu.Lock()
	ln, ok := c.live[nodeID]
	if !ok || ln.rec.Removed {
		c.mu.Unlock()
		return status.Error(codes.PermissionDenied, "node "+nodeID+" is not a member of this cluster")
	}
	send := make(chan *clusterv1.ControllerMessage, 32)
	// Welcome is always the first message: queue it before anyone can see the channel.
	send <- &clusterv1.ControllerMessage{Msg: &clusterv1.ControllerMessage_Welcome{Welcome: &clusterv1.Welcome{NodeId: nodeID, HeartbeatMs: uint32(c.Heartbeat / time.Millisecond)}}}
	if ln.rec.Cordoned { // re-apply a drain the worker may have missed
		send <- &clusterv1.ControllerMessage{Msg: &clusterv1.ControllerMessage_Command{Command: &clusterv1.Command{Id: ids.New("cmd"), Kind: "drain"}}}
	}
	ln.send, ln.connected, ln.lastSeen = send, true, c.Now()
	wasDown := ln.down
	ln.down = false
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		if ln.send == send {
			ln.connected, ln.send = false, nil
		}
		c.mu.Unlock()
		c.Log.Info("node session ended", "node", nodeID)
	}()
	if wasDown {
		c.emit("node.up", nodeID, map[string]any{"name": ln.rec.Name})
	}
	c.Log.Info("node session started", "node", nodeID)

	ctx := stream.Context()
	errc := make(chan error, 1)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case m := <-send:
				if err := stream.Send(m); err != nil {
					errc <- err
					return
				}
			}
		}
	}()
	for {
		select {
		case err := <-errc:
			return err
		default:
		}
		m, err := stream.Recv()
		if err != nil {
			return err
		}
		c.handle(nodeID, ln, m, send)
	}
}

func (c *Controller) handle(nodeID string, ln *liveNode, m *clusterv1.WorkerMessage, send chan *clusterv1.ControllerMessage) {
	now := c.Now()
	switch x := m.Msg.(type) {
	case *clusterv1.WorkerMessage_Hello:
		c.mu.Lock()
		ln.lastSeen = now
		changed := ln.rec.APIURL != x.Hello.ApiUrl || ln.rec.Version != x.Hello.Version || (x.Hello.Name != "" && ln.rec.Name != x.Hello.Name)
		ln.rec.APIURL, ln.rec.Version = x.Hello.ApiUrl, x.Hello.Version
		if x.Hello.Name != "" {
			ln.rec.Name = x.Hello.Name
		}
		rec := ln.rec
		c.mu.Unlock()
		if changed {
			_ = c.Store.SaveNode(rec)
		}
	case *clusterv1.WorkerMessage_Heartbeat:
		hb := x.Heartbeat
		var capy types.Capacity
		var sbs []types.Sandbox
		var pvs []types.Preview
		var sns []types.Snapshot
		_ = json.Unmarshal(hb.CapacityJson, &capy)
		_ = json.Unmarshal(hb.SandboxesJson, &sbs)
		_ = json.Unmarshal(hb.PreviewsJson, &pvs)
		_ = json.Unmarshal(hb.SnapshotsJson, &sns)
		for i := range sbs {
			sbs[i].NodeID = nodeID
		}
		c.mu.Lock()
		listed := map[string]bool{}
		for _, sb := range sbs {
			listed[sb.ID] = true
		}
		for id, o := range c.observed {
			switch {
			case o.node != nodeID:
			case listed[id] || now.Sub(o.at) > observeGrace:
				delete(c.observed, id)
			default:
				sbs = append(sbs, o.sb) // not in this (older) heartbeat yet
			}
		}
		if ln.down {
			ln.down = false
			defer c.emit("node.up", nodeID, map[string]any{"name": ln.rec.Name})
		}
		ln.lastSeen, ln.capacity, ln.sandboxes, ln.previews, ln.snapshots, ln.images, ln.frozen = now, &capy, sbs, pvs, sns, hb.Images, hb.Frozen
		var newPl []string
		present := map[string]bool{}
		for _, sb := range sbs {
			present[sb.ID] = true
			if c.placements[sb.ID] != nodeID {
				c.placements[sb.ID] = nodeID
				newPl = append(newPl, sb.ID)
			}
		}
		var gone []string
		for id, n := range c.placements {
			if n == nodeID && !present[id] {
				delete(c.placements, id)
				gone = append(gone, id)
			}
		}
		saveSeen := now.Sub(ln.rec.LastSeen) > time.Minute
		if saveSeen {
			ln.rec.LastSeen = now
		}
		rec := ln.rec
		c.mu.Unlock()
		for _, id := range newPl {
			_ = c.Store.SetSandboxNode(id, nodeID, now)
		}
		for _, id := range gone {
			_ = c.Store.SetSandboxNode(id, "", now)
		}
		if saveSeen {
			_ = c.Store.SaveNode(rec)
		}
	case *clusterv1.WorkerMessage_Renew:
		certPEM, err := c.CA.SignCSR(x.Renew.CsrDer, nodeID)
		if err != nil {
			c.Log.Warn("node certificate renewal refused", "node", nodeID, "err", err)
			return
		}
		send <- &clusterv1.ControllerMessage{Msg: &clusterv1.ControllerMessage_Renewed{Renewed: &clusterv1.Renewed{CertPem: certPEM}}}
	case *clusterv1.WorkerMessage_Events:
		var evs []types.Event
		if json.Unmarshal(x.Events.EventsJson, &evs) == nil && c.Emit != nil {
			for _, e := range evs {
				c.Emit(e.Type, e.Subject, "node:"+nodeID, e.Payload)
			}
		}
	case *clusterv1.WorkerMessage_Result:
		c.mu.Lock()
		ch := ln.pending[x.Result.Id]
		delete(ln.pending, x.Result.Id)
		c.mu.Unlock()
		if ch != nil {
			ch <- x.Result.Error
		}
	}
}

// Monitor marks nodes down when heartbeats stop (run in the background).
func (c *Controller) Monitor(ctx context.Context) {
	t := time.NewTicker(c.Heartbeat)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		now := c.Now()
		var down []*liveNode
		c.mu.Lock()
		for _, ln := range c.live {
			if !ln.down && now.Sub(ln.lastSeen) > c.DownAfter {
				ln.down = true
				down = append(down, ln)
			}
		}
		c.mu.Unlock()
		for _, ln := range down {
			c.Log.Warn("node down: no heartbeat", "node", ln.rec.ID, "after", c.DownAfter)
			c.emit("node.down", ln.rec.ID, map[string]any{"name": ln.rec.Name, "lastSeen": ln.lastSeen})
		}
	}
}

// Command sends a command to a connected node and waits for its result.
func (c *Controller) Command(ctx context.Context, nodeID, kind, arg string) error {
	c.mu.Lock()
	ln, ok := c.live[nodeID]
	if !ok {
		c.mu.Unlock()
		return ErrUnknownNode
	}
	if ln.send == nil || ln.down {
		c.mu.Unlock()
		return ErrNodeUnreachable
	}
	id := ids.New("cmd")
	ch := make(chan string, 1)
	ln.pending[id] = ch
	send := ln.send
	c.mu.Unlock()
	select {
	case send <- &clusterv1.ControllerMessage{Msg: &clusterv1.ControllerMessage_Command{Command: &clusterv1.Command{Id: id, Kind: kind, Arg: arg}}}:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case e := <-ch:
		if e != "" {
			return errors.New(e)
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(2 * time.Minute):
		return fmt.Errorf("node %s did not answer %s", nodeID, kind)
	}
}

// Errors.
var (
	ErrUnknownNode     = errors.New("unknown node")
	ErrNodeUnreachable = errors.New("node is unreachable")
)

// Broadcast sends a command to every connected node, returning per-node errors.
func (c *Controller) Broadcast(ctx context.Context, kind, arg string) map[string]error {
	c.mu.RLock()
	var targets []string
	for id, ln := range c.live {
		if ln.send != nil && !ln.down {
			targets = append(targets, id)
		}
	}
	c.mu.RUnlock()
	out := map[string]error{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, id := range targets {
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			err := c.Command(ctx, id, kind, arg)
			mu.Lock()
			out[id] = err
			mu.Unlock()
		}(id)
	}
	wg.Wait()
	return out
}

// SetCordoned marks a node as (not) accepting new sandboxes and tells it.
func (c *Controller) SetCordoned(ctx context.Context, nodeID string, cordon, sleep bool) error {
	c.mu.Lock()
	ln, ok := c.live[nodeID]
	if !ok {
		c.mu.Unlock()
		return ErrUnknownNode
	}
	ln.rec.Cordoned = cordon
	rec := ln.rec
	c.mu.Unlock()
	if err := c.Store.SaveNode(rec); err != nil {
		return err
	}
	kind, arg := "uncordon", ""
	if cordon {
		kind = "drain"
		if sleep {
			arg = "sleep"
		}
	}
	c.emit("node."+kind, nodeID, map[string]any{"sleep": sleep})
	if err := c.Command(ctx, nodeID, kind, arg); err != nil && !errors.Is(err, ErrNodeUnreachable) {
		return err
	}
	return nil
}

// Remove deletes a drained node without sandboxes from the cluster.
func (c *Controller) Remove(ctx context.Context, nodeID string, force bool) error {
	c.mu.Lock()
	ln, ok := c.live[nodeID]
	if !ok {
		c.mu.Unlock()
		return ErrUnknownNode
	}
	if !force && (!ln.rec.Cordoned || len(ln.sandboxes) > 0) {
		c.mu.Unlock()
		return errors.New("drain the node and remove its sandboxes first (or force)")
	}
	ln.rec.Removed = true
	send := ln.send
	delete(c.live, nodeID)
	for id, n := range c.placements {
		if n == nodeID {
			delete(c.placements, id)
		}
	}
	c.mu.Unlock()
	if send != nil {
		select {
		case send <- &clusterv1.ControllerMessage{Msg: &clusterv1.ControllerMessage_Command{Command: &clusterv1.Command{Id: ids.New("cmd"), Kind: "remove"}}}:
		default:
		}
	}
	c.emit("node.removed", nodeID, nil)
	return c.Store.DeleteNode(nodeID)
}

// RemoteNode is the controller's view of a worker (for routing and placement).
type RemoteNode struct {
	Node      types.Node
	Sandboxes []types.Sandbox
	Previews  []types.Preview
	Snapshots []types.Snapshot
	Images    []string
}

// Nodes returns every remote node's current view, sorted by join time.
func (c *Controller) Nodes() []RemoteNode {
	now := c.Now()
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make([]RemoteNode, 0, len(c.live))
	for _, ln := range c.live {
		out = append(out, c.view(ln, now))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Node.JoinedAt.Before(out[j].Node.JoinedAt) })
	return out
}

// NodeView returns one node.
func (c *Controller) NodeView(id string) (RemoteNode, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	ln, ok := c.live[id]
	if !ok {
		return RemoteNode{}, false
	}
	return c.view(ln, c.Now()), true
}

func (c *Controller) view(ln *liveNode, now time.Time) RemoteNode {
	st := NodeReady
	switch {
	case ln.down || now.Sub(ln.lastSeen) > c.DownAfter:
		st = NodeDown
	case ln.rec.Cordoned:
		st = NodeDraining
	}
	n := types.Node{ID: ln.rec.ID, Name: ln.rec.Name, State: st, APIURL: ln.rec.APIURL, Version: ln.rec.Version,
		Cordoned: ln.rec.Cordoned, Frozen: ln.frozen, JoinedAt: ln.rec.JoinedAt, Capacity: ln.capacity, Sandboxes: len(ln.sandboxes)}
	if !ln.lastSeen.IsZero() {
		t := ln.lastSeen.UTC()
		n.LastSeen = &t
	}
	sbs := append([]types.Sandbox(nil), ln.sandboxes...)
	if st == NodeDown {
		for i := range sbs {
			sbs[i].StateReason = "node down; last reported " + sbs[i].State
			sbs[i].State = "unknown"
		}
	}
	return RemoteNode{Node: n, Sandboxes: sbs, Previews: ln.previews, Snapshots: ln.snapshots, Images: ln.images}
}

// Locate returns the node holding a sandbox (by ID, or by name among remote sandboxes).
func (c *Controller) Locate(idOrName string) (nodeID string, sb *types.Sandbox, ok bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if n, found := c.placements[idOrName]; found {
		if ln := c.live[n]; ln != nil {
			for i := range ln.sandboxes {
				if ln.sandboxes[i].ID == idOrName {
					s := ln.sandboxes[i]
					return n, &s, true
				}
			}
			return n, nil, true
		}
	}
	for n, ln := range c.live {
		for i := range ln.sandboxes {
			if ln.sandboxes[i].Name == idOrName && idOrName != "" {
				s := ln.sandboxes[i]
				return n, &s, true
			}
		}
	}
	return "", nil, false
}

// LocateSnapshot returns the node holding a snapshot.
func (c *Controller) LocateSnapshot(id string) (string, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	for n, ln := range c.live {
		for _, s := range ln.snapshots {
			if s.ID == id {
				return n, true
			}
		}
	}
	return "", false
}

// Place records that a sandbox was created on a node (before its first heartbeat).
func (c *Controller) Place(sandboxID, nodeID string) {
	c.mu.Lock()
	c.placements[sandboxID] = nodeID
	c.mu.Unlock()
	_ = c.Store.SetSandboxNode(sandboxID, nodeID, c.Now())
}

// Observe records a sandbox a node just reported through the data plane (e.g. the
// response to a create), so it is addressable by name before the next heartbeat.
func (c *Controller) Observe(nodeID string, sb types.Sandbox) {
	sb.NodeID = nodeID
	c.mu.Lock()
	c.observed[sb.ID] = observation{node: nodeID, sb: sb, at: c.Now()}
	if ln, ok := c.live[nodeID]; ok {
		replaced := false
		for i := range ln.sandboxes {
			if ln.sandboxes[i].ID == sb.ID {
				ln.sandboxes[i], replaced = sb, true
			}
		}
		if !replaced {
			ln.sandboxes = append(ln.sandboxes, sb)
		}
	}
	c.mu.Unlock()
	c.Place(sb.ID, nodeID)
}

// APIURL returns a node's API URL.
func (c *Controller) APIURL(nodeID string) (string, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	ln, ok := c.live[nodeID]
	if !ok {
		return "", ErrUnknownNode
	}
	if ln.down || ln.rec.APIURL == "" {
		return "", ErrNodeUnreachable
	}
	return ln.rec.APIURL, nil
}
