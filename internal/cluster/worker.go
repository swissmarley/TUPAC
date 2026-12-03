package cluster

import (
	"context"
	"crypto/ecdsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	clusterv1 "github.com/swissmarley/tupac/api/gen/cluster/v1"
	"github.com/swissmarley/tupac/pkg/types"
)

// Identity is a worker's cluster membership, stored in <state>/cluster.
type Identity struct {
	NodeID        string    `json:"nodeId"`
	Name          string    `json:"name"`
	Endpoints     []string  `json:"endpoints"`
	CAFingerprint string    `json:"caFingerprint"`
	JoinedAt      time.Time `json:"joinedAt"`

	dir  string
	pool *x509.CertPool
	cert atomic.Pointer[tls.Certificate]
}

// IdentityDir returns the cluster identity directory under a state directory.
func IdentityDir(stateDir string) string { return filepath.Join(stateDir, "cluster") }

// LoadIdentity loads a worker identity; os.ErrNotExist means "not joined".
func LoadIdentity(dir string) (*Identity, error) {
	b, err := os.ReadFile(filepath.Join(dir, "node.json"))
	if err != nil {
		return nil, err
	}
	id := &Identity{dir: dir}
	if err := json.Unmarshal(b, id); err != nil {
		return nil, err
	}
	caPEM, err := os.ReadFile(filepath.Join(dir, "ca.crt"))
	if err != nil {
		return nil, err
	}
	id.pool = x509.NewCertPool()
	if !id.pool.AppendCertsFromPEM(caPEM) {
		return nil, errors.New("cluster: bad ca.crt")
	}
	pair, err := tls.LoadX509KeyPair(filepath.Join(dir, "node.crt"), filepath.Join(dir, "node.key"))
	if err != nil {
		return nil, err
	}
	id.cert.Store(&pair)
	return id, nil
}

// Certificate returns the current node certificate.
func (id *Identity) Certificate() (*tls.Certificate, error) { return id.cert.Load(), nil }

// Pool returns the cluster CA pool.
func (id *Identity) Pool() *x509.CertPool { return id.pool }

// ServerTLS is the TLS config of the worker's API listener: only the controller may connect.
func (id *Identity) ServerTLS() *tls.Config {
	return &tls.Config{
		MinVersion:     tls.VersionTLS13,
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return id.cert.Load(), nil },
		ClientAuth:     tls.RequireAndVerifyClientCert,
		ClientCAs:      id.pool,
		VerifyPeerCertificate: func(raw [][]byte, _ [][]*x509.Certificate) error {
			u, err := PeerID(raw, id.pool)
			if err != nil {
				return err
			}
			if u != ControllerURI {
				return fmt.Errorf("only the controller may call this API (peer %s)", u)
			}
			return nil
		},
	}
}

// Leave deletes the identity (the node left or was removed).
func (id *Identity) Leave() error { return os.RemoveAll(id.dir) }

func (id *Identity) save() error {
	b, _ := json.MarshalIndent(id, "", "  ")
	return writeFile(filepath.Join(id.dir, "node.json"), b, 0o600)
}

func keyPEM(k *ecdsa.PrivateKey) []byte {
	b, _ := x509.MarshalECPrivateKey(k)
	return pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: b})
}

// pinnedTLS trusts only a chain whose root has the given fingerprint (used to join).
func pinnedTLS(fp string) *tls.Config {
	return &tls.Config{
		MinVersion:         tls.VersionTLS13,
		InsecureSkipVerify: true, // verified below against the pinned CA fingerprint
		VerifyPeerCertificate: func(raw [][]byte, _ [][]*x509.Certificate) error {
			for _, r := range raw[1:] {
				if Fingerprint(r) == fp {
					ca, err := x509.ParseCertificate(r)
					if err != nil {
						return err
					}
					pool := x509.NewCertPool()
					pool.AddCert(ca)
					u, err := PeerID(raw, pool)
					if err != nil {
						return err
					}
					if u != ControllerURI {
						return fmt.Errorf("peer is %s, not the controller", u)
					}
					return nil
				}
			}
			return errors.New("controller's CA does not match the join token (wrong cluster or interception)")
		},
	}
}

// JoinOptions configure Join.
type JoinOptions struct {
	Token  string
	Name   string
	APIURL string   // where the controller reaches this worker
	IPs    []net.IP // addresses for the node certificate
	// Endpoint overrides the controller endpoints embedded in the token.
	Endpoint string
}

// Join redeems a join token and stores the resulting identity in dir.
func Join(ctx context.Context, dir string, opt JoinOptions) (*Identity, error) {
	if _, err := os.Stat(filepath.Join(dir, "node.json")); err == nil {
		return nil, errors.New("this host already belongs to a cluster (tupac node leave first)")
	}
	tok, err := decodeToken(opt.Token)
	if err != nil {
		return nil, err
	}
	eps := tok.Endpoints
	if opt.Endpoint != "" {
		eps = []string{opt.Endpoint}
	}
	key, csr, err := NewKeyAndCSR(opt.IPs)
	if err != nil {
		return nil, err
	}
	var resp *clusterv1.JoinResponse
	var lastErr error
	for _, ep := range eps {
		conn, err := grpc.NewClient(ep, grpc.WithTransportCredentials(credentials.NewTLS(pinnedTLS(tok.CA))))
		if err != nil {
			lastErr = err
			continue
		}
		cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		resp, err = clusterv1.NewClusterClient(conn).Join(cctx, &clusterv1.JoinRequest{
			TokenId: tok.ID, Secret: tok.Secret, CsrDer: csr, Name: opt.Name, ApiUrl: opt.APIURL})
		cancel()
		conn.Close()
		if err == nil {
			break
		}
		lastErr = fmt.Errorf("%s: %w", ep, err)
	}
	if resp == nil {
		return nil, fmt.Errorf("join failed: %w", lastErr)
	}
	if Fingerprint(mustDER(resp.CaPem)) != tok.CA {
		return nil, errors.New("controller returned a different CA than the token pins")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	if err := writeFile(filepath.Join(dir, "node.key"), keyPEM(key), 0o600); err != nil {
		return nil, err
	}
	if err := writeFile(filepath.Join(dir, "node.crt"), resp.CertPem, 0o644); err != nil {
		return nil, err
	}
	if err := writeFile(filepath.Join(dir, "ca.crt"), resp.CaPem, 0o644); err != nil {
		return nil, err
	}
	id := &Identity{NodeID: resp.NodeId, Name: opt.Name, Endpoints: eps, CAFingerprint: tok.CA, JoinedAt: time.Now().UTC(), dir: dir}
	if err := id.save(); err != nil {
		return nil, err
	}
	return LoadIdentity(dir)
}

func mustDER(p []byte) []byte {
	b, _ := pem.Decode(p)
	if b == nil {
		return nil
	}
	return b.Bytes
}

// Worker keeps a Session with the controller.
type Worker struct {
	ID      *Identity
	Log     *slog.Logger
	Version string
	APIURL  string
	// Report builds a heartbeat from the local engine.
	Report func(ctx context.Context) (*clusterv1.Heartbeat, error)
	// Handle executes a controller command (drain, uncordon, killswitch, release).
	Handle func(ctx context.Context, kind, arg string) error
	// Events returns a stream of local events to forward (nil: no forwarding).
	Events func() (<-chan types.Event, func())
	// OnRemoved is called when the controller removed this node.
	OnRemoved func()

	connected atomic.Bool
	mu        sync.Mutex
	pendKey   *ecdsa.PrivateKey
}

// Connected reports whether a Session is up.
func (w *Worker) Connected() bool { return w.connected.Load() }

// Run maintains the Session until ctx ends, reconnecting with backoff.
func (w *Worker) Run(ctx context.Context) {
	backoff := time.Second
	for ctx.Err() == nil {
		start := time.Now()
		err := w.session(ctx)
		w.connected.Store(false)
		if errors.Is(err, errRemoved) {
			return
		}
		if ctx.Err() != nil {
			return
		}
		if time.Since(start) > time.Minute {
			backoff = time.Second
		}
		w.Log.Warn("cluster session lost; reconnecting", "err", err, "in", backoff)
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff + time.Duration(rand.Int64N(int64(backoff/2+1)))):
		}
		backoff = min(backoff*2, 30*time.Second)
	}
}

var errRemoved = errors.New("removed from the cluster")

func (w *Worker) session(ctx context.Context) error {
	var lastErr error = errors.New("no controller endpoint")
	for _, ep := range w.ID.Endpoints {
		conn, err := grpc.NewClient(ep, grpc.WithTransportCredentials(credentials.NewTLS(ClientTLS(w.ID.Certificate, w.ID.pool, ControllerURI))))
		if err != nil {
			lastErr = err
			continue
		}
		err = w.stream(ctx, conn)
		conn.Close()
		if errors.Is(err, errRemoved) || ctx.Err() != nil {
			return err
		}
		lastErr = fmt.Errorf("%s: %w", ep, err)
	}
	return lastErr
}

func (w *Worker) stream(ctx context.Context, conn *grpc.ClientConn) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	st, err := clusterv1.NewClusterClient(conn).Session(ctx)
	if err != nil {
		return err
	}
	var sendMu sync.Mutex
	send := func(m *clusterv1.WorkerMessage) error {
		sendMu.Lock()
		defer sendMu.Unlock()
		return st.Send(m)
	}
	if err := send(&clusterv1.WorkerMessage{Msg: &clusterv1.WorkerMessage_Hello{Hello: &clusterv1.Hello{Name: w.ID.Name, Version: w.Version, ApiUrl: w.APIURL}}}); err != nil {
		return err
	}
	first, err := st.Recv()
	if err != nil {
		return err
	}
	interval := 5 * time.Second
	if wl := first.GetWelcome(); wl != nil && wl.HeartbeatMs > 0 {
		interval = time.Duration(wl.HeartbeatMs) * time.Millisecond
	}
	w.connected.Store(true)
	w.Log.Info("cluster session established", "node", w.ID.NodeID)

	errc := make(chan error, 3)
	go func() { // heartbeats (+ certificate renewal requests)
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			hb, err := w.Report(ctx)
			if err == nil {
				if err := send(&clusterv1.WorkerMessage{Msg: &clusterv1.WorkerMessage_Heartbeat{Heartbeat: hb}}); err != nil {
					errc <- err
					return
				}
			} else {
				w.Log.Warn("heartbeat report", "err", err)
			}
			if c := w.ID.cert.Load(); c != nil && c.Leaf != nil && time.Until(c.Leaf.NotAfter) < RenewBefore {
				if m, err := w.renewRequest(); err == nil {
					_ = send(m)
				}
			}
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	}()
	if w.Events != nil {
		go func() { // event forwarding, batched
			ch, stop := w.Events()
			defer stop()
			var batch []types.Event
			flush := time.NewTicker(500 * time.Millisecond)
			defer flush.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case e, ok := <-ch:
					if !ok {
						ch, stop = w.Events() // dropped as a slow consumer: resubscribe
						continue
					}
					batch = append(batch, e)
					if len(batch) < 100 {
						continue
					}
				case <-flush.C:
				}
				if len(batch) > 0 {
					b, _ := json.Marshal(batch)
					if err := send(&clusterv1.WorkerMessage{Msg: &clusterv1.WorkerMessage_Events{Events: &clusterv1.EventBatch{EventsJson: b}}}); err != nil {
						errc <- err
						return
					}
					batch = nil
				}
			}
		}()
	}
	go func() {
		for {
			m, err := st.Recv()
			if err != nil {
				errc <- err
				return
			}
			switch x := m.Msg.(type) {
			case *clusterv1.ControllerMessage_Command:
				cmd := x.Command
				if cmd.Kind == "remove" {
					w.Log.Warn("this node was removed from the cluster")
					if w.OnRemoved != nil {
						w.OnRemoved()
					}
					errc <- errRemoved
					return
				}
				go func() {
					res := &clusterv1.CommandResult{Id: cmd.Id}
					if err := w.Handle(ctx, cmd.Kind, cmd.Arg); err != nil {
						res.Error = err.Error()
					}
					_ = send(&clusterv1.WorkerMessage{Msg: &clusterv1.WorkerMessage_Result{Result: res}})
				}()
			case *clusterv1.ControllerMessage_Renewed:
				if err := w.applyRenewal(x.Renewed.CertPem); err != nil {
					w.Log.Error("certificate renewal", "err", err)
				} else {
					w.Log.Info("node certificate renewed")
				}
			}
		}
	}()
	return <-errc
}

func (w *Worker) renewRequest() (*clusterv1.WorkerMessage, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	var ips []net.IP
	if c := w.ID.cert.Load(); c != nil && c.Leaf != nil {
		ips = c.Leaf.IPAddresses
	}
	key, csr, err := NewKeyAndCSR(ips)
	if err != nil {
		return nil, err
	}
	w.pendKey = key
	return &clusterv1.WorkerMessage{Msg: &clusterv1.WorkerMessage_Renew{Renew: &clusterv1.Renew{CsrDer: csr}}}, nil
}

func (w *Worker) applyRenewal(certPEM []byte) error {
	w.mu.Lock()
	key := w.pendKey
	w.pendKey = nil
	w.mu.Unlock()
	if key == nil {
		return errors.New("unexpected renewal")
	}
	pair, err := tls.X509KeyPair(certPEM, keyPEM(key))
	if err != nil {
		return err
	}
	if err := writeFile(filepath.Join(w.ID.dir, "node.key"), keyPEM(key), 0o600); err != nil {
		return err
	}
	if err := writeFile(filepath.Join(w.ID.dir, "node.crt"), certPEM, 0o644); err != nil {
		return err
	}
	w.ID.cert.Store(&pair)
	return nil
}
