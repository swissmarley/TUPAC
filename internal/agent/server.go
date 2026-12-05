// Package agent implements tupac-agent, the in-guest service that the host talks to over
// virtio-vsock. It runs as PID 1 (via the init supervisor) in Linux microVMs and as a
// LaunchDaemon in macOS guests.
package agent

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"runtime"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	agentv1 "github.com/swissmarley/tupac/api/gen/agent/v1"
	"github.com/swissmarley/tupac/internal/version"
)

// Server implements agentv1.AgentServer.
type Server struct {
	agentv1.UnimplementedAgentServer

	Log        *slog.Logger
	Supervised bool // running under the TUPAC PID 1 supervisor
	// These override platform behaviour. Test doubles that run the agent on a real host set
	// them all, so that nothing touches the machine: power, hostname, mounts and clock.
	PowerOff    func(reboot bool) error
	SetHostname func(name string) error
	ApplyMounts func(mounts []*agentv1.ShareMount, rosettaTag string) error
	SetClock    func(t time.Time) error
	bootTime    time.Time

	mu          sync.RWMutex
	defaultEnv  map[string]string
	defaultUser string
	defaultCwd  string
	sandboxID   string
}

// NewServer returns a Server with sane defaults.
func NewServer(log *slog.Logger) *Server {
	if log == nil {
		log = slog.Default()
	}
	return &Server{Log: log, bootTime: bootTime(), defaultEnv: map[string]string{}}
}

// Serve registers the service on a gRPC server and blocks serving l.
func (s *Server) Serve(l net.Listener) error {
	gs := grpc.NewServer(
		grpc.MaxRecvMsgSize(8<<20),
		grpc.MaxSendMsgSize(8<<20),
	)
	agentv1.RegisterAgentServer(gs, s)
	s.Log.Info("agent serving", "addr", l.Addr().String(), "version", version.Version,
		"uptime", time.Since(s.bootTime).Round(time.Second).String())
	return gs.Serve(l)
}

// Info implements agentv1.AgentServer.
func (s *Server) Info(context.Context, *agentv1.InfoRequest) (*agentv1.InfoResponse, error) {
	host, _ := os.Hostname()
	r := &agentv1.InfoResponse{
		AgentVersion: version.Version,
		Os:           runtime.GOOS,
		OsRelease:    osRelease(),
		Kernel:       kernelRelease(),
		Arch:         runtime.GOARCH,
		Hostname:     host,
		BootTimeUnix: s.bootTime.Unix(),
		Cpus:         uint32(runtime.NumCPU()),
		MemoryBytes:  memTotal(),
		Pid1:         os.Getpid() == 1 || s.Supervised,
		IpAddresses:  ipAddresses(),
	}
	return r, nil
}

// Configure implements agentv1.AgentServer.
func (s *Server) Configure(_ context.Context, req *agentv1.ConfigureRequest) (*agentv1.ConfigureResponse, error) {
	if req.Hostname != "" {
		if err := validHostname(req.Hostname); err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
		set := s.SetHostname
		if set == nil {
			set = setHostname
		}
		if err := set(req.Hostname); err != nil {
			s.Log.Warn("set hostname failed", "err", err)
		}
	}
	if req.HostTimeUnixNano > 0 {
		s.syncClock(time.Unix(0, req.HostTimeUnixNano))
	}
	if len(req.Mounts) > 0 || req.RosettaTag != "" {
		apply := s.ApplyMounts
		if apply == nil {
			apply = applyMounts
		}
		if err := apply(req.Mounts, req.RosettaTag); err != nil {
			return nil, status.Error(codes.FailedPrecondition, err.Error())
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, v := range req.Env {
		s.defaultEnv[k] = v
	}
	if req.DefaultUser != "" {
		s.defaultUser = req.DefaultUser
	}
	if req.DefaultCwd != "" {
		s.defaultCwd = req.DefaultCwd
	}
	if req.SandboxId != "" {
		s.sandboxID = req.SandboxId
	}
	return &agentv1.ConfigureResponse{MountsApplied: true}, nil
}

// syncClock sets the guest clock to the host's when they differ by more than a second, as
// they do after a wake from a saved state.
func (s *Server) syncClock(host time.Time) {
	skew := time.Since(host)
	if skew > -time.Second && skew < time.Second {
		return
	}
	set := s.SetClock
	if set == nil {
		set = setClock
	}
	if err := set(host); err != nil {
		s.Log.Warn("set clock failed", "err", err, "skew", skew)
		return
	}
	s.Log.Info("guest clock set from the host", "skew", skew.Round(time.Millisecond))
}

// Stats implements agentv1.AgentServer.
func (s *Server) Stats(context.Context, *agentv1.Empty) (*agentv1.StatsResponse, error) {
	st := systemStats()
	st.UptimeSec = int64(time.Since(s.bootTime).Seconds())
	return st, nil
}

// ResizeFS implements agentv1.AgentServer.
func (s *Server) ResizeFS(context.Context, *agentv1.Empty) (*agentv1.ResizeFSResponse, error) {
	resized, msg, err := resizeRootFS()
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	return &agentv1.ResizeFSResponse{Resized: resized, Message: msg}, nil
}

// Shutdown implements agentv1.AgentServer.
func (s *Server) Shutdown(_ context.Context, req *agentv1.ShutdownRequest) (*agentv1.Empty, error) {
	s.Log.Info("shutdown requested", "reboot", req.Reboot)
	go func() {
		time.Sleep(200 * time.Millisecond) // let the RPC response flush
		off := s.PowerOff
		if off == nil {
			off = func(reboot bool) error { return powerOff(reboot, s.Supervised) }
		}
		if err := off(req.Reboot); err != nil {
			s.Log.Error("power off failed", "err", err)
		}
	}()
	return &agentv1.Empty{}, nil
}

func (s *Server) defaults() (map[string]string, string, string) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	env := make(map[string]string, len(s.defaultEnv))
	for k, v := range s.defaultEnv {
		env[k] = v
	}
	return env, s.defaultUser, s.defaultCwd
}

func validHostname(h string) error {
	if len(h) > 63 || h == "" {
		return errors.New("hostname must be 1-63 characters")
	}
	for _, c := range h {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c >= 'A' && c <= 'Z') {
			return errors.New("hostname may only contain letters, digits and '-'")
		}
	}
	if strings.HasPrefix(h, "-") || strings.HasSuffix(h, "-") {
		return errors.New("hostname must not start or end with '-'")
	}
	return nil
}

// toStatus maps filesystem errors to gRPC status codes.
func toStatus(err error) error {
	if err == nil {
		return nil
	}
	if _, ok := status.FromError(err); ok {
		return err
	}
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return status.Error(codes.NotFound, err.Error())
	case errors.Is(err, fs.ErrExist):
		return status.Error(codes.AlreadyExists, err.Error())
	case errors.Is(err, fs.ErrPermission):
		return status.Error(codes.PermissionDenied, err.Error())
	case errors.Is(err, fs.ErrInvalid):
		return status.Error(codes.InvalidArgument, err.Error())
	default:
		return status.Error(codes.Internal, err.Error())
	}
}

func ipAddresses() []string {
	var out []string
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagLoopback != 0 || ifc.Flags&net.FlagUp == 0 {
			continue
		}
		addrs, _ := ifc.Addrs()
		for _, a := range addrs {
			if ipn, ok := a.(*net.IPNet); ok && !ipn.IP.IsLinkLocalUnicast() {
				out = append(out, ipn.IP.String())
			}
		}
	}
	return out
}
