package agent

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"sort"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/creack/pty"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	agentv1 "github.com/swissmarley/tupac/api/gen/agent/v1"
)

const (
	readChunk   = 32 * 1024
	drainGrace  = 500 * time.Millisecond
	defaultPATH = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin:/opt/homebrew/bin"
)

// Exec implements agentv1.AgentServer.
func (s *Server) Exec(stream agentv1.Agent_ExecServer) error {
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	start := first.GetStart()
	if start == nil || len(start.Argv) == 0 {
		return status.Error(codes.InvalidArgument, "first message must be start with a non-empty argv")
	}

	cmd, err := s.buildCmd(start)
	if err != nil {
		return stream.Send(exitMsg(&agentv1.ExitStatus{Code: -1, Error: err.Error()}))
	}

	// Serialize all sends: grpc streams are not safe for concurrent Send.
	out := make(chan *agentv1.ExecServerMsg, 64)
	sendErr := make(chan error, 1)
	go func() {
		for m := range out {
			if err := stream.Send(m); err != nil {
				sendErr <- err
				for range out { // drain so producers never block
				}
				return
			}
		}
		sendErr <- nil
	}()

	var (
		stdinW  io.WriteCloser
		ptmx    *os.File
		readers sync.WaitGroup
		closers []io.Closer
	)
	pump := func(r io.Reader, mk func([]byte) *agentv1.ExecServerMsg) {
		defer readers.Done()
		buf := make([]byte, readChunk)
		for {
			n, err := r.Read(buf)
			if n > 0 {
				out <- mk(append([]byte(nil), buf[:n]...))
			}
			if err != nil {
				return
			}
		}
	}
	stdoutMsg := func(b []byte) *agentv1.ExecServerMsg {
		return &agentv1.ExecServerMsg{Msg: &agentv1.ExecServerMsg_Stdout{Stdout: b}}
	}
	stderrMsg := func(b []byte) *agentv1.ExecServerMsg {
		return &agentv1.ExecServerMsg{Msg: &agentv1.ExecServerMsg_Stderr{Stderr: b}}
	}

	if start.Tty {
		size := &pty.Winsize{Rows: uint16(nonZero(start.Rows, 24)), Cols: uint16(nonZero(start.Cols, 80))}
		// pty.StartWithAttrs makes the child a session leader with the pty as its
		// controlling terminal, so signals go to the foreground process group.
		ptmx, err = pty.StartWithAttrs(cmd, size, &syscall.SysProcAttr{Setsid: true, Setctty: true, Credential: cmd.SysProcAttr.Credential})
		if err != nil {
			close(out)
			<-sendErr
			return stream.Send(exitMsg(&agentv1.ExitStatus{Code: -1, Error: err.Error()}))
		}
		stdinW = ptmx
		closers = append(closers, ptmx)
		readers.Add(1)
		go pump(ptmx, stdoutMsg)
	} else {
		stdin, err := cmd.StdinPipe()
		if err != nil {
			close(out)
			<-sendErr
			return status.Error(codes.Internal, err.Error())
		}
		stdinW = stdin
		or, ow, err := os.Pipe()
		if err != nil {
			close(out)
			<-sendErr
			return status.Error(codes.Internal, err.Error())
		}
		er, ew, err := os.Pipe()
		if err != nil {
			close(out)
			<-sendErr
			return status.Error(codes.Internal, err.Error())
		}
		cmd.Stdout, cmd.Stderr = ow, ew
		if err := cmd.Start(); err != nil {
			or.Close()
			ow.Close()
			er.Close()
			ew.Close()
			close(out)
			<-sendErr
			return stream.Send(exitMsg(&agentv1.ExitStatus{Code: -1, Error: err.Error()}))
		}
		ow.Close()
		ew.Close()
		closers = append(closers, or, er)
		readers.Add(2)
		go pump(or, stdoutMsg)
		go pump(er, stderrMsg)
	}
	out <- &agentv1.ExecServerMsg{Msg: &agentv1.ExecServerMsg_StartedPid{StartedPid: int32(cmd.Process.Pid)}}

	// Client -> process: stdin, resize, signals.
	go func() {
		for {
			m, err := stream.Recv()
			if err != nil {
				return
			}
			switch v := m.Msg.(type) {
			case *agentv1.ExecClientMsg_Stdin:
				if _, err := stdinW.Write(v.Stdin); err != nil && !errors.Is(err, os.ErrClosed) {
					s.Log.Debug("stdin write", "err", err)
				}
			case *agentv1.ExecClientMsg_StdinEof:
				if ptmx != nil {
					_, _ = ptmx.Write([]byte{4}) // ^D
				} else {
					_ = stdinW.Close()
				}
			case *agentv1.ExecClientMsg_Resize:
				if ptmx != nil {
					_ = pty.Setsize(ptmx, &pty.Winsize{Rows: uint16(v.Resize.Rows), Cols: uint16(v.Resize.Cols)})
				}
			case *agentv1.ExecClientMsg_Signal:
				signalGroup(cmd, syscall.Signal(v.Signal))
			}
		}
	}()

	// Timeout and client cancellation kill the whole process group.
	var timedOut bool
	var tmu sync.Mutex
	done := make(chan struct{})
	go func() {
		var timer <-chan time.Time
		if start.TimeoutMs > 0 {
			t := time.NewTimer(time.Duration(start.TimeoutMs) * time.Millisecond)
			defer t.Stop()
			timer = t.C
		}
		select {
		case <-done:
		case <-timer:
			tmu.Lock()
			timedOut = true
			tmu.Unlock()
			signalGroup(cmd, syscall.SIGKILL)
		case <-stream.Context().Done():
			signalGroup(cmd, syscall.SIGKILL)
		}
	}()

	waitErr := cmd.Wait()
	close(done)

	// Give readers a moment to drain; background grandchildren may keep pipes open.
	drained := make(chan struct{})
	go func() { readers.Wait(); close(drained) }()
	select {
	case <-drained:
	case <-time.After(drainGrace):
		for _, c := range closers {
			_ = c.Close()
		}
		<-drained
	}
	for _, c := range closers {
		_ = c.Close()
	}

	tmu.Lock()
	es := exitStatus(cmd, waitErr, timedOut)
	tmu.Unlock()
	out <- exitMsg(es)
	close(out)
	return <-sendErr
}

func exitMsg(es *agentv1.ExitStatus) *agentv1.ExecServerMsg {
	return &agentv1.ExecServerMsg{Msg: &agentv1.ExecServerMsg_Exit{Exit: es}}
}

func exitStatus(cmd *exec.Cmd, waitErr error, timedOut bool) *agentv1.ExitStatus {
	es := &agentv1.ExitStatus{TimedOut: timedOut}
	if cmd.ProcessState == nil {
		es.Code = -1
		if waitErr != nil {
			es.Error = waitErr.Error()
		}
		return es
	}
	if ws, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		es.Code = -1
		es.Signal = int32(ws.Signal())
		return es
	}
	es.Code = int32(cmd.ProcessState.ExitCode())
	return es
}

func signalGroup(cmd *exec.Cmd, sig syscall.Signal) {
	if cmd.Process == nil {
		return
	}
	// Negative PID targets the process group (the child is a group/session leader).
	if err := syscall.Kill(-cmd.Process.Pid, sig); err != nil {
		_ = cmd.Process.Signal(sig)
	}
}

func nonZero(v, def uint32) uint32 {
	if v == 0 {
		return def
	}
	return v
}

func (s *Server) buildCmd(start *agentv1.ExecStart) (*exec.Cmd, error) {
	defEnv, defUser, defCwd := s.defaults()
	argv := start.Argv
	if start.Shell {
		argv = []string{"/bin/sh", "-lc", start.Argv[0]}
	}
	path, err := lookPathEnv(argv[0], mergeEnv(defEnv, start.Env)["PATH"])
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(path, argv[1:]...)
	cmd.Args[0] = argv[0]
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: !start.Tty}

	userName := start.User
	if userName == "" {
		userName = defUser
	}
	env := mergeEnv(defEnv, start.Env)
	home := "/root"
	if userName != "" {
		u, err := user.Lookup(userName)
		if err != nil {
			return nil, fmt.Errorf("user %q: %w", userName, err)
		}
		uid, _ := strconv.ParseUint(u.Uid, 10, 32)
		gid, _ := strconv.ParseUint(u.Gid, 10, 32)
		cred := &syscall.Credential{Uid: uint32(uid), Gid: uint32(gid)}
		var groups []uint32
		if gids, err := u.GroupIds(); err == nil {
			for _, g := range gids {
				if n, err := strconv.ParseUint(g, 10, 32); err == nil {
					groups = append(groups, uint32(n))
				}
			}
		}
		cred.Groups = supplementaryGroups(uint32(gid), groups, maxGroups)
		if uint32(uid) != uint32(os.Getuid()) {
			cmd.SysProcAttr.Credential = cred
		}
		home = u.HomeDir
		setDefault(env, "USER", u.Username)
		setDefault(env, "LOGNAME", u.Username)
	} else if h, err := os.UserHomeDir(); err == nil {
		home = h
	}
	setDefault(env, "HOME", home)
	setDefault(env, "PATH", defaultPATH)
	if start.Tty {
		setDefault(env, "TERM", "xterm-256color")
	}
	cmd.Env = envList(env)

	cwd := start.Cwd
	if cwd == "" {
		cwd = defCwd
	}
	if cwd == "" {
		cwd = home
	}
	if fi, err := os.Stat(cwd); err != nil || !fi.IsDir() {
		cwd = "/"
	}
	cmd.Dir = cwd
	return cmd, nil
}

// lookPathEnv resolves name against the target PATH (not the agent's own PATH).
func lookPathEnv(name, pathEnv string) (string, error) {
	if pathEnv == "" {
		pathEnv = defaultPATH
	}
	if containsSlash(name) {
		return name, nil
	}
	for _, dir := range splitList(pathEnv) {
		if dir == "" {
			dir = "."
		}
		p := dir + "/" + name
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() && fi.Mode()&0o111 != 0 {
			return p, nil
		}
	}
	return "", fmt.Errorf("%s: executable not found in PATH", name)
}

func containsSlash(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] == '/' {
			return true
		}
	}
	return false
}

func splitList(p string) []string {
	var out []string
	start := 0
	for i := 0; i <= len(p); i++ {
		if i == len(p) || p[i] == ':' {
			out = append(out, p[start:i])
			start = i + 1
		}
	}
	return out
}

func mergeEnv(base, over map[string]string) map[string]string {
	m := make(map[string]string, len(base)+len(over))
	for k, v := range base {
		m[k] = v
	}
	for k, v := range over {
		m[k] = v
	}
	return m
}

func setDefault(m map[string]string, k, v string) {
	if _, ok := m[k]; !ok {
		m[k] = v
	}
}

func envList(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k, v := range m {
		out = append(out, k+"="+v)
	}
	sort.Strings(out)
	return out
}
