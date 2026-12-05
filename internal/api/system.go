package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"runtime"
	"strconv"
	"strings"
	"time"

	openapispec "github.com/swissmarley/tupac/api/openapi"
	"github.com/swissmarley/tupac/internal/auth"
	"github.com/swissmarley/tupac/internal/engine"
	"github.com/swissmarley/tupac/internal/sandbox"
	"github.com/swissmarley/tupac/internal/state"
	"github.com/swissmarley/tupac/internal/version"
	"github.com/swissmarley/tupac/pkg/types"
)

func (s *Server) health(w http.ResponseWriter, r *http.Request, _ *auth.Principal) error {
	return writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) openapi(w http.ResponseWriter, r *http.Request, _ *auth.Principal) error {
	w.Header().Set("Content-Type", "application/yaml")
	_, err := w.Write(openapispec.Spec)
	return err
}

func (s *Server) info(w http.ResponseWriter, r *http.Request, p *auth.Principal) error {
	v := version.Get()
	return writeJSON(w, http.StatusOK, types.Info{
		Version: v.Version, Commit: v.Commit, HostOS: runtime.GOOS, HostArch: runtime.GOARCH, NodeID: engine.NodeID,
		Features: s.features(),
		Uptime:   types.Duration(time.Since(s.Started).Round(time.Second)), Caller: p.ID(), Scopes: p.Scopes,
	})
}

func (s *Server) capacity(w http.ResponseWriter, r *http.Request, _ *auth.Principal) error {
	out, err := s.localCapacity(r.Context())
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, out)
}

// localCapacity reports this node's capacity.
func (s *Server) localCapacity(ctx context.Context) (types.Capacity, error) {
	c, err := s.Engine.Capacity(ctx)
	if err != nil {
		return types.Capacity{}, err
	}
	out := types.Capacity{
		MacOSSlots: types.Slots{Total: c.Slots.Total, Used: c.Slots.Used, Foreign: c.Slots.Foreign, Queued: c.Slots.Queued},
		CPUs:       c.Host.CPUs, MemoryBytes: c.Host.MemoryBytes, MemoryBudget: c.MemoryBudget, MemoryPressure: c.Host.Pressure.String(),
		DiskAvail: c.Host.DiskAvail, UsedVCPUs: c.Used.VCPUs, UsedMemory: c.Used.MemoryBytes, Frozen: s.Engine.Frozen(),
	}
	for _, d := range c.Drivers {
		out.Drivers = append(out.Drivers, types.Driver{Name: d.Name, OS: string(d.OS), Available: d.Available, Reason: d.Reason})
	}
	for _, p := range c.Pools {
		out.WarmPools = append(out.WarmPools, types.WarmPool{Image: p.Image, CPU: p.CPU, MemoryMiB: p.MemoryMiB, Size: p.Size, Ready: p.Ready})
	}
	return out, nil
}

// events streams the event log as Server-Sent Events. Resume with Last-Event-ID (or
// ?since=<seq>); filter with ?type=<prefix> and ?subject=<id>. Events about sandboxes outside
// a restricted key's selector are not delivered.
func (s *Server) events(w http.ResponseWriter, r *http.Request, p *auth.Principal) error {
	flusher, ok := w.(http.Flusher)
	if !ok {
		return fmt.Errorf("streaming unsupported")
	}
	var since int64
	if v := r.Header.Get("Last-Event-ID"); v != "" {
		since, _ = strconv.ParseInt(v, 10, 64)
	} else if v := r.URL.Query().Get("since"); v != "" {
		since, _ = strconv.ParseInt(v, 10, 64)
	}
	typePrefix, subject := r.URL.Query().Get("type"), r.URL.Query().Get("subject")
	visible := func(e state.Event) bool {
		if typePrefix != "" && !strings.HasPrefix(e.Type, typePrefix) {
			return false
		}
		if subject != "" && e.Subject != subject {
			return false
		}
		if len(p.Selector) > 0 {
			if !strings.HasPrefix(e.Subject, "sbx-") {
				return false
			}
			sb, err := s.Engine.Get(e.Subject)
			return err == nil && p.CanAccess(sb.Spec.Labels)
		}
		return true
	}
	// Subscribe before replaying so nothing published in between is lost.
	ch, cancel := s.Bus.Subscribe(1024)
	defer cancel()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	send := func(e state.Event) error {
		if e.Seq <= since || !visible(e) {
			return nil
		}
		since = e.Seq
		b, _ := json.Marshal(toEvent(e))
		_, err := fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", e.Seq, e.Type, b)
		return err
	}
	if n, err := strconv.ParseInt(r.URL.Query().Get("tail"), 10, 64); err == nil && n > 0 && since == 0 {
		since = max(0, s.Bus.LastSeq()-min(n, 1000)) // the newest n events, then live
	}
	if since > 0 || r.URL.Query().Get("replay") == "true" {
		for {
			batch, err := s.Bus.Since(since, 500)
			if err != nil || len(batch) == 0 {
				break
			}
			for _, e := range batch {
				if err := send(e); err != nil {
					return nil
				}
				since = max(since, e.Seq)
			}
		}
	}
	flusher.Flush()
	keepalive := time.NewTicker(15 * time.Second)
	defer keepalive.Stop()
	for {
		select {
		case <-r.Context().Done():
			return nil
		case e, open := <-ch:
			if !open {
				// We fell behind: tell the client to reconnect with Last-Event-ID.
				fmt.Fprintf(w, "event: resync\ndata: {}\n\n")
				flusher.Flush()
				return nil
			}
			if err := send(e); err != nil {
				return nil
			}
			flusher.Flush()
		case <-keepalive.C:
			if _, err := fmt.Fprint(w, ": keepalive\n\n"); err != nil {
				return nil
			}
			flusher.Flush()
		}
	}
}

// metrics exposes Prometheus text-format metrics.
func (s *Server) metrics(w http.ResponseWriter, r *http.Request, _ *auth.Principal) error {
	all, err := s.Engine.List(false)
	if err != nil {
		return err
	}
	byState := map[string]int{}
	for _, sb := range all {
		byState[string(sb.Spec.OS)+"|"+string(sb.State)]++
	}
	c, err := s.Engine.Capacity(r.Context())
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	fmt.Fprintln(w, "# HELP tupac_sandboxes Sandboxes by OS and state.")
	fmt.Fprintln(w, "# TYPE tupac_sandboxes gauge")
	for k, n := range byState {
		os, st, _ := strings.Cut(k, "|")
		fmt.Fprintf(w, "tupac_sandboxes{os=%q,state=%q} %d\n", os, st, n)
	}
	gauges := []struct {
		name, help string
		v          float64
	}{
		{"tupac_macos_slots_total", "macOS VM slots on this host.", float64(c.Slots.Total)},
		{"tupac_macos_slots_used", "macOS VM slots held by TUPAC.", float64(c.Slots.Used)},
		{"tupac_macos_slots_foreign", "macOS VM slots used by other tools.", float64(c.Slots.Foreign)},
		{"tupac_macos_queue_length", "Queued macOS sandboxes.", float64(c.Slots.Queued)},
		{"tupac_host_memory_bytes", "Host memory.", float64(c.Host.MemoryBytes)},
		{"tupac_host_memory_budget_bytes", "Memory schedulable for guests.", float64(c.MemoryBudget)},
		{"tupac_used_memory_bytes", "Guest memory in use.", float64(c.Used.MemoryBytes)},
		{"tupac_used_vcpus", "Guest vCPUs in use.", float64(c.Used.VCPUs)},
		{"tupac_host_memory_pressure", "Kernel memory pressure (1 normal, 2 warning, 4 critical).", float64(c.Host.Pressure)},
		{"tupac_disk_available_bytes", "Free space on the storage root.", float64(c.Host.DiskAvail)},
		{"tupac_uptime_seconds", "Daemon uptime.", time.Since(s.Started).Seconds()},
	}
	frozen := 0.0
	if s.Engine.Frozen() {
		frozen = 1
	}
	gauges = append(gauges, struct {
		name, help string
		v          float64
	}{"tupac_kill_switch_engaged", "1 while the kill switch is engaged.", frozen})
	for _, g := range gauges {
		fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s gauge\n%s %g\n", g.name, g.help, g.name, g.name, g.v)
	}
	return nil
}

func killSwitchOut(st *engine.KillSwitchState) types.KillSwitch {
	if st == nil {
		return types.KillSwitch{}
	}
	return types.KillSwitch{Engaged: true, Mode: st.Mode, EngagedAt: tptr(st.EngagedAt), Affected: st.Affected}
}

func (s *Server) killSwitchGet(w http.ResponseWriter, r *http.Request, _ *auth.Principal) error {
	return writeJSON(w, http.StatusOK, killSwitchOut(s.Engine.KillSwitch()))
}

func (s *Server) killSwitchEngage(w http.ResponseWriter, r *http.Request, p *auth.Principal) error {
	var req types.KillSwitchRequest
	if err := decodeJSON(r, &req); err != nil {
		return err
	}
	s.Bus.Publish("audit.killswitch.engage", "", p.ID(), req)
	st, err := s.Engine.EngageKillSwitch(r.Context(), req.Mode)
	if err != nil {
		return err
	}
	if s.Cluster != nil && r.Header.Get(viaHeader) == "" {
		for node, err := range s.Cluster.KillSwitch(r.Context(), req.Mode) {
			if err != nil {
				s.Log.Error("kill switch not applied on node", "node", node, "err", err)
			}
		}
	}
	return writeJSON(w, http.StatusOK, killSwitchOut(st))
}

func (s *Server) killSwitchRelease(w http.ResponseWriter, r *http.Request, p *auth.Principal) error {
	if s.Engine.KillSwitch() == nil && !s.Engine.Frozen() {
		return &sandbox.Problem{Type: "state/not-engaged", Title: "Kill switch not engaged", Status: 409}
	}
	s.Bus.Publish("audit.killswitch.release", "", p.ID(), nil)
	if err := s.Engine.ReleaseKillSwitch(r.Context()); err != nil {
		return err
	}
	if s.Cluster != nil && r.Header.Get(viaHeader) == "" {
		s.Cluster.KillSwitch(r.Context(), "")
	}
	return writeJSON(w, http.StatusOK, types.KillSwitch{})
}

// Keys

func (s *Server) listKeys(w http.ResponseWriter, r *http.Request, _ *auth.Principal) error {
	keys, err := s.Auth.Store.ListKeys()
	if err != nil {
		return err
	}
	out := []types.APIKey{}
	for _, k := range keys {
		out = append(out, toKey(k))
	}
	return writeJSON(w, http.StatusOK, out)
}

func (s *Server) createKey(w http.ResponseWriter, r *http.Request, p *auth.Principal) error {
	var req types.CreateKeyRequest
	if err := decodeJSON(r, &req); err != nil {
		return err
	}
	scopes, err := auth.ValidateScopes(req.Scopes)
	if err != nil {
		return sandbox.ErrInvalid(err)
	}
	if !p.Covers(scopes, req.Selector) {
		return forbidden("a key cannot grant scopes or access beyond its creator's")
	}
	tok, k, err := s.Auth.Create(auth.CreateRequest{Name: req.Name, Scopes: scopes, Selector: req.Selector, TTL: req.TTL.D()}, p.ID())
	if err != nil {
		return err
	}
	s.Bus.Publish("audit.key.create", k.ID, p.ID(), map[string]any{"name": k.Name, "scopes": k.Scopes})
	out := toKey(k)
	out.Token = tok
	return writeJSON(w, http.StatusCreated, out)
}

func (s *Server) revokeKey(w http.ResponseWriter, r *http.Request, p *auth.Principal) error {
	if err := s.Auth.Store.RevokeKey(r.PathValue("id"), time.Now()); err != nil {
		return err
	}
	s.Bus.Publish("audit.key.revoke", r.PathValue("id"), p.ID(), nil)
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Server) features() []string {
	f := []string{"linux-microvm", "macos-vm", "exec-ws", "exec-ndjson", "files", "snapshots", "events-sse", "idempotency", "dashboard"}
	if s.Cfg.Network.Mode != "nat" {
		f = append(f, "netstack", "egress-policy", "previews", "port-forward", "vnc")
	}
	if s.Cluster != nil {
		f = append(f, "cluster")
	}
	return f
}
