// Package client is the Go SDK for the TUPAC API.
//
//	c, _ := client.New("unix:///var/tupac/run/tupacd.sock", "")           // local admin
//	c, _ := client.New("http://127.0.0.1:7443", os.Getenv("TUPAC_TOKEN"))
//	sb, _ := c.CreateSandbox(ctx, types.CreateSandboxRequest{Image: "ubuntu:24.04"}, client.Wait("running"))
//	res, _ := c.Exec(ctx, sb.ID, types.ExecRequest{Command: "uname -a"})
package client

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/swissmarley/tupac/pkg/types"
)

// Client talks to one TUPAC endpoint.
type Client struct {
	base   *url.URL // http(s)://host[:port] (unix sockets use http://unix)
	token  string
	HTTP   *http.Client
	dialer func(ctx context.Context) (net.Conn, error)
	// UserAgent is sent with every request.
	UserAgent string
}

// New creates a client for endpoint "unix:///path/tupacd.sock", "http://host:port" or
// "https://host:port". token may be empty for local Unix-socket admin access.
func New(endpoint, token string) (*Client, error) {
	c := &Client{token: token, UserAgent: "tupac-go-client"}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	switch {
	case strings.HasPrefix(endpoint, "unix://"):
		path := strings.TrimPrefix(endpoint, "unix://")
		c.dialer = func(ctx context.Context) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", path)
		}
		tr.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) { return c.dialer(ctx) }
		c.base, _ = url.Parse("http://unix")
	case strings.HasPrefix(endpoint, "http://"), strings.HasPrefix(endpoint, "https://"):
		u, err := url.Parse(strings.TrimRight(endpoint, "/"))
		if err != nil {
			return nil, err
		}
		c.base = u
	default:
		return nil, fmt.Errorf("client: endpoint %q must start with unix://, http:// or https://", endpoint)
	}
	c.HTTP = &http.Client{Transport: tr}
	return c, nil
}

// Error is an API error (RFC 9457 problem).
type Error struct {
	Status     int
	Type       string
	Title      string
	Detail     string
	RetryAfter time.Duration
	Slots      *types.Slots
	RequestID  string
}

func (e *Error) Error() string {
	msg := fmt.Sprintf("%s (HTTP %d", e.Title, e.Status)
	if t := strings.TrimPrefix(e.Type, "https://tupac.dev/problems/"); t != "" {
		msg += ", " + t
	}
	msg += ")"
	if e.Detail != "" {
		msg += ": " + e.Detail
	}
	return msg
}

// IsType reports whether err is an API error of the given problem type suffix
// (e.g. "capacity/macos-slots-exhausted").
func IsType(err error, typ string) bool {
	var e *Error
	return errors.As(err, &e) && strings.HasSuffix(e.Type, typ)
}

// StatusOf returns the HTTP status of an API error (0 for other errors).
func StatusOf(err error) int {
	var e *Error
	if errors.As(err, &e) {
		return e.Status
	}
	return 0
}

func decodeError(resp *http.Response) error {
	e := &Error{Status: resp.StatusCode, Title: resp.Status, RequestID: resp.Header.Get("X-Request-Id")}
	if ra, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil {
		e.RetryAfter = time.Duration(ra) * time.Second
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var p struct {
		Type   string       `json:"type"`
		Title  string       `json:"title"`
		Detail string       `json:"detail"`
		Slots  *types.Slots `json:"slots"`
	}
	if json.Unmarshal(body, &p) == nil && p.Title != "" {
		e.Type, e.Title, e.Detail, e.Slots = p.Type, p.Title, p.Detail, p.Slots
	} else if len(body) > 0 {
		e.Detail = strings.TrimSpace(string(body))
	}
	return e
}

// Option tweaks a request.
type Option func(*reqOpts)

type reqOpts struct {
	query   url.Values
	headers http.Header
}

// Wait blocks server-side until the sandbox reaches state (e.g. "running").
func Wait(state string) Option {
	return func(o *reqOpts) { o.query.Set("wait", state) }
}

// WaitTimeout bounds Wait.
func WaitTimeout(d time.Duration) Option {
	return func(o *reqOpts) { o.query.Set("timeout", d.String()) }
}

// IdempotencyKey makes a POST safely retryable.
func IdempotencyKey(k string) Option {
	return func(o *reqOpts) { o.headers.Set("Idempotency-Key", k) }
}

// Query adds a query parameter.
func Query(k, v string) Option {
	return func(o *reqOpts) { o.query.Add(k, v) }
}

func (c *Client) newRequest(ctx context.Context, method, path string, body io.Reader, opts []Option) (*http.Request, error) {
	o := reqOpts{query: url.Values{}, headers: http.Header{}}
	for _, f := range opts {
		f(&o)
	}
	u := *c.base
	if p, q, ok := strings.Cut(path, "?"); ok {
		u.Path, u.RawQuery = p, q
	} else {
		u.Path = path
	}
	if len(o.query) > 0 {
		q := u.Query()
		for k, vs := range o.query {
			for _, v := range vs {
				q.Add(k, v)
			}
		}
		u.RawQuery = q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return nil, err
	}
	for k, vs := range o.headers {
		req.Header[k] = vs
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	req.Header.Set("User-Agent", c.UserAgent)
	return req, nil
}

// do sends a JSON request and decodes a JSON response into out (if non-nil).
func (c *Client) do(ctx context.Context, method, path string, in, out any, opts ...Option) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := c.newRequest(ctx, method, path, body, opts)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return decodeError(resp)
	}
	if out != nil && resp.StatusCode != http.StatusNoContent {
		return json.NewDecoder(resp.Body).Decode(out)
	}
	return nil
}

// raw sends a request and returns the response for streaming (caller closes Body).
func (c *Client) raw(ctx context.Context, method, path string, body io.Reader, contentType, accept string, opts ...Option) (*http.Response, error) {
	req, err := c.newRequest(ctx, method, path, body, opts)
	if err != nil {
		return nil, err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		defer resp.Body.Close()
		return nil, decodeError(resp)
	}
	return resp, nil
}

func esc(s string) string { return url.PathEscape(s) }

// --- system ---

// Health checks liveness.
func (c *Client) Health(ctx context.Context) error { return c.do(ctx, "GET", "/v1/health", nil, nil) }

// Info returns server information and the caller's identity.
func (c *Client) Info(ctx context.Context) (types.Info, error) {
	var out types.Info
	return out, c.do(ctx, "GET", "/v1/info", nil, &out)
}

// Capacity returns host capacity and macOS slot usage.
func (c *Client) Capacity(ctx context.Context) (types.Capacity, error) {
	var out types.Capacity
	return out, c.do(ctx, "GET", "/v1/capacity", nil, &out)
}

// KillSwitch returns the kill switch status.
func (c *Client) KillSwitch(ctx context.Context) (types.KillSwitch, error) {
	var out types.KillSwitch
	return out, c.do(ctx, "GET", "/v1/admin/kill-switch", nil, &out)
}

// EngageKillSwitch engages the kill switch (freeze | stop | kill).
func (c *Client) EngageKillSwitch(ctx context.Context, mode string) (types.KillSwitch, error) {
	var out types.KillSwitch
	return out, c.do(ctx, "POST", "/v1/admin/kill-switch", types.KillSwitchRequest{Mode: mode}, &out)
}

// ReleaseKillSwitch re-arms the kill switch.
func (c *Client) ReleaseKillSwitch(ctx context.Context) error {
	return c.do(ctx, "DELETE", "/v1/admin/kill-switch", nil, nil)
}

// Events streams events until ctx is cancelled. since > 0 resumes after that sequence.
func (c *Client) Events(ctx context.Context, since int64, typePrefix string, fn func(types.Event) error) error {
	opts := []Option{}
	if since > 0 {
		opts = append(opts, Query("since", strconv.FormatInt(since, 10)))
	}
	if typePrefix != "" {
		opts = append(opts, Query("type", typePrefix))
	}
	resp, err := c.raw(ctx, "GET", "/v1/events", nil, "", "text/event-stream", opts...)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64*1024), 4<<20)
	var data strings.Builder
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "data: "):
			data.WriteString(strings.TrimPrefix(line, "data: "))
		case line == "":
			if data.Len() > 0 {
				var e types.Event
				if err := json.Unmarshal([]byte(data.String()), &e); err == nil && e.Seq > 0 {
					if err := fn(e); err != nil {
						return err
					}
				}
				data.Reset()
			}
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return sc.Err()
}

// --- keys ---

// CreateKey mints an API key (Token is only returned here).
func (c *Client) CreateKey(ctx context.Context, req types.CreateKeyRequest) (types.APIKey, error) {
	var out types.APIKey
	return out, c.do(ctx, "POST", "/v1/keys", req, &out)
}

// ListKeys lists API keys.
func (c *Client) ListKeys(ctx context.Context) ([]types.APIKey, error) {
	var out []types.APIKey
	return out, c.do(ctx, "GET", "/v1/keys", nil, &out)
}

// RevokeKey revokes a key.
func (c *Client) RevokeKey(ctx context.Context, id string) error {
	return c.do(ctx, "DELETE", "/v1/keys/"+esc(id), nil, nil)
}

// --- images ---

// ListImages lists local images.
func (c *Client) ListImages(ctx context.Context) ([]types.Image, error) {
	var out []types.Image
	return out, c.do(ctx, "GET", "/v1/images", nil, &out)
}

// GetImage returns an image by ref or digest prefix.
func (c *Client) GetImage(ctx context.Context, ref string) (types.Image, error) {
	var out types.Image
	return out, c.do(ctx, "GET", "/v1/images/"+esc(ref), nil, &out)
}

// PullImage pulls an image and waits for the operation to finish.
func (c *Client) PullImage(ctx context.Context, ref string) (types.Operation, error) {
	var out types.Operation
	if err := c.do(ctx, "POST", "/v1/images", types.PullImageRequest{Ref: ref}, &out, Query("wait", "true")); err != nil {
		return out, err
	}
	// The server waits at most 30 minutes; large (macOS) images can take longer.
	return c.WaitOperation(ctx, out, nil)
}

// StartPullImage starts pulling an image and returns the running operation at once
// (a pull of the same reference already in progress is joined, not restarted).
func (c *Client) StartPullImage(ctx context.Context, ref string) (types.Operation, error) {
	var out types.Operation
	return out, c.do(ctx, "POST", "/v1/images", types.PullImageRequest{Ref: ref}, &out)
}

// Operation returns the current state of an asynchronous operation.
func (c *Client) Operation(ctx context.Context, id string) (types.Operation, error) {
	var out types.Operation
	return out, c.do(ctx, "GET", "/v1/operations/"+esc(id), nil, &out)
}

// WaitOperation polls op until it is no longer running, calling onUpdate (if set) with
// each observed state. A failed operation is returned as an error.
func (c *Client) WaitOperation(ctx context.Context, op types.Operation, onUpdate func(types.Operation)) (types.Operation, error) {
	for op.Status == "running" {
		if onUpdate != nil {
			onUpdate(op)
		}
		select {
		case <-ctx.Done():
			return op, ctx.Err()
		case <-time.After(time.Second):
		}
		next, err := c.Operation(ctx, op.ID)
		if err != nil {
			return op, err
		}
		op = next
	}
	if onUpdate != nil {
		onUpdate(op)
	}
	if op.Status == "failed" {
		return op, &Error{Status: 422, Type: "operation/failed", Title: op.Kind + " failed", Detail: op.Error}
	}
	return op, nil
}

// SealImage installs tupac-agent into a macOS image and waits.
func (c *Client) SealImage(ctx context.Context, ref string, req types.SealImageRequest) (types.Operation, error) {
	var out types.Operation
	if err := c.do(ctx, "POST", "/v1/images/"+esc(ref)+"/seal", req, &out, Query("wait", "true")); err != nil {
		return out, err
	}
	return c.WaitOperation(ctx, out, nil)
}

// PruneImages removes every image that no sandbox, snapshot or warm pool uses and that can
// be pulled again.
func (c *Client) PruneImages(ctx context.Context) (types.PruneImagesResponse, error) {
	var out types.PruneImagesResponse
	return out, c.do(ctx, "POST", "/v1/images/prune", nil, &out)
}

// DeleteImage removes an image.
func (c *Client) DeleteImage(ctx context.Context, ref string) error {
	return c.do(ctx, "DELETE", "/v1/images/"+esc(ref), nil, nil)
}

// --- sandboxes ---

// CreateSandbox creates a sandbox (pass Wait("running") to block until it boots).
func (c *Client) CreateSandbox(ctx context.Context, req types.CreateSandboxRequest, opts ...Option) (types.Sandbox, error) {
	var out types.Sandbox
	return out, c.do(ctx, "POST", "/v1/sandboxes", req, &out, opts...)
}

// ListSandboxes lists sandboxes (all pages). Filters: Query("state","running"), Query("label","k=v").
func (c *Client) ListSandboxes(ctx context.Context, opts ...Option) ([]types.Sandbox, error) {
	var all []types.Sandbox
	cursor := ""
	for {
		o := append([]Option{}, opts...)
		if cursor != "" {
			o = append(o, Query("cursor", cursor))
		}
		var page types.SandboxList
		if err := c.do(ctx, "GET", "/v1/sandboxes", nil, &page, o...); err != nil {
			return nil, err
		}
		all = append(all, page.Items...)
		if page.NextCursor == "" {
			return all, nil
		}
		cursor = page.NextCursor
	}
}

// GetSandbox returns a sandbox by ID, name or ID prefix.
func (c *Client) GetSandbox(ctx context.Context, id string, opts ...Option) (types.Sandbox, error) {
	var out types.Sandbox
	return out, c.do(ctx, "GET", "/v1/sandboxes/"+esc(id), nil, &out, opts...)
}

// PatchSandbox updates labels/lifecycle.
func (c *Client) PatchSandbox(ctx context.Context, id string, req types.PatchSandboxRequest) (types.Sandbox, error) {
	var out types.Sandbox
	return out, c.do(ctx, "PATCH", "/v1/sandboxes/"+esc(id), req, &out)
}

// DeleteSandbox destroys a sandbox.
func (c *Client) DeleteSandbox(ctx context.Context, id string, opts ...Option) (types.Sandbox, error) {
	var out types.Sandbox
	return out, c.do(ctx, "DELETE", "/v1/sandboxes/"+esc(id), nil, &out, opts...)
}

// Action runs start | stop | sleep | wake.
func (c *Client) Action(ctx context.Context, id, action string, opts ...Option) (types.Sandbox, error) {
	var out types.Sandbox
	return out, c.do(ctx, "POST", "/v1/sandboxes/"+esc(id)+"/"+action, nil, &out, opts...)
}

// Stats returns guest statistics.
func (c *Client) Stats(ctx context.Context, id string) (types.Stats, error) {
	var out types.Stats
	return out, c.do(ctx, "GET", "/v1/sandboxes/"+esc(id)+"/stats", nil, &out)
}

// Logs streams the console (or "vmm") log into w.
func (c *Client) Logs(ctx context.Context, id, source string, follow bool, w io.Writer) error {
	opts := []Option{}
	if source != "" {
		opts = append(opts, Query("source", source))
	}
	if follow {
		opts = append(opts, Query("follow", "true"))
	}
	resp, err := c.raw(ctx, "GET", "/v1/sandboxes/"+esc(id)+"/logs", nil, "", "", opts...)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, err = io.Copy(w, resp.Body)
	if ctx.Err() != nil {
		return nil
	}
	return err
}

// --- exec ---

// Exec runs a command and returns its buffered result.
func (c *Client) Exec(ctx context.Context, id string, req types.ExecRequest) (types.ExecResult, error) {
	var out types.ExecResult
	if err := c.do(ctx, "POST", "/v1/sandboxes/"+esc(id)+"/exec", req, &out); err != nil {
		return out, err
	}
	if out.Encoding == "base64" {
		so, _ := base64.StdEncoding.DecodeString(out.Stdout)
		se, _ := base64.StdEncoding.DecodeString(out.Stderr)
		out.Stdout, out.Stderr, out.Encoding = string(so), string(se), ""
	}
	return out, nil
}

// ExecStream runs a command and streams output to stdout/stderr (NDJSON transport).
func (c *Client) ExecStream(ctx context.Context, id string, req types.ExecRequest, stdout, stderr io.Writer) (types.ExecFrame, error) {
	b, _ := json.Marshal(req)
	resp, err := c.raw(ctx, "POST", "/v1/sandboxes/"+esc(id)+"/exec", bytes.NewReader(b), "application/json", "application/x-ndjson")
	if err != nil {
		return types.ExecFrame{}, err
	}
	defer resp.Body.Close()
	dec := json.NewDecoder(resp.Body)
	for {
		var f types.ExecFrame
		if err := dec.Decode(&f); err != nil {
			if errors.Is(err, io.EOF) {
				return types.ExecFrame{}, errors.New("client: exec stream ended without exit frame")
			}
			return types.ExecFrame{}, err
		}
		switch f.Type {
		case "stdout", "stderr":
			data, err := base64.StdEncoding.DecodeString(f.Data)
			if err != nil {
				return f, err
			}
			w := stdout
			if f.Type == "stderr" {
				w = stderr
			}
			if w != nil {
				if _, err := w.Write(data); err != nil {
					return f, err
				}
			}
		case "exit":
			return f, nil
		case "error":
			return f, errors.New("client: exec failed: " + f.Message)
		}
	}
}

// --- processes ---

// StartProcess starts a background process.
func (c *Client) StartProcess(ctx context.Context, id string, req types.StartProcessRequest) (types.Process, error) {
	var out types.Process
	return out, c.do(ctx, "POST", "/v1/sandboxes/"+esc(id)+"/processes", req, &out)
}

// ListProcesses lists background processes.
func (c *Client) ListProcesses(ctx context.Context, id string) ([]types.Process, error) {
	var out []types.Process
	return out, c.do(ctx, "GET", "/v1/sandboxes/"+esc(id)+"/processes", nil, &out)
}

// GetProcess returns a process status.
func (c *Client) GetProcess(ctx context.Context, id, pid string) (types.Process, error) {
	var out types.Process
	return out, c.do(ctx, "GET", "/v1/sandboxes/"+esc(id)+"/processes/"+esc(pid), nil, &out)
}

// KillProcess signals a process group (0 = SIGTERM).
func (c *Client) KillProcess(ctx context.Context, id, pid string, signal int) error {
	opts := []Option{}
	if signal > 0 {
		opts = append(opts, Query("signal", strconv.Itoa(signal)))
	}
	return c.do(ctx, "DELETE", "/v1/sandboxes/"+esc(id)+"/processes/"+esc(pid), nil, nil, opts...)
}

// ProcessLogs copies a process's output into w (follow streams until it exits).
func (c *Client) ProcessLogs(ctx context.Context, id, pid string, follow bool, w io.Writer) error {
	opts := []Option{}
	if follow {
		opts = append(opts, Query("follow", "true"))
	}
	resp, err := c.raw(ctx, "GET", "/v1/sandboxes/"+esc(id)+"/processes/"+esc(pid)+"/logs", nil, "", "", opts...)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, err = io.Copy(w, resp.Body)
	return err
}

// --- files ---

func filesPath(id, guest string, extra url.Values) string {
	q := url.Values{"path": {guest}}
	for k, v := range extra {
		q[k] = v
	}
	return "/v1/sandboxes/" + esc(id) + "/files?" + q.Encode()
}

// Upload writes r to a guest file (mode 0 = 0644).
func (c *Client) Upload(ctx context.Context, id, guest string, r io.Reader, mode uint32) (types.FileInfo, error) {
	extra := url.Values{}
	if mode != 0 {
		extra.Set("mode", fmt.Sprintf("%o", mode))
	}
	resp, err := c.raw(ctx, "POST", filesPath(id, guest, extra), r, "application/octet-stream", "application/json")
	if err != nil {
		return types.FileInfo{}, err
	}
	defer resp.Body.Close()
	var out types.FileInfo
	return out, json.NewDecoder(resp.Body).Decode(&out)
}

// UploadTar extracts a tar stream into a guest directory.
func (c *Client) UploadTar(ctx context.Context, id, guestDir string, tarStream io.Reader) error {
	resp, err := c.raw(ctx, "POST", filesPath(id, guestDir, nil), tarStream, "application/x-tar", "application/json")
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

// Download copies a guest file into w.
func (c *Client) Download(ctx context.Context, id, guest string, w io.Writer) (int64, error) {
	resp, err := c.raw(ctx, "GET", filesPath(id, guest, nil), nil, "", "application/octet-stream")
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") {
		return 0, fmt.Errorf("client: %s is a directory", guest)
	}
	return io.Copy(w, resp.Body)
}

// DownloadTar streams a guest directory as a tar archive into w.
func (c *Client) DownloadTar(ctx context.Context, id, guestDir string, w io.Writer) (int64, error) {
	resp, err := c.raw(ctx, "GET", filesPath(id, guestDir, nil), nil, "", "application/x-tar")
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	return io.Copy(w, resp.Body)
}

// List lists a guest directory.
func (c *Client) List(ctx context.Context, id, guestDir string) (types.DirListing, error) {
	var out types.DirListing
	return out, c.do(ctx, "GET", filesPath(id, guestDir, nil), nil, &out)
}

// Stat returns guest file metadata.
func (c *Client) Stat(ctx context.Context, id, guest string) (types.FileInfo, error) {
	var out types.FileInfo
	return out, c.do(ctx, "GET", filesPath(id, guest, url.Values{"stat": {"true"}}), nil, &out)
}

// Remove deletes a guest path.
func (c *Client) Remove(ctx context.Context, id, guest string, recursive bool) error {
	extra := url.Values{}
	if recursive {
		extra.Set("recursive", "true")
	}
	return c.do(ctx, "DELETE", filesPath(id, guest, extra), nil, nil)
}

// Mkdir creates a guest directory.
func (c *Client) Mkdir(ctx context.Context, id string, req types.MkdirRequest) error {
	return c.do(ctx, "POST", "/v1/sandboxes/"+esc(id)+"/files/mkdir", req, nil)
}

// Move renames a guest path.
func (c *Client) Move(ctx context.Context, id string, req types.MoveRequest) error {
	return c.do(ctx, "POST", "/v1/sandboxes/"+esc(id)+"/files/move", req, nil)
}

// --- snapshots ---

// Snapshot creates a snapshot.
func (c *Client) Snapshot(ctx context.Context, id string, req types.SnapshotRequest) (types.Snapshot, error) {
	var out types.Snapshot
	return out, c.do(ctx, "POST", "/v1/sandboxes/"+esc(id)+"/snapshot", req, &out)
}

// Restore restores a snapshot in place.
func (c *Client) Restore(ctx context.Context, id string, req types.RestoreRequest) (types.Sandbox, error) {
	var out types.Sandbox
	return out, c.do(ctx, "POST", "/v1/sandboxes/"+esc(id)+"/restore", req, &out)
}

// ListSnapshots lists snapshots (sandboxID "" = all).
func (c *Client) ListSnapshots(ctx context.Context, sandboxID string) ([]types.Snapshot, error) {
	var out []types.Snapshot
	opts := []Option{}
	if sandboxID != "" {
		opts = append(opts, Query("sandbox", sandboxID))
	}
	return out, c.do(ctx, "GET", "/v1/snapshots", nil, &out, opts...)
}

// DeleteSnapshot deletes a snapshot.
func (c *Client) DeleteSnapshot(ctx context.Context, id string) error {
	return c.do(ctx, "DELETE", "/v1/snapshots/"+esc(id), nil, nil)
}
