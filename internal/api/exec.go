package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/swissmarley/tupac/internal/agentclient"
	"github.com/swissmarley/tupac/internal/auth"
	"github.com/swissmarley/tupac/internal/sandbox"
	"github.com/swissmarley/tupac/pkg/types"
)

// agentErr maps guest agent gRPC errors to problems. The guest is untrusted, so its
// messages are passed through only as detail text.
func agentErr(err error) error {
	st, ok := status.FromError(err)
	if !ok {
		return err
	}
	p := &sandbox.Problem{Type: "guest/error", Title: "Guest agent error", Status: 502, Detail: st.Message()}
	switch st.Code() {
	case codes.NotFound:
		p.Type, p.Title, p.Status = sandbox.ProblemNotFound, "Not found in sandbox", 404
	case codes.AlreadyExists:
		p.Type, p.Title, p.Status = "guest/already-exists", "Already exists in sandbox", 409
	case codes.PermissionDenied:
		p.Type, p.Title, p.Status = "guest/permission-denied", "Permission denied in sandbox", 403
	case codes.InvalidArgument:
		p.Type, p.Title, p.Status = "validation/invalid-request", "Invalid request", 400
	case codes.Unavailable:
		p.Type, p.Title, p.Status = "guest/unavailable", "Guest agent unavailable", 503
	}
	return p
}

func (s *Server) agentFor(r *http.Request, p *auth.Principal) (*sandbox.Sandbox, *agentclient.Client, error) {
	sb, err := s.sandboxFor(r, p)
	if err != nil {
		return nil, nil, err
	}
	_, ac, err := s.Engine.Agent(sb.ID)
	if err != nil {
		return nil, nil, err
	}
	_, _ = s.Engine.Mutate(sb.ID, func(x *sandbox.Sandbox) error { x.LastActivity = time.Now().UTC(); return nil })
	return sb, ac, nil
}

func execRequest(req types.ExecRequest) (agentclient.ExecRequest, error) {
	out := agentclient.ExecRequest{Env: req.Env, Cwd: req.Cwd, User: req.User, Timeout: req.Timeout.D(), TTY: req.TTY}
	switch {
	case len(req.Cmd) > 0 && req.Command != "":
		return out, badRequest("set either cmd or command, not both")
	case len(req.Cmd) > 0:
		out.Argv = req.Cmd
	case req.Command != "":
		out.Argv, out.Shell = []string{req.Command}, true
	default:
		return out, badRequest("cmd or command is required")
	}
	switch {
	case req.StdinBase64 != "":
		b, err := base64.StdEncoding.DecodeString(req.StdinBase64)
		if err != nil {
			return out, badRequest("stdinBase64: " + err.Error())
		}
		out.Stdin = bytes.NewReader(b)
	case req.Stdin != "":
		out.Stdin = strings.NewReader(req.Stdin)
	}
	return out, nil
}

// exec runs a command: JSON result by default, or an NDJSON stream with
// Accept: application/x-ndjson.
func (s *Server) exec(w http.ResponseWriter, r *http.Request, p *auth.Principal) error {
	var req types.ExecRequest
	if err := decodeJSON(r, &req); err != nil {
		return err
	}
	areq, err := execRequest(req)
	if err != nil {
		return err
	}
	sb, ac, err := s.agentFor(r, p)
	if err != nil {
		return err
	}
	defer ac.Close()
	s.Bus.Publish("exec.started", sb.ID, p.ID(), map[string]any{"argv0": firstArg(areq.Argv)})

	if strings.Contains(r.Header.Get("Accept"), "application/x-ndjson") {
		return s.execStream(w, r, ac, areq)
	}
	limit := agentclient.DefaultOutputLimit
	if l, err := strconv.Atoi(r.URL.Query().Get("outputLimit")); err == nil && l > 0 && l <= 16<<20 {
		limit = l
	}
	res, err := ac.Run(r.Context(), areq, limit)
	if err != nil {
		if errors.Is(err, agentclient.ErrStartFailed) {
			return &sandbox.Problem{Type: "exec/start-failed", Title: "Command could not be started", Status: 422, Detail: err.Error()}
		}
		return agentErr(err)
	}
	out := types.ExecResult{ExitCode: res.ExitCode, Signal: res.Signal, TimedOut: res.TimedOut, Truncated: res.Truncated, DurationMs: res.Duration.Milliseconds()}
	if utf8.Valid(res.Stdout) && utf8.Valid(res.Stderr) {
		out.Stdout, out.Stderr = string(res.Stdout), string(res.Stderr)
	} else {
		out.Encoding = "base64"
		out.Stdout, out.Stderr = base64.StdEncoding.EncodeToString(res.Stdout), base64.StdEncoding.EncodeToString(res.Stderr)
	}
	s.Bus.Publish("exec.exited", sb.ID, p.ID(), map[string]any{"exitCode": res.ExitCode, "durationMs": out.DurationMs})
	return writeJSON(w, http.StatusOK, out)
}

func firstArg(a []string) string {
	if len(a) == 0 {
		return ""
	}
	f := a[0]
	if len(f) > 64 {
		f = f[:64]
	}
	return f
}

type ndjsonWriter struct {
	w    http.ResponseWriter
	f    http.Flusher
	kind string
	enc  *json.Encoder
}

func (n *ndjsonWriter) Write(p []byte) (int, error) {
	if err := n.enc.Encode(types.ExecFrame{Type: n.kind, Data: base64.StdEncoding.EncodeToString(p)}); err != nil {
		return 0, err
	}
	if n.f != nil {
		n.f.Flush()
	}
	return len(p), nil
}

func (s *Server) execStream(w http.ResponseWriter, r *http.Request, ac *agentclient.Client, req agentclient.ExecRequest) error {
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	f, _ := w.(http.Flusher)
	enc := json.NewEncoder(w)
	out := &ndjsonWriter{w: w, f: f, kind: "stdout", enc: enc}
	errw := &ndjsonWriter{w: w, f: f, kind: "stderr", enc: enc}
	es, err := ac.Stream(r.Context(), req, out, errw)
	if err != nil {
		_ = enc.Encode(types.ExecFrame{Type: "error", Message: err.Error()})
		return nil // headers already sent
	}
	_ = enc.Encode(types.ExecFrame{Type: "exit", ExitCode: int(es.Code), Signal: int(es.Signal), TimedOut: es.TimedOut})
	if f != nil {
		f.Flush()
	}
	return nil
}

// wsWriter sends output on one channel of the exec WebSocket.
type wsWriter struct {
	ctx context.Context
	c   *websocket.Conn
	ch  byte
}

func (w *wsWriter) Write(p []byte) (int, error) {
	msg := make([]byte, len(p)+1)
	msg[0] = w.ch
	copy(msg[1:], p)
	if err := w.c.Write(w.ctx, websocket.MessageBinary, msg); err != nil {
		return 0, err
	}
	return len(p), nil
}

func sendControl(ctx context.Context, c *websocket.Conn, m types.ControlMessage) error {
	b, _ := json.Marshal(m)
	return c.Write(ctx, websocket.MessageBinary, append([]byte{types.ChanControl}, b...))
}

// execWS is the interactive exec endpoint (see types.Chan* for the framing).
// Query: cmd (repeatable) | command, tty, rows, cols, cwd, user, env=K=V (repeatable), timeout.
func (s *Server) execWS(w http.ResponseWriter, r *http.Request, p *auth.Principal) error {
	q := r.URL.Query()
	req := types.ExecRequest{Cmd: q["cmd"], Command: q.Get("command"), Cwd: q.Get("cwd"), User: q.Get("user"), TTY: q.Get("tty") == "true"}
	if t := q.Get("timeout"); t != "" {
		d, err := time.ParseDuration(t)
		if err != nil {
			return badRequest("timeout: " + err.Error())
		}
		req.Timeout = types.Duration(d)
	}
	if env := q["env"]; len(env) > 0 {
		req.Env = map[string]string{}
		for _, kv := range env {
			k, v, ok := strings.Cut(kv, "=")
			if !ok {
				return badRequest("env must be KEY=VALUE")
			}
			req.Env[k] = v
		}
	}
	areq, err := execRequest(req)
	if err != nil {
		return err
	}
	rows, _ := strconv.Atoi(q.Get("rows"))
	cols, _ := strconv.Atoi(q.Get("cols"))
	areq.Rows, areq.Cols = uint32(rows), uint32(cols)
	sb, ac, err := s.agentFor(r, p)
	if err != nil {
		return err
	}
	defer ac.Close()

	c, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		// Non-browser clients (CLI, SDKs) send no Origin; browsers must be same-origin.
		OriginPatterns: []string{},
	})
	if err != nil {
		return nil // Accept already wrote the HTTP error
	}
	c.SetReadLimit(1 << 20)
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	defer c.CloseNow()
	s.Bus.Publish("exec.started", sb.ID, p.ID(), map[string]any{"argv0": firstArg(areq.Argv), "interactive": true})

	stdinR, stdinW := io.Pipe()
	resize := make(chan [2]uint32, 4)
	signals := make(chan int, 4)
	areq.Stdin, areq.Resize, areq.Signal = stdinR, resize, signals

	go func() {
		defer stdinW.Close()
		for {
			typ, data, err := c.Read(ctx)
			if err != nil {
				cancel()
				return
			}
			if typ != websocket.MessageBinary || len(data) == 0 {
				continue
			}
			switch data[0] {
			case types.ChanStdin:
				if _, err := stdinW.Write(data[1:]); err != nil {
					return
				}
			case types.ChanControl:
				var m types.ControlMessage
				if json.Unmarshal(data[1:], &m) != nil {
					continue
				}
				switch m.Type {
				case "resize":
					select {
					case resize <- [2]uint32{m.Rows, m.Cols}:
					default:
					}
				case "signal":
					if m.Signal > 0 && m.Signal < 32 {
						signals <- m.Signal
					}
				case "eof":
					stdinW.Close()
				}
			}
		}
	}()

	es, err := ac.Stream(ctx, areq, &wsWriter{ctx: ctx, c: c, ch: types.ChanStdout}, &wsWriter{ctx: ctx, c: c, ch: types.ChanStderr})
	if err != nil {
		_ = sendControl(ctx, c, types.ControlMessage{Type: "error", Message: err.Error()})
		c.Close(websocket.StatusInternalError, "exec failed")
		return nil
	}
	_ = sendControl(ctx, c, types.ControlMessage{Type: "exit", ExitCode: int(es.Code), Signal: int(es.Signal), TimedOut: es.TimedOut})
	c.Close(websocket.StatusNormalClosure, "exited")
	return nil
}

// Background processes are tracked inside the guest under /tmp/.tupac/proc/<id>.{pid,log,exit}
// so they survive API restarts and need no host-side state.
const procDir = "/tmp/.tupac/proc"

const procStartScript = `mkdir -p "$TUPAC_PROC_DIR" && cd "${TUPAC_PROC_CWD:-.}" 2>/dev/null; ` +
	`nohup sh -c 'sh -c "$TUPAC_PROC_CMD"; echo $? > "$TUPAC_PROC_DIR/$TUPAC_PROC_ID.exit"' ` +
	`> "$TUPAC_PROC_DIR/$TUPAC_PROC_ID.log" 2>&1 < /dev/null & ` +
	`echo "$! $$" > "$TUPAC_PROC_DIR/$TUPAC_PROC_ID.pid"; echo "$!"`

func validProcID(id string) bool {
	if len(id) < 2 || len(id) > 32 || id[0] != 'p' {
		return false
	}
	for _, c := range id[1:] {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

func (s *Server) startProcess(w http.ResponseWriter, r *http.Request, p *auth.Principal) error {
	var req types.StartProcessRequest
	if err := decodeJSON(r, &req); err != nil {
		return err
	}
	if strings.TrimSpace(req.Command) == "" {
		return badRequest("command is required")
	}
	_, ac, err := s.agentFor(r, p)
	if err != nil {
		return err
	}
	defer ac.Close()
	var b [6]byte
	_, _ = rand.Read(b[:])
	id := "p" + hex.EncodeToString(b[:])
	env := map[string]string{}
	for k, v := range req.Env {
		env[k] = v
	}
	env["TUPAC_PROC_CMD"], env["TUPAC_PROC_ID"], env["TUPAC_PROC_DIR"], env["TUPAC_PROC_CWD"] = req.Command, id, procDir, req.Cwd
	res, err := ac.Run(r.Context(), agentclient.ExecRequest{Argv: []string{"/bin/sh", "-c", procStartScript}, Env: env, User: req.User, Timeout: 30 * time.Second}, 4096)
	if err != nil {
		return agentErr(err)
	}
	if res.ExitCode != 0 {
		return &sandbox.Problem{Type: "exec/start-failed", Title: "Process could not be started", Status: 422, Detail: strings.TrimSpace(string(res.Stderr))}
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(res.Stdout)))
	return writeJSON(w, http.StatusCreated, types.Process{ID: id, PID: pid, Command: req.Command, Running: true})
}

func (s *Server) processStatus(ctx context.Context, ac *agentclient.Client, id string) (types.Process, error) {
	script := `D="$TUPAC_PROC_DIR"; I="$TUPAC_PROC_ID"; [ -f "$D/$I.pid" ] || exit 3; read P G < "$D/$I.pid"; ` +
		`if [ -f "$D/$I.exit" ]; then echo "$P exited $(cat "$D/$I.exit")"; elif kill -0 "$P" 2>/dev/null; then echo "$P running"; else echo "$P lost"; fi`
	res, err := ac.Run(ctx, agentclient.ExecRequest{Argv: []string{"/bin/sh", "-c", script},
		Env: map[string]string{"TUPAC_PROC_DIR": procDir, "TUPAC_PROC_ID": id}, Timeout: 15 * time.Second}, 4096)
	if err != nil {
		return types.Process{}, agentErr(err)
	}
	if res.ExitCode == 3 {
		return types.Process{}, sandbox.ErrNotFound("process", id)
	}
	f := strings.Fields(string(res.Stdout))
	if len(f) < 2 {
		return types.Process{}, fmt.Errorf("unexpected process status %q", res.Stdout)
	}
	pid, _ := strconv.Atoi(f[0])
	pr := types.Process{ID: id, PID: pid, Running: f[1] == "running"}
	if f[1] == "exited" && len(f) > 2 {
		if code, err := strconv.Atoi(f[2]); err == nil {
			pr.ExitCode = &code
		}
	}
	return pr, nil
}

func (s *Server) listProcesses(w http.ResponseWriter, r *http.Request, p *auth.Principal) error {
	_, ac, err := s.agentFor(r, p)
	if err != nil {
		return err
	}
	defer ac.Close()
	res, err := ac.Run(r.Context(), agentclient.ExecRequest{Argv: []string{"/bin/sh", "-c", `ls "$TUPAC_PROC_DIR" 2>/dev/null | sed -n 's/\.pid$//p'`},
		Env: map[string]string{"TUPAC_PROC_DIR": procDir}, Timeout: 15 * time.Second}, 1<<16)
	if err != nil {
		return agentErr(err)
	}
	out := []types.Process{}
	for _, id := range strings.Fields(string(res.Stdout)) {
		if !validProcID(id) {
			continue
		}
		if pr, err := s.processStatus(r.Context(), ac, id); err == nil {
			out = append(out, pr)
		}
	}
	return writeJSON(w, http.StatusOK, out)
}

func (s *Server) getProcess(w http.ResponseWriter, r *http.Request, p *auth.Principal) error {
	id := r.PathValue("pid")
	if !validProcID(id) {
		return sandbox.ErrNotFound("process", id)
	}
	_, ac, err := s.agentFor(r, p)
	if err != nil {
		return err
	}
	defer ac.Close()
	pr, err := s.processStatus(r.Context(), ac, id)
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, pr)
}

func (s *Server) killProcess(w http.ResponseWriter, r *http.Request, p *auth.Principal) error {
	id := r.PathValue("pid")
	if !validProcID(id) {
		return sandbox.ErrNotFound("process", id)
	}
	sig := int(syscall.SIGTERM)
	if v := r.URL.Query().Get("signal"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 31 {
			return badRequest("signal must be a number between 1 and 31")
		}
		sig = n
	}
	_, ac, err := s.agentFor(r, p)
	if err != nil {
		return err
	}
	defer ac.Close()
	// Signal the whole process group of the launching shell (the wrapper and the command).
	script := `D="$TUPAC_PROC_DIR"; I="$TUPAC_PROC_ID"; [ -f "$D/$I.pid" ] || exit 3; read P G < "$D/$I.pid"; ` +
		`kill -"$TUPAC_SIG" -"$G" 2>/dev/null || kill -"$TUPAC_SIG" "$P"`
	res, err := ac.Run(r.Context(), agentclient.ExecRequest{Argv: []string{"/bin/sh", "-c", script},
		Env: map[string]string{"TUPAC_PROC_DIR": procDir, "TUPAC_PROC_ID": id, "TUPAC_SIG": strconv.Itoa(sig)}, Timeout: 15 * time.Second}, 4096)
	if err != nil {
		return agentErr(err)
	}
	if res.ExitCode == 3 {
		return sandbox.ErrNotFound("process", id)
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Server) processLogs(w http.ResponseWriter, r *http.Request, p *auth.Principal) error {
	id := r.PathValue("pid")
	if !validProcID(id) {
		return sandbox.ErrNotFound("process", id)
	}
	_, ac, err := s.agentFor(r, p)
	if err != nil {
		return err
	}
	defer ac.Close()
	path := procDir + "/" + id + ".log"
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	follow := r.URL.Query().Get("follow") == "true"
	var offset int64
	f, _ := w.(http.Flusher)
	for {
		n, err := readFileFrom(r.Context(), ac, path, offset, w)
		if err != nil {
			if offset == 0 {
				return agentErr(err)
			}
			return nil
		}
		offset += n
		if !follow {
			return nil
		}
		if f != nil {
			f.Flush()
		}
		if pr, err := s.processStatus(r.Context(), ac, id); err == nil && !pr.Running && n == 0 {
			return nil
		}
		select {
		case <-r.Context().Done():
			return nil
		case <-time.After(500 * time.Millisecond):
		}
	}
}
