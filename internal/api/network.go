package api

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"time"

	"github.com/coder/websocket"

	"github.com/swissmarley/tupac/internal/auth"
	"github.com/swissmarley/tupac/internal/proxy"
	"github.com/swissmarley/tupac/internal/sandbox"
	"github.com/swissmarley/tupac/pkg/types"
)

// PreviewLinker issues one-time preview login links (implemented by proxy.Server).
type PreviewLinker interface {
	Link(p *sandbox.Preview, subject string) string
}

func (s *Server) registerNetworkRoutes() {
	s.handle("GET", "/v1/ca.crt", "-", s.caCert)
	s.handle("GET", "/v1/sandboxes/{id}/ports", auth.ScopeSandboxRead, s.listPorts)
	s.handle("GET", "/v1/sandboxes/{id}/previews", auth.ScopeSandboxRead, s.listPreviews)
	s.handle("POST", "/v1/sandboxes/{id}/previews", auth.ScopePreviewWrite, s.idempotent(s.createPreview))
	s.handle("DELETE", "/v1/sandboxes/{id}/previews/{previewId}", auth.ScopePreviewWrite, s.deletePreview)
	s.handle("POST", "/v1/sandboxes/{id}/previews/{previewId}/link", auth.ScopeSandboxRead, s.previewLink)
	s.handle("GET", "/v1/sandboxes/{id}/port-forward/ws", auth.ScopeSandboxExec, s.portForwardWS)
	s.handle("GET", "/v1/sandboxes/{id}/vnc/ws", auth.ScopeSandboxExec, s.vncWS)
}

func (s *Server) caCert(w http.ResponseWriter, r *http.Request, _ *auth.Principal) error {
	if s.CACert == nil {
		return &sandbox.Problem{Type: "feature/unsupported", Title: "No internal CA", Status: 404,
			Detail: "preview.mode is not internal-ca: previews use publicly trusted or Tailscale certificates"}
	}
	w.Header().Set("Content-Type", "application/x-pem-file")
	w.Header().Set("Content-Disposition", `attachment; filename="tupac-ca.crt"`)
	_, err := w.Write(s.CACert())
	return err
}

func (s *Server) listPorts(w http.ResponseWriter, r *http.Request, p *auth.Principal) error {
	sb, err := s.sandboxFor(r, p)
	if err != nil {
		return err
	}
	ports, err := s.Engine.Ports(r.Context(), sb.ID)
	if err != nil {
		return err
	}
	previews := map[int]string{}
	if pv, err := s.Engine.ListPreviews(sb.ID); err == nil {
		for _, x := range pv {
			previews[x.Port] = x.URL
		}
	}
	out := types.PortList{Items: []types.ListeningPort{}}
	for _, lp := range ports {
		ip := net.ParseIP(lp.Address)
		out.Items = append(out.Items, types.ListeningPort{
			Port: int(lp.Port), Address: lp.Address, Protocol: lp.Protocol, PID: int(lp.Pid), Process: lp.Process,
			Reachable: ip == nil || !ip.IsLoopback(), Preview: previews[int(lp.Port)],
		})
	}
	return writeJSON(w, http.StatusOK, out)
}

func (s *Server) listPreviews(w http.ResponseWriter, r *http.Request, p *auth.Principal) error {
	sb, err := s.sandboxFor(r, p)
	if err != nil {
		return err
	}
	ps, err := s.Engine.ListPreviews(sb.ID)
	if err != nil {
		return err
	}
	out := types.PreviewList{Items: []types.Preview{}}
	for _, x := range ps {
		out.Items = append(out.Items, toPreview(x))
	}
	return writeJSON(w, http.StatusOK, out)
}

func (s *Server) createPreview(w http.ResponseWriter, r *http.Request, p *auth.Principal) error {
	sb, err := s.sandboxFor(r, p)
	if err != nil {
		return err
	}
	var req types.PreviewSpec
	if err := decodeJSON(r, &req); err != nil {
		return err
	}
	// Public previews bypass authentication entirely: only admins may create them.
	if req.Access == sandbox.AccessPublic && !p.Has(auth.ScopeAdmin) {
		return forbidden("public previews require the admin scope")
	}
	pv, err := s.Engine.CreatePreview(sb.ID, sandbox.PreviewSpec{Port: req.Port, Access: req.Access})
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusCreated, toPreview(pv))
}

func (s *Server) deletePreview(w http.ResponseWriter, r *http.Request, p *auth.Principal) error {
	sb, err := s.sandboxFor(r, p)
	if err != nil {
		return err
	}
	if err := s.Engine.DeletePreview(sb.ID, r.PathValue("previewId")); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Server) previewLink(w http.ResponseWriter, r *http.Request, p *auth.Principal) error {
	if s.Previews == nil {
		return &sandbox.Problem{Type: "feature/unsupported", Title: "Preview proxy disabled", Status: 501}
	}
	sb, err := s.sandboxFor(r, p)
	if err != nil && s.Cluster != nil {
		if _, rs, ok := s.Cluster.Locate(r.PathValue("id")); ok && rs != nil && p.CanAccess(rs.Labels) {
			if pv, ok := s.Cluster.RemotePreview(rs.ID, r.PathValue("previewId")); ok {
				s.Bus.Publish("preview.link", rs.ID, p.ID(), map[string]any{"preview": pv.ID, "port": pv.Port, "node": rs.NodeID})
				return writeJSON(w, http.StatusOK, types.PreviewLink{URL: s.Previews.Link(pv, p.ID()), ExpiresAt: time.Now().Add(proxy.LinkTTL).UTC()})
			}
		}
	}
	if err != nil {
		return err
	}
	ps, err := s.Engine.ListPreviews(sb.ID)
	if err != nil {
		return err
	}
	for _, x := range ps {
		if x.ID == r.PathValue("previewId") {
			s.Bus.Publish("preview.link", sb.ID, p.ID(), map[string]any{"preview": x.ID, "port": x.Port})
			return writeJSON(w, http.StatusOK, types.PreviewLink{URL: s.Previews.Link(x, p.ID()), ExpiresAt: time.Now().Add(proxy.LinkTTL).UTC()})
		}
	}
	return sandbox.ErrNotFound("preview", r.PathValue("previewId"))
}

// tunnel connects a WebSocket to a guest TCP port (binary frames both ways).
func (s *Server) tunnel(w http.ResponseWriter, r *http.Request, p *auth.Principal, port int, subprotocols []string, event string) error {
	sb, err := s.sandboxFor(r, p)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Minute)
	gc, err := s.Engine.DialGuest(ctx, sb.ID, port, true)
	cancel()
	if err != nil {
		return err
	}
	defer gc.Close()
	c, err := websocket.Accept(w, r, &websocket.AcceptOptions{OriginPatterns: []string{}, Subprotocols: subprotocols})
	if err != nil {
		return nil
	}
	defer c.CloseNow()
	s.Bus.Publish(event, sb.ID, p.ID(), map[string]any{"port": port})
	wctx, wcancel := context.WithCancel(r.Context())
	defer wcancel()
	ws := websocket.NetConn(wctx, c, websocket.MessageBinary)
	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(gc, ws); closeWrite(gc); done <- struct{}{} }()
	go func() { _, _ = io.Copy(ws, gc); done <- struct{}{} }()
	<-done
	c.Close(websocket.StatusNormalClosure, "")
	return nil
}

func closeWrite(c net.Conn) {
	if cw, ok := c.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
	}
}

func (s *Server) portForwardWS(w http.ResponseWriter, r *http.Request, p *auth.Principal) error {
	port, err := strconv.Atoi(r.URL.Query().Get("port"))
	if err != nil || port < 1 || port > 65535 {
		return badRequest("port query parameter (1-65535) is required")
	}
	return s.tunnel(w, r, p, port, nil, "portforward.opened")
}

// vncWS tunnels the macOS guest's Screen Sharing (VNC, port 5900) for noVNC or `tupac vnc`.
func (s *Server) vncWS(w http.ResponseWriter, r *http.Request, p *auth.Principal) error {
	sb, err := s.sandboxFor(r, p)
	if err != nil {
		return err
	}
	if sb.Spec.OS != sandbox.MacOS {
		return sandbox.ErrInvalid(errors.New("VNC is available for macOS sandboxes; Linux sandboxes have no display"))
	}
	return s.tunnel(w, r, p, 5900, []string{"binary"}, "vnc.opened")
}
