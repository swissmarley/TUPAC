package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/swissmarley/tupac/internal/auth"
	"github.com/swissmarley/tupac/internal/engine"
	"github.com/swissmarley/tupac/internal/image"
	"github.com/swissmarley/tupac/internal/sandbox"
	"github.com/swissmarley/tupac/pkg/types"
)

type operation struct {
	mu sync.Mutex
	op types.Operation
}

func (o *operation) snapshot() types.Operation {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.op
}

// startOperation runs fn in the background and tracks it under /v1/operations/{id}.
func (s *Server) startOperation(kind, target string, fn func(ctx context.Context) (any, error)) *operation {
	var b [6]byte
	_, _ = rand.Read(b[:])
	o := &operation{op: types.Operation{ID: "op-" + hex.EncodeToString(b[:]), Kind: kind, Target: target, Status: "running"}}
	s.ops.Store(o.op.ID, o)
	s.Engine.Go(func(ctx context.Context) {
		res, err := fn(ctx)
		o.mu.Lock()
		if err != nil {
			o.op.Status, o.op.Error = "failed", err.Error()
		} else {
			o.op.Status, o.op.Result = "succeeded", res
		}
		final := o.op
		o.mu.Unlock()
		s.Bus.Publish(kind+"."+final.Status, target, "", final)
		// Keep finished operations around for an hour.
		time.AfterFunc(time.Hour, func() { s.ops.Delete(final.ID) })
	})
	return o
}

func (s *Server) getOperation(w http.ResponseWriter, r *http.Request, p *auth.Principal) error {
	v, ok := s.ops.Load(r.PathValue("id"))
	if !ok {
		return sandbox.ErrNotFound("operation", r.PathValue("id"))
	}
	return writeJSON(w, http.StatusOK, v.(*operation).snapshot())
}

// waitOperation honours ?wait=true on async operations.
func (s *Server) waitOperation(w http.ResponseWriter, r *http.Request, o *operation) error {
	if r.URL.Query().Get("wait") != "true" {
		w.Header().Set("Location", "/v1/operations/"+o.op.ID)
		return writeJSON(w, http.StatusAccepted, o.snapshot())
	}
	timeout := 30 * time.Minute
	if t, err := time.ParseDuration(r.URL.Query().Get("timeout")); err == nil {
		timeout = t
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()
	for {
		op := o.snapshot()
		if op.Status != "running" {
			if op.Status == "failed" {
				return &sandbox.Problem{Type: "operation/failed", Title: op.Kind + " failed", Status: 422, Detail: op.Error}
			}
			return writeJSON(w, http.StatusOK, op)
		}
		select {
		case <-ctx.Done():
			return writeJSON(w, http.StatusAccepted, op)
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func (s *Server) listImages(w http.ResponseWriter, r *http.Request, p *auth.Principal) error {
	list, err := s.Engine.Images.List()
	if err != nil {
		return err
	}
	out := []types.Image{}
	for _, i := range list {
		out = append(out, toImage(i))
	}
	return writeJSON(w, http.StatusOK, out)
}

func (s *Server) getImage(w http.ResponseWriter, r *http.Request, p *auth.Principal) error {
	img, err := s.Engine.Images.Get(r.PathValue("id"))
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, toImage(img))
}

func (s *Server) pullImage(w http.ResponseWriter, r *http.Request, p *auth.Principal) error {
	var req types.PullImageRequest
	if err := decodeJSON(r, &req); err != nil {
		return err
	}
	if strings.TrimSpace(req.Ref) == "" {
		return badRequest("ref is required")
	}
	s.Bus.Publish("audit.image.pull", req.Ref, p.ID(), nil)
	o := s.startOperation("image.pull", req.Ref, func(ctx context.Context) (any, error) {
		img, err := s.Engine.Images.Pull(ctx, req.Ref, image.PullOptions{})
		if err != nil {
			return nil, err
		}
		return toImage(img), nil
	})
	return s.waitOperation(w, r, o)
}

func (s *Server) deleteImage(w http.ResponseWriter, r *http.Request, p *auth.Principal) error {
	img, err := s.Engine.Images.Get(r.PathValue("id"))
	if err != nil {
		return err
	}
	list, err := s.Engine.List(false)
	if err != nil {
		return err
	}
	for _, sb := range list {
		if sb.Spec.Image == img.Ref {
			return &sandbox.Problem{Type: "image/in-use", Title: "Image in use", Status: 409, Detail: "used by sandbox " + sb.ID}
		}
	}
	if err := s.Engine.Images.Remove(img.Ref, s.Engine.Storage); err != nil {
		if errors.Is(err, image.ErrNotFound) {
			return sandbox.ErrNotFound("image", img.Ref)
		}
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Server) sealImage(w http.ResponseWriter, r *http.Request, p *auth.Principal) error {
	img, err := s.Engine.Images.Get(r.PathValue("id"))
	if err != nil {
		return err
	}
	var req types.SealImageRequest
	if err := decodeJSON(r, &req); err != nil {
		return err
	}
	if req.As == "" {
		return badRequest("as is required")
	}
	agentPath := s.Cfg.Guest.DarwinAgent
	o := s.startOperation("image.seal", img.Ref, func(ctx context.Context) (any, error) {
		out, err := s.Engine.SealMacOS(ctx, img.Ref, req.As, engine.SealOptions{AgentBinary: agentPath, SSHUser: req.SSHUser, SSHPassword: req.SSHPassword})
		if err != nil {
			return nil, err
		}
		return toImage(out), nil
	})
	return s.waitOperation(w, r, o)
}
