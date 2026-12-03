package api

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	agentv1 "github.com/swissmarley/tupac/api/gen/agent/v1"
	"github.com/swissmarley/tupac/internal/auth"
	"github.com/swissmarley/tupac/internal/engine"
	"github.com/swissmarley/tupac/internal/sandbox"
	"github.com/swissmarley/tupac/pkg/types"
)

// sandboxFor loads a sandbox and enforces the caller's label selector. Sandboxes outside
// the selector are reported as not found (no existence oracle).
func (s *Server) sandboxFor(r *http.Request, p *auth.Principal) (*sandbox.Sandbox, error) {
	sb, err := s.Engine.Get(r.PathValue("id"))
	if err != nil {
		return nil, err
	}
	if !p.CanAccess(sb.Spec.Labels) {
		return nil, sandbox.ErrNotFound("sandbox", r.PathValue("id"))
	}
	return sb, nil
}

// waitParams parses ?wait=<state[,state]>&timeout=<duration>.
func waitParams(r *http.Request, def string) ([]sandbox.State, time.Duration, error) {
	w := r.URL.Query().Get("wait")
	if w == "" {
		return nil, 0, nil
	}
	if w == "true" || w == "1" {
		w = def
	}
	var states []sandbox.State
	for _, part := range strings.Split(w, ",") {
		states = append(states, sandbox.State(strings.TrimSpace(part)))
	}
	timeout := 60 * time.Second
	if t := r.URL.Query().Get("timeout"); t != "" {
		d, err := time.ParseDuration(t)
		if err != nil {
			return nil, 0, badRequest("invalid timeout: " + err.Error())
		}
		timeout = d
	}
	if timeout > 10*time.Minute {
		timeout = 10 * time.Minute
	}
	return states, timeout, nil
}

// waitFor blocks until the sandbox reaches one of states (or error/destroyed).
func (s *Server) waitFor(ctx context.Context, id string, states []sandbox.State, timeout time.Duration) (*sandbox.Sandbox, error) {
	if len(states) == 0 {
		return s.Engine.Get(id)
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var cur *sandbox.Sandbox
	err := s.Bus.WaitFor(ctx, 500*time.Millisecond, func() (bool, error) {
		sb, err := s.Engine.Get(id)
		if err != nil {
			return false, err
		}
		cur = sb
		for _, st := range states {
			if sb.State == st {
				return true, nil
			}
		}
		return sb.State == sandbox.Error || sb.State == sandbox.Destroyed, nil
	})
	if errors.Is(err, context.DeadlineExceeded) {
		return cur, nil // the caller gets the current state; not an error
	}
	return cur, err
}

func (s *Server) createSandbox(w http.ResponseWriter, r *http.Request, p *auth.Principal) error {
	var req types.CreateSandboxRequest
	if err := decodeJSON(r, &req); err != nil {
		return err
	}
	if req.Image == "" && (req.Source == nil || req.Source.Snapshot == "") {
		return sandbox.ErrInvalid(errors.New("image or source.snapshot is required"))
	}
	spec := fromCreate(req)
	for _, pv := range spec.Previews {
		if pv.Access == sandbox.AccessPublic && !p.Has(auth.ScopeAdmin) {
			return forbidden("public previews require the admin scope")
		}
	}
	// Restricted keys can only create sandboxes inside their own selector.
	for k, v := range p.Selector {
		if cur, ok := spec.Labels[k]; ok && cur != v {
			return forbidden(fmt.Sprintf("label %s=%s is outside this key's selector", k, cur))
		}
		if spec.Labels == nil {
			spec.Labels = map[string]string{}
		}
		spec.Labels[k] = v
	}
	states, timeout, err := waitParams(r, "running")
	if err != nil {
		return err
	}
	req.Labels = spec.Labels
	if handled, err := s.forwardCreate(w, r, p, req); handled || err != nil {
		return err
	}
	sb, done, err := s.Engine.CreateAsync(r.Context(), spec)
	if err != nil {
		return err
	}
	s.Bus.Publish("audit.sandbox.create", sb.ID, p.ID(), map[string]any{"image": spec.Image})
	status := http.StatusCreated
	if sb.State == sandbox.Queued {
		status = http.StatusAccepted
	}
	if len(states) > 0 {
		select {
		case <-done:
		case <-time.After(timeout):
		case <-r.Context().Done():
			return r.Context().Err()
		}
		if cur, err := s.waitFor(r.Context(), sb.ID, states, timeout); err == nil && cur != nil {
			sb = cur
		}
	}
	w.Header().Set("Location", "/v1/sandboxes/"+sb.ID)
	return writeJSON(w, status, s.withQueue(sb))
}

func (s *Server) withQueue(sb *sandbox.Sandbox) types.Sandbox {
	out := toSandbox(sb)
	if s.NodeID != "" && out.NodeID == engine.NodeID {
		out.NodeID = s.NodeID // this daemon is a cluster worker: report its cluster identity
	}
	if sb.State == sandbox.Queued {
		pos := 0
		all, _ := s.Engine.List(false)
		for _, o := range all {
			if o.State == sandbox.Queued && o.Spec.OS == sb.Spec.OS {
				pos++
				if o.ID == sb.ID {
					break
				}
			}
		}
		out.QueuePosition = pos
	}
	return out
}

func (s *Server) listSandboxes(w http.ResponseWriter, r *http.Request, p *auth.Principal) error {
	q := r.URL.Query()
	all, err := s.Engine.List(q.Get("all") == "true")
	if err != nil {
		return err
	}
	labels := map[string]string{}
	for _, l := range q["label"] {
		k, v, ok := strings.Cut(l, "=")
		if !ok {
			return badRequest("label filter must be key=value")
		}
		labels[k] = v
	}
	var items []types.Sandbox
	for _, sb := range all {
		if p.CanAccess(sb.Spec.Labels) {
			items = append(items, s.withQueue(sb))
		}
	}
	if s.Cluster != nil && r.Header.Get(viaHeader) == "" {
		for _, sb := range s.Cluster.RemoteSandboxes() {
			if p.CanAccess(sb.Labels) && (q.Get("all") == "true" || sb.State != string(sandbox.Destroyed)) {
				items = append(items, sb)
			}
		}
	}
	filtered := items[:0]
	for _, sb := range items {
		if st := q.Get("state"); st != "" && sb.State != st {
			continue
		}
		if os := q.Get("os"); os != "" && sb.OS != os {
			continue
		}
		if n := q.Get("name"); n != "" && sb.Name != n {
			continue
		}
		if node := q.Get("node"); node != "" && sb.NodeID != node {
			continue
		}
		match := true
		for k, v := range labels {
			if sb.Labels[k] != v {
				match = false
			}
		}
		if match {
			filtered = append(filtered, sb)
		}
	}
	items = filtered
	limit := 100
	if l, err := strconv.Atoi(q.Get("limit")); err == nil && l > 0 && l <= 1000 {
		limit = l
	}
	start := 0
	if c := q.Get("cursor"); c != "" {
		b, err := base64.RawURLEncoding.DecodeString(c)
		if err != nil {
			return badRequest("invalid cursor")
		}
		// The cursor is the ID of the last item returned; resume after it.
		for i, it := range items {
			if it.ID == string(b) {
				start = i + 1
			}
		}
	}
	page := types.SandboxList{Items: []types.Sandbox{}}
	if start < len(items) {
		end := min(start+limit, len(items))
		page.Items = items[start:end]
		if end < len(items) {
			page.NextCursor = base64.RawURLEncoding.EncodeToString([]byte(items[end-1].ID))
		}
	}
	return writeJSON(w, http.StatusOK, page)
}

func (s *Server) getSandbox(w http.ResponseWriter, r *http.Request, p *auth.Principal) error {
	sb, err := s.sandboxFor(r, p)
	if err != nil {
		return err
	}
	states, timeout, err := waitParams(r, "running")
	if err != nil {
		return err
	}
	if len(states) > 0 {
		if cur, err := s.waitFor(r.Context(), sb.ID, states, timeout); err == nil && cur != nil {
			sb = cur
		}
	}
	return writeJSON(w, http.StatusOK, s.withQueue(sb))
}

func (s *Server) patchSandbox(w http.ResponseWriter, r *http.Request, p *auth.Principal) error {
	if _, err := s.sandboxFor(r, p); err != nil {
		return err
	}
	var req types.PatchSandboxRequest
	if err := decodeJSON(r, &req); err != nil {
		return err
	}
	for k, v := range req.Labels {
		if sel, ok := p.Selector[k]; ok && v != sel {
			return forbidden("cannot change label " + k + " held by this key's selector")
		}
	}
	sb, err := s.Engine.Mutate(r.PathValue("id"), func(sb *sandbox.Sandbox) error {
		if sb.State == sandbox.Destroyed {
			return sandbox.ErrState(errors.New("sandbox is destroyed"))
		}
		if len(req.Labels) > 0 && sb.Spec.Labels == nil {
			sb.Spec.Labels = map[string]string{}
		}
		for k, v := range req.Labels {
			if v == "" {
				delete(sb.Spec.Labels, k)
			} else {
				sb.Spec.Labels[k] = v
			}
		}
		if lc := req.Lifecycle; lc != nil {
			if lc.TTL != nil {
				sb.Spec.Lifecycle.TTL = lc.TTL.D()
				sb.ExpiresAt = time.Time{}
				if lc.TTL.D() > 0 {
					sb.ExpiresAt = time.Now().UTC().Add(lc.TTL.D())
				}
			}
			if lc.AutoSleepAfter != nil {
				sb.Spec.Lifecycle.AutoSleepAfter = lc.AutoSleepAfter.D()
			}
			if lc.WakeOnRequest != nil {
				v := *lc.WakeOnRequest
				sb.Spec.Lifecycle.WakeOnRequest = &v
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if req.Network != nil && req.Network.Egress != nil {
		if sb, err = s.Engine.UpdateEgress(sb.ID, fromEgress(req.Network.Egress)); err != nil {
			return err
		}
	}
	return writeJSON(w, http.StatusOK, s.withQueue(sb))
}

func (s *Server) deleteSandbox(w http.ResponseWriter, r *http.Request, p *auth.Principal) error {
	sb, err := s.sandboxFor(r, p)
	if err != nil {
		return err
	}
	states, timeout, err := waitParams(r, "destroyed")
	if err != nil {
		return err
	}
	s.Bus.Publish("audit.sandbox.delete", sb.ID, p.ID(), nil)
	done := make(chan error, 1)
	s.Engine.Go(func(ctx context.Context) {
		_, err := s.Engine.Destroy(ctx, sb.ID)
		done <- err
	})
	return s.finishAction(w, r, sb.ID, done, states, timeout)
}

// lifecycle serves start/stop/sleep/wake. Start admits synchronously (so 429s are
// immediate); the VM work itself runs in the background. ?wait=true blocks until done.
func (s *Server) lifecycle(action string) handlerFunc {
	return func(w http.ResponseWriter, r *http.Request, p *auth.Principal) error {
		sb, err := s.sandboxFor(r, p)
		if err != nil {
			return err
		}
		def := map[string]string{"start": "running", "stop": "stopped", "sleep": "sleeping"}[action]
		states, timeout, err := waitParams(r, def)
		if err != nil {
			return err
		}
		var done <-chan error
		switch action {
		case "start":
			if _, done, err = s.Engine.StartAsync(r.Context(), sb.ID); err != nil {
				return err
			}
		case "stop", "sleep":
			if action == "sleep" && sb.State != sandbox.Running {
				return sandbox.ErrState(fmt.Errorf("cannot sleep a sandbox in state %s", sb.State))
			}
			if action == "stop" && !sandbox.CanTransition(sb.State, sandbox.Stopping) && sb.State != sandbox.Stopped && sb.State != sandbox.Sleeping {
				return sandbox.ErrState(fmt.Errorf("cannot stop a sandbox in state %s", sb.State))
			}
			force := r.URL.Query().Get("force") == "true"
			ch := make(chan error, 1)
			s.Engine.Go(func(ctx context.Context) {
				var err error
				if action == "stop" {
					_, err = s.Engine.Stop(ctx, sb.ID, force)
				} else {
					_, err = s.Engine.Sleep(ctx, sb.ID)
				}
				ch <- err
			})
			done = ch
		}
		return s.finishAction(w, r, sb.ID, done, states, timeout)
	}
}

// finishAction responds 202 immediately, or waits for completion when ?wait is set.
func (s *Server) finishAction(w http.ResponseWriter, r *http.Request, id string, done <-chan error, states []sandbox.State, timeout time.Duration) error {
	if len(states) == 0 {
		sb, err := s.Engine.Get(id)
		if err != nil {
			return err
		}
		return writeJSON(w, http.StatusAccepted, s.withQueue(sb))
	}
	select {
	case err := <-done:
		if err != nil {
			return err
		}
	case <-time.After(timeout):
	case <-r.Context().Done():
		return r.Context().Err()
	}
	sb, err := s.waitFor(r.Context(), id, states, time.Second)
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, s.withQueue(sb))
}

func (s *Server) sandboxLogs(w http.ResponseWriter, r *http.Request, p *auth.Principal) error {
	sb, err := s.sandboxFor(r, p)
	if err != nil {
		return err
	}
	path := filepath.Join(s.Engine.Storage.Layout.Sandbox(sb.ID), "console.log")
	if r.URL.Query().Get("source") == "vmm" {
		path = filepath.Join(s.Engine.Cfg.Server.RuntimeDir, sb.ID, "vmm.log")
	}
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return sandbox.ErrNotFound("log", sb.ID)
	}
	if err != nil {
		return err
	}
	defer f.Close()
	if n, err := strconv.ParseInt(r.URL.Query().Get("tail"), 10, 64); err == nil && n > 0 {
		if fi, err := f.Stat(); err == nil && fi.Size() > n {
			_, _ = f.Seek(fi.Size()-n, io.SeekStart)
		}
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if _, err := io.Copy(w, f); err != nil {
		return nil
	}
	if r.URL.Query().Get("follow") != "true" {
		return nil
	}
	flusher, _ := w.(http.Flusher)
	buf := make([]byte, 32*1024)
	for {
		if flusher != nil {
			flusher.Flush()
		}
		select {
		case <-r.Context().Done():
			return nil
		case <-time.After(250 * time.Millisecond):
		}
		for {
			n, err := f.Read(buf)
			if n > 0 {
				if _, werr := w.Write(buf[:n]); werr != nil {
					return nil
				}
			}
			if err != nil {
				break
			}
		}
		if cur, err := s.Engine.Get(sb.ID); err != nil || cur.State == sandbox.Destroyed {
			return nil
		}
	}
}

func (s *Server) sandboxStats(w http.ResponseWriter, r *http.Request, p *auth.Principal) error {
	sb, err := s.sandboxFor(r, p)
	if err != nil {
		return err
	}
	_, ac, err := s.Engine.Agent(sb.ID)
	if err != nil {
		return err
	}
	defer ac.Close()
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	st, err := ac.API.Stats(ctx, &agentv1.Empty{})
	if err != nil {
		return agentErr(err)
	}
	return writeJSON(w, http.StatusOK, types.Stats{Load1: st.Load1, Load5: st.Load5, Load15: st.Load15, MemTotal: st.MemTotal,
		MemAvailable: st.MemAvailable, DiskTotal: st.DiskTotal, DiskFree: st.DiskFree, Processes: st.Processes, UptimeSec: st.UptimeSec})
}
