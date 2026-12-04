package client

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"sync"

	"github.com/coder/websocket"

	"github.com/swissmarley/tupac/pkg/types"
)

// Session is an interactive exec session over WebSocket.
type Session struct {
	c      *websocket.Conn
	ctx    context.Context
	mu     sync.Mutex
	exit   chan types.ControlMessage
	err    error
	Stdout io.Writer
	Stderr io.Writer
}

// SessionOptions configures ExecInteractive.
type SessionOptions struct {
	Cmd     []string
	Command string
	TTY     bool
	Rows    uint32
	Cols    uint32
	Cwd     string
	User    string
	Env     map[string]string
}

// ExecInteractive opens an interactive exec session. Output is written to stdout/stderr;
// use Write/Resize/Signal/CloseStdin and Wait.
func (c *Client) ExecInteractive(ctx context.Context, id string, o SessionOptions, stdout, stderr io.Writer) (*Session, error) {
	q := url.Values{}
	for _, a := range o.Cmd {
		q.Add("cmd", a)
	}
	if o.Command != "" {
		q.Set("command", o.Command)
	}
	if o.TTY {
		q.Set("tty", "true")
	}
	if o.Rows > 0 {
		q.Set("rows", strconv.Itoa(int(o.Rows)))
		q.Set("cols", strconv.Itoa(int(o.Cols)))
	}
	if o.Cwd != "" {
		q.Set("cwd", o.Cwd)
	}
	if o.User != "" {
		q.Set("user", o.User)
	}
	for k, v := range o.Env {
		q.Add("env", k+"="+v)
	}
	u := *c.base
	if u.Scheme == "https" {
		u.Scheme = "wss"
	} else {
		u.Scheme = "ws"
	}
	u.Path = "/v1/sandboxes/" + url.PathEscape(id) + "/exec/ws"
	u.RawQuery = q.Encode()
	h := http.Header{}
	if c.token != "" {
		h.Set("Authorization", "Bearer "+c.token)
	}
	conn, resp, err := websocket.Dial(ctx, u.String(), &websocket.DialOptions{HTTPClient: c.HTTP, HTTPHeader: h})
	if err != nil {
		if resp != nil && resp.StatusCode >= 400 {
			return nil, decodeError(resp)
		}
		return nil, err
	}
	conn.SetReadLimit(1 << 20)
	s := &Session{c: conn, ctx: ctx, exit: make(chan types.ControlMessage, 1), Stdout: stdout, Stderr: stderr}
	go s.readLoop()
	return s, nil
}

func (s *Session) readLoop() {
	defer close(s.exit)
	for {
		_, data, err := s.c.Read(s.ctx)
		if err != nil {
			// Keep an error the server already explained (a control "error" message comes
			// before its close frame), rather than the bare close frame.
			if s.err == nil && websocket.CloseStatus(err) != websocket.StatusNormalClosure {
				s.err = err
			}
			return
		}
		if len(data) == 0 {
			continue
		}
		switch data[0] {
		case types.ChanStdout:
			if s.Stdout != nil {
				_, _ = s.Stdout.Write(data[1:])
			}
		case types.ChanStderr:
			if s.Stderr != nil {
				_, _ = s.Stderr.Write(data[1:])
			}
		case types.ChanControl:
			var m types.ControlMessage
			if json.Unmarshal(data[1:], &m) == nil {
				switch m.Type {
				case "exit":
					s.exit <- m
				case "error":
					s.err = errors.New("exec: " + m.Message)
				}
			}
		}
	}
}

func (s *Session) send(ch byte, payload []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.c.Write(s.ctx, websocket.MessageBinary, append([]byte{ch}, payload...))
}

func (s *Session) control(m types.ControlMessage) error {
	b, _ := json.Marshal(m)
	return s.send(types.ChanControl, b)
}

// Write sends stdin.
func (s *Session) Write(p []byte) (int, error) {
	if err := s.send(types.ChanStdin, p); err != nil {
		return 0, err
	}
	return len(p), nil
}

// CloseStdin signals end of input.
func (s *Session) CloseStdin() error { return s.control(types.ControlMessage{Type: "eof"}) }

// Resize changes the terminal size.
func (s *Session) Resize(rows, cols uint32) error {
	return s.control(types.ControlMessage{Type: "resize", Rows: rows, Cols: cols})
}

// Signal forwards a POSIX signal.
func (s *Session) Signal(sig int) error {
	return s.control(types.ControlMessage{Type: "signal", Signal: sig})
}

// Wait blocks until the process exits and returns its exit message.
func (s *Session) Wait() (types.ControlMessage, error) {
	m, ok := <-s.exit
	defer s.c.CloseNow()
	if !ok {
		if s.err != nil {
			return m, s.err
		}
		return m, errors.New("exec: connection closed before exit")
	}
	return m, nil
}
