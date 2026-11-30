package api

import (
	"net/http"

	"github.com/swissmarley/tupac/internal/auth"
	"github.com/swissmarley/tupac/internal/engine"
	"github.com/swissmarley/tupac/internal/sandbox"
	"github.com/swissmarley/tupac/pkg/types"
)

func (s *Server) createSnapshot(w http.ResponseWriter, r *http.Request, p *auth.Principal) error {
	sb, err := s.sandboxFor(r, p)
	if err != nil {
		return err
	}
	var req types.SnapshotRequest
	if r.ContentLength != 0 {
		if err := decodeJSON(r, &req); err != nil {
			return err
		}
	}
	snap, err := s.Engine.Snapshot(r.Context(), sb.ID, engine.SnapshotOptions{Name: req.Name, IncludeMemory: req.IncludeMemory})
	if err != nil {
		return err
	}
	s.Bus.Publish("audit.snapshot.create", snap.ID, p.ID(), map[string]any{"sandboxId": sb.ID})
	return writeJSON(w, http.StatusCreated, toSnapshot(snap))
}

func (s *Server) restoreSnapshot(w http.ResponseWriter, r *http.Request, p *auth.Principal) error {
	sb, err := s.sandboxFor(r, p)
	if err != nil {
		return err
	}
	var req types.RestoreRequest
	if err := decodeJSON(r, &req); err != nil {
		return err
	}
	if req.SnapshotID == "" {
		return badRequest("snapshotId is required")
	}
	out, err := s.Engine.Restore(r.Context(), sb.ID, req.SnapshotID, engine.RestoreOptions{Start: req.Start})
	if err != nil {
		return err
	}
	s.Bus.Publish("audit.snapshot.restore", req.SnapshotID, p.ID(), map[string]any{"sandboxId": sb.ID})
	return writeJSON(w, http.StatusOK, s.withQueue(out))
}

// snapshotVisible applies the caller's selector through the snapshot's sandbox (if it
// still exists; snapshots of destroyed sandboxes are visible to unrestricted keys only).
func (s *Server) snapshotVisible(p *auth.Principal, sn *sandbox.Snapshot) bool {
	if len(p.Selector) == 0 {
		return true
	}
	sb, err := s.Engine.Get(sn.SandboxID)
	return err == nil && p.CanAccess(sb.Spec.Labels)
}

func (s *Server) listSnapshots(w http.ResponseWriter, r *http.Request, p *auth.Principal) error {
	list, err := s.Engine.ListSnapshots(r.URL.Query().Get("sandbox"))
	if err != nil {
		return err
	}
	out := []types.Snapshot{}
	for _, sn := range list {
		if s.snapshotVisible(p, sn) {
			out = append(out, toSnapshot(sn))
		}
	}
	if s.Cluster != nil && r.Header.Get(viaHeader) == "" && len(p.Selector) == 0 {
		want := r.URL.Query().Get("sandbox")
		for _, sn := range s.Cluster.RemoteSnapshots() {
			if want == "" || sn.SandboxID == want {
				out = append(out, sn)
			}
		}
	}
	return writeJSON(w, http.StatusOK, out)
}

func (s *Server) getSnapshot(w http.ResponseWriter, r *http.Request, p *auth.Principal) error {
	sn, err := s.Engine.GetSnapshot(r.PathValue("id"))
	if err != nil {
		return err
	}
	if !s.snapshotVisible(p, sn) {
		return sandbox.ErrNotFound("snapshot", sn.ID)
	}
	return writeJSON(w, http.StatusOK, toSnapshot(sn))
}

func (s *Server) deleteSnapshot(w http.ResponseWriter, r *http.Request, p *auth.Principal) error {
	sn, err := s.Engine.GetSnapshot(r.PathValue("id"))
	if err != nil {
		return err
	}
	if !s.snapshotVisible(p, sn) {
		return sandbox.ErrNotFound("snapshot", sn.ID)
	}
	if err := s.Engine.DeleteSnapshot(sn.ID); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}
