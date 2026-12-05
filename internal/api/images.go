package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/http"
	"net/url"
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
	op := o.op
	if op.Progress != nil {
		p := *op.Progress
		op.Progress = &p
	}
	return op
}

// progress records transfer progress (image.Progress callback).
func (o *operation) progress(done, total int64) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.op.Progress = &types.OperationProgress{DoneBytes: done, TotalBytes: total}
}

// runningOperation returns an operation of kind on target that is still running.
func (s *Server) runningOperation(kind, target string) *operation {
	var found *operation
	s.ops.Range(func(_, v any) bool {
		o := v.(*operation)
		if op := o.snapshot(); op.Kind == kind && op.Target == target && op.Status == "running" {
			found = o
			return false
		}
		return true
	})
	return found
}

// startOperation runs fn in the background and tracks it under /v1/operations/{id}.
func (s *Server) startOperation(kind, target string, fn func(ctx context.Context, o *operation) (any, error)) *operation {
	var b [6]byte
	_, _ = rand.Read(b[:])
	o := &operation{op: types.Operation{ID: "op-" + hex.EncodeToString(b[:]), Kind: kind, Target: target, Status: "running", StartedAt: time.Now().UTC()}}
	s.ops.Store(o.op.ID, o)
	s.Engine.Go(func(ctx context.Context) {
		res, err := fn(ctx, o)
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
	v, ok := s.ops.Load(imageRef(r))
	if !ok {
		return sandbox.ErrNotFound("operation", imageRef(r))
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
	img, err := s.Engine.Images.Get(imageRef(r))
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
	// A second pull of the same reference joins the one in flight instead of downloading
	// the image (tens of GB for macOS) twice.
	if o := s.runningOperation("image.pull", req.Ref); o != nil {
		return s.waitOperation(w, r, o)
	}
	s.Bus.Publish("audit.image.pull", req.Ref, p.ID(), nil)
	o := s.startOperation("image.pull", req.Ref, func(ctx context.Context, o *operation) (any, error) {
		img, err := s.Engine.Images.Pull(ctx, req.Ref, image.PullOptions{Progress: func(done, total int64) { o.progress(done, total) }})
		if err != nil {
			return nil, err
		}
		// The cache grew: apply images.max_cache_size (the new image itself stays).
		if _, err := s.Engine.EnforceImageCache(); err != nil {
			s.Log.Warn("image cache policy", "err", err)
		}
		return toImage(img), nil
	})
	return s.waitOperation(w, r, o)
}

// pruneImages removes every image that nothing uses and that can be pulled again.
func (s *Server) pruneImages(w http.ResponseWriter, r *http.Request, p *auth.Principal) error {
	s.Bus.Publish("audit.image.prune", "", p.ID(), nil)
	removed, err := s.Engine.PruneImages()
	if err != nil {
		return err
	}
	out := types.PruneImagesResponse{Removed: []types.PrunedImage{}}
	for _, i := range removed {
		out.Removed = append(out.Removed, types.PrunedImage{Digest: i.Digest, Refs: i.Refs, OS: i.OS, Bytes: i.Bytes})
		out.FreedBytes += i.Bytes
	}
	return writeJSON(w, http.StatusOK, out)
}

func (s *Server) deleteImage(w http.ResponseWriter, r *http.Request, p *auth.Principal) error {
	img, err := s.Engine.Images.Get(imageRef(r))
	if err != nil {
		return err
	}
	if who := s.Engine.ImageUser(img.Ref); who != "" {
		return &sandbox.Problem{Type: "image/in-use", Title: "Image in use", Status: 409, Detail: "used by " + who}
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
	img, err := s.Engine.Images.Get(imageRef(r))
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
	o := s.startOperation("image.seal", img.Ref, func(ctx context.Context, _ *operation) (any, error) {
		out, err := s.Engine.SealMacOS(ctx, img.Ref, req.As, engine.SealOptions{AgentBinary: agentPath, SSHUser: req.SSHUser, SSHPassword: req.SSHPassword})
		if err != nil {
			return nil, err
		}
		return toImage(out), nil
	})
	return s.waitOperation(w, r, o)
}

// imageRef returns the {id} path parameter of an image route, unescaped: references such as
// ghcr.io/org/name:tag travel as one %2F-encoded path segment and the mux does not decode it.
func imageRef(r *http.Request) string {
	v := r.PathValue("id")
	if u, err := url.PathUnescape(v); err == nil {
		return u
	}
	return v
}
