package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"path"
	"strconv"
	"strings"

	agentv1 "github.com/swissmarley/tupac/api/gen/agent/v1"
	"github.com/swissmarley/tupac/internal/agentclient"
	"github.com/swissmarley/tupac/internal/auth"
	"github.com/swissmarley/tupac/internal/sandbox"
	"github.com/swissmarley/tupac/pkg/types"
)

func guestPath(r *http.Request) (string, error) {
	p := r.URL.Query().Get("path")
	if p == "" || !strings.HasPrefix(p, "/") {
		return "", badRequest("path query parameter must be an absolute guest path")
	}
	return path.Clean(p), nil
}

func readFileFrom(ctx context.Context, ac *agentclient.Client, p string, offset int64, w io.Writer) (int64, error) {
	st, err := ac.API.ReadFile(ctx, &agentv1.ReadFileRequest{Path: p, Offset: offset})
	if err != nil {
		return 0, err
	}
	var n int64
	for {
		ch, err := st.Recv()
		if errors.Is(err, io.EOF) {
			return n, nil
		}
		if err != nil {
			return n, err
		}
		m, err := w.Write(ch.Data)
		n += int64(m)
		if err != nil {
			return n, err
		}
	}
}

// getFiles downloads a file, lists a directory (JSON), or streams a directory as a tar
// archive (Accept: application/x-tar; requires tar in the guest).
func (s *Server) getFiles(w http.ResponseWriter, r *http.Request, p *auth.Principal) error {
	gp, err := guestPath(r)
	if err != nil {
		return err
	}
	_, ac, err := s.agentFor(r, p)
	if err != nil {
		return err
	}
	defer ac.Close()
	fi, err := ac.API.Stat(r.Context(), &agentv1.PathRequest{Path: gp})
	if err != nil {
		return agentErr(err)
	}
	if r.URL.Query().Get("stat") == "true" {
		return writeJSON(w, http.StatusOK, toFileInfo(fi))
	}
	if fi.IsDir {
		if strings.Contains(r.Header.Get("Accept"), "application/x-tar") {
			w.Header().Set("Content-Type", "application/x-tar")
			w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename=%q`, path.Base(gp)+".tar"))
			es, err := ac.Stream(r.Context(), agentclient.ExecRequest{Argv: []string{"tar", "-C", gp, "-cf", "-", "."}}, w, io.Discard)
			if err != nil {
				return agentErr(err)
			}
			if es.Code != 0 {
				s.Log.Warn("tar exited non-zero", "path", gp, "code", es.Code)
			}
			return nil
		}
		ls, err := ac.API.ListDir(r.Context(), &agentv1.PathRequest{Path: gp})
		if err != nil {
			return agentErr(err)
		}
		out := types.DirListing{Path: gp, Entries: []types.FileInfo{}, Truncated: ls.Truncated}
		for _, e := range ls.Entries {
			out.Entries = append(out.Entries, toFileInfo(e))
		}
		return writeJSON(w, http.StatusOK, out)
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(fi.Size, 10))
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename=%q`, path.Base(gp)))
	if _, err := readFileFrom(r.Context(), ac, gp, 0, w); err != nil {
		s.Log.Warn("file download interrupted", "path", gp, "err", err)
	}
	return nil
}

// putFiles uploads: a raw body writes one file; application/x-tar extracts into the
// directory at path; multipart/form-data writes each file part into the directory.
func (s *Server) putFiles(w http.ResponseWriter, r *http.Request, p *auth.Principal) error {
	gp, err := guestPath(r)
	if err != nil {
		return err
	}
	q := r.URL.Query()
	mode := uint64(0o644)
	if m := q.Get("mode"); m != "" {
		if mode, err = strconv.ParseUint(m, 8, 32); err != nil || mode > 0o7777 {
			return badRequest("mode must be octal, e.g. 0644")
		}
	}
	overwrite := q.Get("overwrite") != "false"
	_, ac, err := s.agentFor(r, p)
	if err != nil {
		return err
	}
	defer ac.Close()
	ct, params, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	switch ct {
	case "application/x-tar":
		script := `mkdir -p "$TUPAC_DST" && tar -C "$TUPAC_DST" -xf -`
		res, err := ac.Run(r.Context(), agentclient.ExecRequest{Argv: []string{"/bin/sh", "-c", script}, Env: map[string]string{"TUPAC_DST": gp}, Stdin: r.Body}, 1<<16)
		if err != nil {
			return agentErr(err)
		}
		if res.ExitCode != 0 {
			return &sandbox.Problem{Type: "files/extract-failed", Title: "tar extraction failed", Status: 422, Detail: strings.TrimSpace(string(res.Stderr))}
		}
		return writeJSON(w, http.StatusCreated, map[string]any{"path": gp, "extracted": true})
	case "multipart/form-data":
		mr, err := r.MultipartReader()
		if err != nil {
			return badRequest(err.Error())
		}
		_ = params
		var written []types.FileInfo
		for {
			part, err := mr.NextPart()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return badRequest(err.Error())
			}
			name := path.Base(part.FileName())
			if part.FileName() == "" || name == "." || name == "/" || name == ".." {
				continue
			}
			dst := path.Join(gp, name)
			n, err := ac.WriteFile(r.Context(), dst, uint32(mode), true, overwrite, part)
			if err != nil {
				return agentErr(err)
			}
			written = append(written, types.FileInfo{Name: name, Path: dst, Size: n, Mode: fmt.Sprintf("%04o", mode)})
		}
		return writeJSON(w, http.StatusCreated, map[string]any{"files": written})
	default:
		n, err := ac.WriteFile(r.Context(), gp, uint32(mode), true, overwrite, r.Body)
		if err != nil {
			return agentErr(err)
		}
		return writeJSON(w, http.StatusCreated, types.FileInfo{Name: path.Base(gp), Path: gp, Size: n, Mode: fmt.Sprintf("%04o", mode)})
	}
}

func (s *Server) deleteFiles(w http.ResponseWriter, r *http.Request, p *auth.Principal) error {
	gp, err := guestPath(r)
	if err != nil {
		return err
	}
	_, ac, err := s.agentFor(r, p)
	if err != nil {
		return err
	}
	defer ac.Close()
	if _, err := ac.API.Remove(r.Context(), &agentv1.RemoveRequest{Path: gp, Recursive: r.URL.Query().Get("recursive") == "true"}); err != nil {
		return agentErr(err)
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Server) mkdir(w http.ResponseWriter, r *http.Request, p *auth.Principal) error {
	var req types.MkdirRequest
	if err := decodeJSON(r, &req); err != nil {
		return err
	}
	mode := uint64(0o755)
	if req.Mode != "" {
		var err error
		if mode, err = strconv.ParseUint(req.Mode, 8, 32); err != nil {
			return badRequest("mode must be octal")
		}
	}
	_, ac, err := s.agentFor(r, p)
	if err != nil {
		return err
	}
	defer ac.Close()
	if _, err := ac.API.Mkdir(r.Context(), &agentv1.MkdirRequest{Path: req.Path, Mode: uint32(mode), Parents: req.Parents}); err != nil {
		return agentErr(err)
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Server) move(w http.ResponseWriter, r *http.Request, p *auth.Principal) error {
	var req types.MoveRequest
	if err := decodeJSON(r, &req); err != nil {
		return err
	}
	_, ac, err := s.agentFor(r, p)
	if err != nil {
		return err
	}
	defer ac.Close()
	if _, err := ac.API.Rename(r.Context(), &agentv1.RenameRequest{From: req.From, To: req.To, Overwrite: req.Overwrite}); err != nil {
		return agentErr(err)
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}
