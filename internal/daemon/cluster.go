package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	clusterv1 "github.com/swissmarley/tupac/api/gen/cluster/v1"
	"github.com/swissmarley/tupac/internal/auth"
	"github.com/swissmarley/tupac/internal/cluster"
	"github.com/swissmarley/tupac/internal/engine"
	"github.com/swissmarley/tupac/internal/image"
	"github.com/swissmarley/tupac/internal/sandbox"
	"github.com/swissmarley/tupac/internal/version"
	"github.com/swissmarley/tupac/pkg/types"
)

// setupCluster makes this daemon a worker (if it has joined a cluster) or a controller
// (role all/controller with cluster.listen set).
func (d *Daemon) setupCluster() error {
	stateDir := d.Engine.Storage.Layout.State()
	id, err := cluster.LoadIdentity(cluster.IdentityDir(stateDir))
	switch {
	case err == nil:
		if d.Cfg.Server.Role == "controller" {
			return errors.New("this host joined a cluster as a worker but server.role = controller")
		}
		d.Identity = id
		d.API.NodeID = id.NodeID
		d.Log.Info("cluster worker", "node", id.NodeID, "controllers", id.Endpoints)
		return nil
	case !errors.Is(err, os.ErrNotExist):
		return err
	}
	if d.Cfg.Server.Role == "worker" {
		d.Log.Warn("server.role = worker but this host has not joined a cluster: run `tupac node join`")
		return nil
	}
	if len(d.Cfg.Cluster.Listen) == 0 {
		return nil
	}
	ca, err := cluster.OpenCA(filepath.Join(stateDir, "cluster-ca"))
	if err != nil {
		return err
	}
	ctrl, err := cluster.NewController(ca, d.Store, d.Log)
	if err != nil {
		return err
	}
	ctrl.Version = version.Get().Version
	ctrl.Heartbeat, ctrl.DownAfter = d.Cfg.Cluster.Heartbeat.D(), d.Cfg.Cluster.DownAfter.D()
	ctrl.Emit = func(typ, subject, actor string, payload json.RawMessage) {
		d.Bus.Publish(typ, subject, actor, payload)
	}
	ctrl.Endpoints = func() []string {
		d.mu.Lock()
		defer d.mu.Unlock()
		return append([]string(nil), d.ClusterAddrs...)
	}
	d.Ctrl, d.DP = ctrl, cluster.NewDataPlane(ctrl)
	d.refreshControllerIPs()
	d.API.Cluster = &router{d: d}
	d.Proxy.Backend = &clusterBackend{d: d}
	return nil
}

func (d *Daemon) refreshControllerIPs() {
	if d.Ctrl == nil {
		return
	}
	ips := []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback}
	if d.TS != nil {
		for _, a := range d.TS.Addrs() {
			ips = append(ips, a.AsSlice())
		}
	}
	d.Ctrl.CA.SetControllerIPs(ips)
}

// listenCluster binds local cluster listeners; tailnet ones are added to d.pending.
func (d *Daemon) listenCluster() error {
	if d.Ctrl != nil {
		for _, spec := range d.Cfg.Cluster.Listen {
			if port, ok := tailnetPort(spec); ok {
				d.pending = append(d.pending, pendingListener{"cluster", port})
				continue
			}
			l, err := net.Listen("tcp", spec)
			if err != nil {
				return err
			}
			d.clusterLs = append(d.clusterLs, l)
			d.ClusterAddrs = append(d.ClusterAddrs, l.Addr().String())
		}
	}
	if d.Identity != nil {
		for _, spec := range d.Cfg.Cluster.WorkerListen {
			if port, ok := tailnetPort(spec); ok {
				d.pending = append(d.pending, pendingListener{"worker", port})
				continue
			}
			l, err := net.Listen("tcp", spec)
			if err != nil {
				return err
			}
			d.workerLs = append(d.workerLs, l)
		}
	}
	return nil
}

// serveCluster starts the controller's gRPC server and the worker's API listener/session.
func (d *Daemon) serveCluster(ctx context.Context, apiHandler http.Handler, track func(*http.Server, net.Listener)) {
	if d.Ctrl != nil {
		d.grpc = d.Ctrl.GRPCServer()
		for _, l := range d.clusterLs {
			go func(l net.Listener) { _ = d.grpc.Serve(l) }(l)
			d.Log.Info("listening", "addr", "tcp://"+l.Addr().String(), "role", "cluster")
		}
		go d.Ctrl.Monitor(ctx)
	}
	if d.Identity != nil {
		for _, l := range d.workerLs {
			d.serveWorkerAPI(ctx, apiHandler, track, l, "https://"+l.Addr().String())
		}
	}
}

// bindTailnetCluster handles "cluster"/"worker" pending listeners once Tailscale is up.
func (d *Daemon) bindTailnetCluster(ctx context.Context, p pendingListener, apiHandler http.Handler, track func(*http.Server, net.Listener)) bool {
	switch p.kind {
	case "cluster":
		l, err := d.TS.Listen(p.port)
		if err != nil {
			d.Log.Error("tailnet cluster listener", "err", err)
			return true
		}
		d.refreshControllerIPs()
		d.mu.Lock()
		for _, a := range d.TS.Addrs() {
			if a.Is4() {
				d.ClusterAddrs = append(d.ClusterAddrs, netip.AddrPortFrom(a, uint16(p.port)).String())
			}
		}
		if d.TS.DNSName() != "" {
			d.ClusterAddrs = append(d.ClusterAddrs, net.JoinHostPort(d.TS.DNSName(), strconv.Itoa(p.port)))
		}
		d.mu.Unlock()
		go func() { _ = d.grpc.Serve(l) }()
		d.Log.Info("listening", "addr", "tailnet tcp :"+strconv.Itoa(p.port), "role", "cluster")
		return true
	case "worker":
		l, err := d.TS.Listen(p.port)
		if err != nil {
			d.Log.Error("tailnet worker listener", "err", err)
			return true
		}
		url := ""
		for _, a := range d.TS.Addrs() {
			if a.Is4() {
				url = "https://" + netip.AddrPortFrom(a, uint16(p.port)).String()
			}
		}
		d.serveWorkerAPI(ctx, apiHandler, track, l, url)
		return true
	}
	return false
}

// serveWorkerAPI serves the full API to the controller over mTLS and starts the Session.
func (d *Daemon) serveWorkerAPI(ctx context.Context, apiHandler http.Handler, track func(*http.Server, net.Listener), l net.Listener, url string) {
	if d.Cfg.Cluster.Advertise != "" {
		url = d.Cfg.Cluster.Advertise
	}
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The TLS layer only admits the controller; act on behalf of the caller it names.
		actor := r.Header.Get("X-Tupac-Actor")
		p := &auth.Principal{Name: "controller", Scopes: []string{auth.ScopeAdmin}}
		if actor != "" {
			p.Name = "controller:" + actor
		}
		r.Header.Del("Authorization")
		apiHandler.ServeHTTP(w, r.WithContext(auth.WithPrincipal(r.Context(), p)))
	})
	track(&http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute}, tlsListener(l, d.Identity.ServerTLS()))
	d.Log.Info("listening", "addr", url, "role", "worker-api")
	d.mu.Lock()
	started := d.workerStarted
	d.workerStarted = true
	d.mu.Unlock()
	if started {
		return
	}
	w := &cluster.Worker{ID: d.Identity, Log: d.Log, Version: version.Get().Version, APIURL: url,
		Report: d.heartbeat, Handle: d.handleCommand,
		Events: func() (<-chan types.Event, func()) {
			ch, stop := d.Bus.Subscribe(1024)
			out := make(chan types.Event, 1024)
			go func() {
				defer close(out)
				for e := range ch {
					out <- types.Event{Seq: e.Seq, Time: e.Time, Type: e.Type, Subject: e.Subject, Actor: e.Actor, Payload: e.Payload}
				}
			}()
			return out, stop
		},
		OnRemoved: func() {
			d.Log.Warn("removed from the cluster: forgetting the cluster identity")
			_ = d.Identity.Leave()
		},
	}
	d.Worker = w
	go w.Run(ctx)
}

func (d *Daemon) heartbeat(ctx context.Context) (*clusterv1.Heartbeat, error) {
	c, sbs, pvs, sns, imgs, err := d.API.NodeReport(ctx)
	if err != nil {
		return nil, err
	}
	hb := &clusterv1.Heartbeat{Images: imgs, Frozen: c.Frozen}
	hb.CapacityJson, _ = json.Marshal(c)
	hb.SandboxesJson, _ = json.Marshal(sbs)
	hb.PreviewsJson, _ = json.Marshal(pvs)
	hb.SnapshotsJson, _ = json.Marshal(sns)
	return hb, nil
}

func (d *Daemon) handleCommand(ctx context.Context, kind, arg string) error {
	e := d.Engine
	switch kind {
	case "drain":
		e.Freeze(true)
		if arg == "sleep" {
			list, _ := e.List(false)
			for _, sb := range list {
				if sb.State == sandbox.Running {
					if _, err := e.Sleep(ctx, sb.ID); err != nil {
						d.Log.Warn("drain: sleep", "sandbox", sb.ID, "err", err)
					}
				}
			}
		}
		d.Bus.Publish("node.drained", engine.NodeID, "controller", map[string]any{"sleep": arg == "sleep"})
	case "uncordon":
		if e.KillSwitch() == nil {
			e.Freeze(false)
		}
		e.DispatchQueue(ctx)
	case "killswitch":
		_, err := e.EngageKillSwitch(ctx, arg)
		return err
	case "release":
		if e.KillSwitch() != nil || e.Frozen() {
			return e.ReleaseKillSwitch(ctx)
		}
	default:
		return errors.New("unknown command " + kind)
	}
	return nil
}

// router implements api.ClusterRouter on the controller.
type router struct{ d *Daemon }

func (r *router) Locate(id string) (string, *types.Sandbox, bool) { return r.d.Ctrl.Locate(id) }
func (r *router) LocateSnapshot(id string) (string, bool)         { return r.d.Ctrl.LocateSnapshot(id) }

func (r *router) Forward(w http.ResponseWriter, req *http.Request, nodeID, actor string) error {
	var modify func(*http.Response) error
	if req.Method == http.MethodPost && req.URL.Path == "/v1/sandboxes" {
		modify = func(resp *http.Response) error { // remember where the new sandbox lives
			if resp.StatusCode/100 != 2 {
				return nil
			}
			b, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
			resp.Body.Close()
			if err != nil {
				return err
			}
			resp.Body = io.NopCloser(bytes.NewReader(b))
			var sb types.Sandbox
			if json.Unmarshal(b, &sb) == nil && sb.ID != "" {
				r.d.Ctrl.Observe(nodeID, sb)
			}
			return nil
		}
	}
	return r.d.DP.Forward(w, req, nodeID, actor, modify)
}

func (r *router) Place(ctx context.Context, req types.CreateSandboxRequest) (string, error) {
	d := r.d
	if req.Source != nil && req.Source.Snapshot != "" { // clones live next to their snapshot
		if _, err := d.Engine.GetSnapshot(req.Source.Snapshot); err == nil {
			return "", nil
		}
		if n, ok := d.Ctrl.LocateSnapshot(req.Source.Snapshot); ok {
			return n, nil
		}
		return "", nil
	}
	nodes := d.Ctrl.Nodes()
	if len(nodes) == 0 && d.Cfg.Server.Role != "controller" {
		return "", nil // single node: the local engine admits (detailed 429s, queueing)
	}
	osName := req.OS
	ref := image.NormalizeRef(req.Image)
	if osName == "" {
		if img, err := d.Engine.Images.Get(req.Image); err == nil {
			osName = img.OS
		} else {
			for _, n := range nodes {
				for _, i := range n.Images {
					if o, rf, ok := strings.Cut(i, ":"); ok && rf == ref {
						osName = o
					}
				}
			}
		}
	}
	if osName == "" {
		osName = "linux"
	}
	mem := req.Resources.MemoryMiB << 20
	if mem == 0 {
		mem = uint64(d.Cfg.Compute.Linux.DefaultMemory)
		if osName == "macos" {
			mem = uint64(d.Cfg.Compute.MacOS.DefaultMemory)
		}
	}
	var cands []cluster.Candidate
	if d.Cfg.Server.Role != "controller" {
		if local, err := d.API.LocalNode(ctx); err == nil && local.Capacity != nil {
			c := cluster.Candidate{NodeID: local.ID, Local: true, Capacity: *local.Capacity, Sandboxes: local.Sandboxes}
			if imgs, err := d.Engine.Images.List(); err == nil {
				for _, i := range imgs {
					c.Images = append(c.Images, i.OS+":"+image.NormalizeRef(i.Ref))
				}
			}
			cands = append(cands, c)
		}
	}
	for _, n := range nodes {
		if n.Node.State != cluster.NodeReady || n.Node.Capacity == nil {
			continue
		}
		cands = append(cands, cluster.Candidate{NodeID: n.Node.ID, Capacity: *n.Node.Capacity, Images: n.Images, Sandboxes: n.Node.Sandboxes})
	}
	pin := req.Scheduling.Node
	if pin != "" {
		for _, n := range nodes {
			if n.Node.Name == pin {
				pin = n.Node.ID
			}
		}
		if local, err := d.API.LocalNode(ctx); err == nil && local.Name == pin {
			pin = local.ID
		}
	}
	best, err := cluster.Place(cands, cluster.PlacementRequest{OS: osName, Image: ref, MemoryBytes: mem, Node: pin,
		Queue: req.Scheduling.OnCapacity == "queue"})
	if errors.Is(err, cluster.ErrNoCapacity) {
		return "", &sandbox.Problem{Type: "capacity/cluster-exhausted", Title: "No node has capacity", Status: http.StatusTooManyRequests,
			Detail: "every node is at capacity for " + osName + " sandboxes (macOS: 2 VMs per Mac); retry later or use scheduling.onCapacity = queue"}
	}
	if err != nil {
		return "", &sandbox.Problem{Type: sandbox.ProblemNoCapableNode, Title: "No capable node", Status: http.StatusUnprocessableEntity, Detail: err.Error()}
	}
	if best.Local {
		return "", nil
	}
	return best.NodeID, nil
}

func (r *router) EnsureImage(ctx context.Context, nodeID, ref, actor string) error {
	n, ok := r.d.Ctrl.NodeView(nodeID)
	if !ok {
		return cluster.ErrUnknownNode
	}
	norm := image.NormalizeRef(ref)
	for _, i := range n.Images {
		if _, rf, _ := strings.Cut(i, ":"); rf == norm {
			return nil
		}
	}
	base, err := r.d.Ctrl.APIURL(nodeID)
	if err != nil {
		return err
	}
	body, _ := json.Marshal(types.PullImageRequest{Ref: ref})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/v1/images?wait=true&timeout=10m", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Tupac-Via", "controller")
	req.Header.Set("X-Tupac-Actor", actor)
	resp, err := r.d.DP.Client(nodeID).Do(req)
	if err != nil {
		return &sandbox.Problem{Type: "node/unreachable", Title: "Node unreachable", Status: http.StatusBadGateway, Detail: err.Error()}
	}
	defer resp.Body.Close()
	var op types.Operation
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode/100 != 2 || json.Unmarshal(b, &op) != nil || op.Status != "succeeded" {
		detail := op.Error
		if detail == "" {
			detail = strings.TrimSpace(string(b))
		}
		return &sandbox.Problem{Type: "image/pull-failed", Title: "Image pull on node failed", Status: http.StatusBadGateway,
			Detail: "node " + nodeID + ": " + detail}
	}
	return nil
}

func (r *router) RemoteSandboxes() []types.Sandbox {
	var out []types.Sandbox
	for _, n := range r.d.Ctrl.Nodes() {
		out = append(out, n.Sandboxes...)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out
}

func (r *router) RemoteSnapshots() []types.Snapshot {
	var out []types.Snapshot
	for _, n := range r.d.Ctrl.Nodes() {
		out = append(out, n.Snapshots...)
	}
	return out
}

func (r *router) Nodes(ctx context.Context) ([]types.Node, error) {
	local, err := r.d.API.LocalNode(ctx)
	if err != nil {
		return nil, err
	}
	if r.d.Cfg.Server.Role == "controller" {
		local.State = "controller"
	}
	out := []types.Node{local}
	for _, n := range r.d.Ctrl.Nodes() {
		out = append(out, n.Node)
	}
	return out, nil
}

func (r *router) JoinToken(by string, ttl time.Duration) (types.JoinToken, error) {
	return r.d.Ctrl.CreateJoinToken(by, ttl)
}

func (r *router) SetCordoned(ctx context.Context, id string, cordon, sleep bool) error {
	return r.d.Ctrl.SetCordoned(ctx, id, cordon, sleep)
}

func (r *router) RemoveNode(ctx context.Context, id string, force bool) error {
	return r.d.Ctrl.Remove(ctx, id, force)
}

func (r *router) RemotePreview(sandboxID, previewID string) (*sandbox.Preview, bool) {
	node, _, ok := r.d.Ctrl.Locate(sandboxID)
	if !ok {
		return nil, false
	}
	n, _ := r.d.Ctrl.NodeView(node)
	pvs := n.Previews
	if !hasPreview(pvs, previewID) { // newer than the last heartbeat: ask the node
		if fresh, err := r.fetchPreviews(node, sandboxID); err == nil {
			pvs = fresh
		}
	}
	for _, pv := range pvs {
		if pv.SandboxID == sandboxID && pv.ID == previewID {
			p := &sandbox.Preview{ID: pv.ID, SandboxID: sandboxID, Port: pv.Port, Access: pv.Access, CreatedAt: pv.CreatedAt}
			p.Hostname, p.URL = r.d.Engine.PreviewHostname(sandboxID, pv.Port)
			return p, true
		}
	}
	return nil, false
}

func hasPreview(ps []types.Preview, id string) bool {
	for _, p := range ps {
		if p.ID == id {
			return true
		}
	}
	return false
}

func (r *router) fetchPreviews(node, sandboxID string) ([]types.Preview, error) {
	base, err := r.d.Ctrl.APIURL(node)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/v1/sandboxes/"+sandboxID+"/previews", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Tupac-Via", "controller")
	resp, err := r.d.DP.Client(node).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out types.PreviewList
	if resp.StatusCode != http.StatusOK {
		return nil, errors.New(resp.Status)
	}
	return out.Items, json.NewDecoder(resp.Body).Decode(&out)
}

func (r *router) KillSwitch(ctx context.Context, mode string) map[string]error {
	if mode == "" {
		return r.d.Ctrl.Broadcast(ctx, "release", "")
	}
	return r.d.Ctrl.Broadcast(ctx, "killswitch", mode)
}

// clusterBackend serves previews of local and remote sandboxes on the controller.
type clusterBackend struct{ d *Daemon }

func (b *clusterBackend) Get(id string) (*sandbox.Sandbox, error) {
	if sb, err := b.d.Engine.Get(id); err == nil {
		return sb, nil
	}
	if _, rs, ok := b.d.Ctrl.Locate(id); ok && rs != nil {
		return &sandbox.Sandbox{ID: rs.ID, Spec: sandbox.Spec{Name: rs.Name, Labels: rs.Labels}}, nil
	}
	return nil, sandbox.ErrNotFound("sandbox", id)
}

func (b *clusterBackend) FindPreview(id string, port int) (*sandbox.Preview, error) {
	if p, err := b.d.Engine.FindPreview(id, port); err == nil {
		return p, nil
	}
	node, _, ok := b.d.Ctrl.Locate(id)
	if !ok {
		return nil, sandbox.ErrNotFound("preview", id)
	}
	n, _ := b.d.Ctrl.NodeView(node)
	pvs := n.Previews
	found := false
	for _, pv := range pvs {
		found = found || (pv.SandboxID == id && (port == 0 || pv.Port == port))
	}
	if !found { // created after the last heartbeat: ask the node
		if fresh, err := (&router{d: b.d}).fetchPreviews(node, id); err == nil {
			pvs = fresh
		}
	}
	var best *types.Preview
	for i := range pvs {
		pv := pvs[i]
		if pv.SandboxID == id && (pv.Port == port || (port == 0 && (best == nil || pv.Port < best.Port))) {
			best = &pv
		}
	}
	if best == nil {
		return nil, sandbox.ErrNotFound("preview", id)
	}
	p := &sandbox.Preview{ID: best.ID, SandboxID: id, Port: best.Port, Access: best.Access, CreatedAt: best.CreatedAt}
	p.Hostname, p.URL = b.d.Engine.PreviewHostname(id, best.Port)
	return p, nil
}

func (b *clusterBackend) DialGuest(ctx context.Context, id string, port int, wake bool) (net.Conn, error) {
	if _, err := b.d.Engine.Get(id); err == nil {
		return b.d.Engine.DialGuest(ctx, id, port, wake)
	}
	node, _, ok := b.d.Ctrl.Locate(id)
	if !ok {
		return nil, sandbox.ErrNotFound("sandbox", id)
	}
	return b.d.DP.DialPort(ctx, node, id, port) // the worker wakes it if needed
}
