// Package agentclient is the host-side client for tupac-agent. It dials the per-sandbox
// Unix socket that tupac-vmm bridges to the guest's vsock port.
//
// The guest is untrusted: output collected by Run is size-capped, and stream sizes are
// bounded by gRPC message limits.
package agentclient

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"
	"google.golang.org/grpc/credentials/insecure"

	agentv1 "github.com/swissmarley/tupac/api/gen/agent/v1"
)

// Client wraps a gRPC connection to one guest agent.
type Client struct {
	conn *grpc.ClientConn
	API  agentv1.AgentClient
}

// Dial connects to an agent through a Unix socket path (the tupac-vmm vsock bridge).
func Dial(socketPath string) (*Client, error) { return DialNetwork("unix", socketPath) }

// DialNetwork connects over an arbitrary stream transport. Only "unix" is used in
// production; "tcp" exists for QEMU-based guest boot tests.
func DialNetwork(network, addr string) (*Client, error) {
	conn, err := grpc.NewClient("passthrough:///tupac-agent",
		// Plaintext is acceptable: the transport is a host-local Unix socket bridged to vsock.
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, addr)
		}),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(8<<20), grpc.MaxCallSendMsgSize(8<<20)),
		// gRPC's default reconnect backoff grows to 120s: while a guest boots, WaitReady
		// would then probe the agent only every minute or two and can miss it entirely.
		// The transport is a local socket, so retrying every second costs nothing.
		grpc.WithConnectParams(grpc.ConnectParams{
			Backoff:           backoff.Config{BaseDelay: 100 * time.Millisecond, Multiplier: 1.6, Jitter: 0.2, MaxDelay: time.Second},
			MinConnectTimeout: 2 * time.Second,
		}),
	)
	if err != nil {
		return nil, err
	}
	return &Client{conn: conn, API: agentv1.NewAgentClient(conn)}, nil
}

// Close closes the connection.
func (c *Client) Close() error { return c.conn.Close() }

// WaitReady polls Info until the agent answers or ctx expires.
func (c *Client) WaitReady(ctx context.Context) (*agentv1.InfoResponse, error) {
	var lastErr error
	for {
		callCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		info, err := c.API.Info(callCtx, &agentv1.InfoRequest{})
		cancel()
		if err == nil {
			return info, nil
		}
		lastErr = err
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("agent not ready: %w (last error: %v)", ctx.Err(), lastErr)
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// ExecRequest describes a command to run.
type ExecRequest struct {
	Argv    []string
	Shell   bool
	Env     map[string]string
	Cwd     string
	User    string
	Stdin   io.Reader
	Timeout time.Duration
	TTY     bool
	Rows    uint32
	Cols    uint32
	// Resize delivers terminal size changes ([rows, cols]) for TTY sessions.
	Resize <-chan [2]uint32
	// Signal delivers POSIX signals to forward to the process group.
	Signal <-chan int
}

// ExecResult is the outcome of Run.
type ExecResult struct {
	ExitCode  int
	Signal    int
	TimedOut  bool
	Stdout    []byte
	Stderr    []byte
	Truncated bool
	Duration  time.Duration
}

// ErrStartFailed means the guest could not start the process.
var ErrStartFailed = errors.New("agent: process failed to start")

// Stream runs a command and forwards output to the writers as it arrives.
func (c *Client) Stream(ctx context.Context, req ExecRequest, stdout, stderr io.Writer) (*agentv1.ExitStatus, error) {
	st, err := c.API.Exec(ctx)
	if err != nil {
		return nil, err
	}
	start := &agentv1.ExecStart{
		Argv: req.Argv, Shell: req.Shell, Env: req.Env, Cwd: req.Cwd, User: req.User,
		Tty: req.TTY, Rows: req.Rows, Cols: req.Cols, TimeoutMs: req.Timeout.Milliseconds(),
	}
	// gRPC streams allow one concurrent sender: stdin and resize share a mutex.
	var sendMu sync.Mutex
	send := func(m *agentv1.ExecClientMsg) error {
		sendMu.Lock()
		defer sendMu.Unlock()
		return st.Send(m)
	}
	if err := send(&agentv1.ExecClientMsg{Msg: &agentv1.ExecClientMsg_Start{Start: start}}); err != nil {
		return nil, err
	}
	go func() {
		if req.Stdin == nil {
			_ = send(&agentv1.ExecClientMsg{Msg: &agentv1.ExecClientMsg_StdinEof{StdinEof: true}})
			return
		}
		buf := make([]byte, 32*1024)
		for {
			n, rerr := req.Stdin.Read(buf)
			if n > 0 {
				if err := send(&agentv1.ExecClientMsg{Msg: &agentv1.ExecClientMsg_Stdin{Stdin: append([]byte(nil), buf[:n]...)}}); err != nil {
					return
				}
			}
			if rerr != nil {
				_ = send(&agentv1.ExecClientMsg{Msg: &agentv1.ExecClientMsg_StdinEof{StdinEof: true}})
				return
			}
		}
	}()
	if req.Signal != nil {
		go func() {
			for {
				select {
				case sig, ok := <-req.Signal:
					if !ok {
						return
					}
					if send(&agentv1.ExecClientMsg{Msg: &agentv1.ExecClientMsg_Signal{Signal: int32(sig)}}) != nil {
						return
					}
				case <-ctx.Done():
					return
				}
			}
		}()
	}
	if req.Resize != nil {
		go func() {
			for {
				select {
				case sz, ok := <-req.Resize:
					if !ok {
						return
					}
					if send(&agentv1.ExecClientMsg{Msg: &agentv1.ExecClientMsg_Resize{Resize: &agentv1.Resize{Rows: sz[0], Cols: sz[1]}}}) != nil {
						return
					}
				case <-ctx.Done():
					return
				}
			}
		}()
	}
	for {
		m, err := st.Recv()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil, errors.New("agent: exec stream ended without exit status")
			}
			return nil, err
		}
		switch v := m.Msg.(type) {
		case *agentv1.ExecServerMsg_Stdout:
			if stdout != nil {
				if _, err := stdout.Write(v.Stdout); err != nil {
					return nil, err
				}
			}
		case *agentv1.ExecServerMsg_Stderr:
			if stderr != nil {
				if _, err := stderr.Write(v.Stderr); err != nil {
					return nil, err
				}
			}
		case *agentv1.ExecServerMsg_Exit:
			sendMu.Lock()
			_ = st.CloseSend()
			sendMu.Unlock()
			if v.Exit.Error != "" {
				return v.Exit, fmt.Errorf("%w: %s", ErrStartFailed, v.Exit.Error)
			}
			return v.Exit, nil
		}
	}
}

// capWriter keeps at most max bytes and records truncation.
type capWriter struct {
	buf       bytes.Buffer
	max       int
	truncated bool
}

func (w *capWriter) Write(p []byte) (int, error) {
	if room := w.max - w.buf.Len(); room > 0 {
		if len(p) > room {
			w.buf.Write(p[:room])
			w.truncated = true
		} else {
			w.buf.Write(p)
		}
	} else if len(p) > 0 {
		w.truncated = true
	}
	return len(p), nil
}

// DefaultOutputLimit caps buffered output per stream for Run (RFC 0001 §5.2).
const DefaultOutputLimit = 1 << 20

// Run executes a command and buffers its output (capped at limit bytes per stream).
func (c *Client) Run(ctx context.Context, req ExecRequest, limit int) (*ExecResult, error) {
	if limit <= 0 {
		limit = DefaultOutputLimit
	}
	t0 := time.Now()
	ow, ew := &capWriter{max: limit}, &capWriter{max: limit}
	es, err := c.Stream(ctx, req, ow, ew)
	if err != nil {
		return nil, err
	}
	return &ExecResult{
		ExitCode: int(es.Code), Signal: int(es.Signal), TimedOut: es.TimedOut,
		Stdout: ow.buf.Bytes(), Stderr: ew.buf.Bytes(),
		Truncated: ow.truncated || ew.truncated, Duration: time.Since(t0),
	}, nil
}

// WriteFile uploads r to path in the guest.
func (c *Client) WriteFile(ctx context.Context, path string, mode uint32, mkdirs, overwrite bool, r io.Reader) (int64, error) {
	st, err := c.API.WriteFile(ctx)
	if err != nil {
		return 0, err
	}
	h := &agentv1.WriteFileHeader{Path: path, Mode: mode, Mkdirs: mkdirs, Overwrite: overwrite}
	if err := st.Send(&agentv1.WriteFileMsg{Msg: &agentv1.WriteFileMsg_Header{Header: h}}); err != nil {
		return 0, err
	}
	buf := make([]byte, 256*1024)
	for {
		n, rerr := r.Read(buf)
		if n > 0 {
			if err := st.Send(&agentv1.WriteFileMsg{Msg: &agentv1.WriteFileMsg_Data{Data: buf[:n]}}); err != nil {
				// The real error is reported by CloseAndRecv.
				break
			}
		}
		if errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil {
			return 0, rerr
		}
	}
	resp, err := st.CloseAndRecv()
	if err != nil {
		return 0, err
	}
	return resp.BytesWritten, nil
}

// ReadFile streams a guest file into w.
func (c *Client) ReadFile(ctx context.Context, path string, w io.Writer) (int64, error) {
	st, err := c.API.ReadFile(ctx, &agentv1.ReadFileRequest{Path: path})
	if err != nil {
		return 0, err
	}
	var n int64
	for {
		ch, err := st.Recv()
		if errors.Is(err, io.EOF) {
			return n, nil
		}
		if err != nil {
			return n, err
		}
		m, err := w.Write(ch.Data)
		n += int64(m)
		if err != nil {
			return n, err
		}
	}
}
