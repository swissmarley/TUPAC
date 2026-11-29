package vmm

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"sync/atomic"
	"time"
)

// VM states reported by tupac-vmm (mirrors VZVirtualMachine.State).
const (
	StateStarting = "starting"
	StateRunning  = "running"
	StatePaused   = "paused"
	StateStopping = "stopping"
	StateStopped  = "stopped"
	StateSaving   = "saving"
	StateError    = "error"
)

// Status is the result of the "status" method.
type Status struct {
	State     string `json:"state"`
	PID       int    `json:"pid"`
	SandboxID string `json:"sandboxId"`
	UptimeSec int64  `json:"uptimeSec"`
	CanSave   bool   `json:"canSave"`
	Message   string `json:"message,omitempty"`
}

// StopParams are the parameters of "stop".
type StopParams struct {
	Graceful   bool `json:"graceful"`
	TimeoutSec int  `json:"timeoutSec"`
}

// SaveParams are the parameters of "save".
type SaveParams struct {
	Path      string `json:"path"`
	ExitAfter bool   `json:"exitAfter"`
}

// RPCError is a JSON-RPC 2.0 error object.
type RPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *RPCError) Error() string { return fmt.Sprintf("vmm rpc error %d: %s", e.Code, e.Message) }

type request struct {
	JSONRPC string `json:"jsonrpc"`
	ID      int64  `json:"id"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      int64           `json:"id"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

// Client speaks newline-delimited JSON-RPC 2.0 to a tupac-vmm control socket.
// Each call uses its own connection, which keeps the Swift server trivial and makes the
// client safe for concurrent use.
type Client struct {
	Socket  string
	Timeout time.Duration
	nextID  atomic.Int64
}

// NewClient returns a client for socket.
func NewClient(socket string) *Client { return &Client{Socket: socket, Timeout: 30 * time.Second} }

// Call invokes method with params and decodes the result into out (may be nil).
func (c *Client) Call(ctx context.Context, method string, params, out any) error {
	timeout := c.Timeout
	if timeout == 0 {
		timeout = 30 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", c.Socket)
	if err != nil {
		return fmt.Errorf("vmm: dial %s: %w", c.Socket, err)
	}
	defer conn.Close()
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	req := request{JSONRPC: "2.0", ID: c.nextID.Add(1), Method: method, Params: params}
	b, err := json.Marshal(req)
	if err != nil {
		return err
	}
	if _, err := conn.Write(append(b, '\n')); err != nil {
		return fmt.Errorf("vmm: write: %w", err)
	}
	r := bufio.NewReaderSize(conn, 64*1024)
	line, err := r.ReadBytes('\n')
	if len(line) == 0 && err != nil {
		return fmt.Errorf("vmm: read %s response: %w", method, err)
	}
	var resp response
	if err := json.Unmarshal(line, &resp); err != nil {
		return fmt.Errorf("vmm: decode %s response: %w", method, err)
	}
	if resp.ID != req.ID {
		return fmt.Errorf("vmm: response id %d != request id %d", resp.ID, req.ID)
	}
	if resp.Error != nil {
		return resp.Error
	}
	if out != nil && len(resp.Result) > 0 {
		return json.Unmarshal(resp.Result, out)
	}
	return nil
}

// Status returns the VM status.
func (c *Client) Status(ctx context.Context) (Status, error) {
	var s Status
	err := c.Call(ctx, "status", nil, &s)
	return s, err
}

// Stop stops the VM (gracefully via a guest stop request, then forcefully after timeout).
func (c *Client) Stop(ctx context.Context, p StopParams) error { return c.Call(ctx, "stop", p, nil) }

// Kill force-stops the VM immediately.
func (c *Client) Kill(ctx context.Context) error { return c.Call(ctx, "kill", nil, nil) }

// Pause pauses vCPUs.
func (c *Client) Pause(ctx context.Context) error { return c.Call(ctx, "pause", nil, nil) }

// Resume resumes a paused VM.
func (c *Client) Resume(ctx context.Context) error { return c.Call(ctx, "resume", nil, nil) }

// Save pauses the VM and saves its machine state to p.Path (macOS 14+ hosts).
func (c *Client) Save(ctx context.Context, p SaveParams) error { return c.Call(ctx, "save", p, nil) }

// WaitState polls status until the VM reports one of states or ctx expires.
func (c *Client) WaitState(ctx context.Context, states ...string) (Status, error) {
	want := map[string]bool{}
	for _, s := range states {
		want[s] = true
	}
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	var last Status
	var lastErr error
	for {
		st, err := c.Status(ctx)
		if err == nil {
			last = st
			if want[st.State] {
				return st, nil
			}
			if st.State == StateError {
				return st, fmt.Errorf("vmm: VM entered error state: %s", st.Message)
			}
		} else {
			lastErr = err
		}
		select {
		case <-ctx.Done():
			if lastErr != nil && last.State == "" {
				return last, fmt.Errorf("vmm: waiting for %v: %w (last error: %v)", states, ctx.Err(), lastErr)
			}
			return last, fmt.Errorf("vmm: waiting for %v (last state %q): %w", states, last.State, ctx.Err())
		case <-tick.C:
		}
	}
}
