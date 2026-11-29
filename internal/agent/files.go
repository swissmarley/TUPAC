package agent

import (
	"context"
	"errors"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"syscall"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	agentv1 "github.com/swissmarley/tupac/api/gen/agent/v1"
)

const (
	maxListEntries = 10000
	fileChunk      = 256 * 1024
)

func cleanAbs(p string) (string, error) {
	if p == "" || !filepath.IsAbs(p) {
		return "", status.Errorf(codes.InvalidArgument, "path must be absolute: %q", p)
	}
	return filepath.Clean(p), nil
}

func fileInfo(path string, fi os.FileInfo) *agentv1.FileInfo {
	out := &agentv1.FileInfo{
		Name:      fi.Name(),
		Path:      path,
		Size:      fi.Size(),
		Mode:      uint32(fi.Mode()),
		MtimeUnix: fi.ModTime().Unix(),
		IsDir:     fi.IsDir(),
		IsSymlink: fi.Mode()&os.ModeSymlink != 0,
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		out.Uid, out.Gid = st.Uid, st.Gid
	}
	if out.IsSymlink {
		if t, err := os.Readlink(path); err == nil {
			out.LinkTarget = t
		}
	}
	return out
}

// Stat implements agentv1.AgentServer (does not follow a final symlink).
func (s *Server) Stat(_ context.Context, req *agentv1.PathRequest) (*agentv1.FileInfo, error) {
	p, err := cleanAbs(req.Path)
	if err != nil {
		return nil, err
	}
	fi, err := os.Lstat(p)
	if err != nil {
		return nil, toStatus(err)
	}
	return fileInfo(p, fi), nil
}

// ListDir implements agentv1.AgentServer.
func (s *Server) ListDir(_ context.Context, req *agentv1.PathRequest) (*agentv1.ListDirResponse, error) {
	p, err := cleanAbs(req.Path)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, toStatus(err)
	}
	defer f.Close()
	entries, err := f.ReadDir(maxListEntries + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, toStatus(err)
	}
	resp := &agentv1.ListDirResponse{}
	if len(entries) > maxListEntries {
		entries = entries[:maxListEntries]
		resp.Truncated = true
	}
	for _, e := range entries {
		fi, err := e.Info()
		if err != nil {
			continue
		}
		resp.Entries = append(resp.Entries, fileInfo(filepath.Join(p, e.Name()), fi))
	}
	return resp, nil
}

// ReadFile implements agentv1.AgentServer.
func (s *Server) ReadFile(req *agentv1.ReadFileRequest, stream agentv1.Agent_ReadFileServer) error {
	p, err := cleanAbs(req.Path)
	if err != nil {
		return err
	}
	f, err := os.Open(p)
	if err != nil {
		return toStatus(err)
	}
	defer f.Close()
	if fi, err := f.Stat(); err == nil && fi.IsDir() {
		return status.Errorf(codes.InvalidArgument, "%s is a directory", p)
	}
	if req.Offset > 0 {
		if _, err := f.Seek(req.Offset, io.SeekStart); err != nil {
			return toStatus(err)
		}
	}
	var r io.Reader = f
	if req.Length > 0 {
		r = io.LimitReader(f, req.Length)
	}
	buf := make([]byte, fileChunk)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			if serr := stream.Send(&agentv1.Chunk{Data: buf[:n]}); serr != nil {
				return serr
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return toStatus(err)
		}
	}
}

// WriteFile implements agentv1.AgentServer. The write is atomic: data goes to a temp file
// in the target directory which is renamed into place on success.
func (s *Server) WriteFile(stream agentv1.Agent_WriteFileServer) error {
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	h := first.GetHeader()
	if h == nil {
		return status.Error(codes.InvalidArgument, "first message must be header")
	}
	p, err := cleanAbs(h.Path)
	if err != nil {
		return err
	}
	mode := os.FileMode(h.Mode).Perm()
	if mode == 0 {
		mode = 0o644
	}
	dir := filepath.Dir(p)
	if h.Mkdirs {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return toStatus(err)
		}
	}
	if !h.Overwrite {
		if _, err := os.Lstat(p); err == nil {
			return status.Errorf(codes.AlreadyExists, "%s exists", p)
		}
	}
	tmp, err := os.CreateTemp(dir, ".tupac-upload-*")
	if err != nil {
		return toStatus(err)
	}
	tmpName := tmp.Name()
	ok := false
	defer func() {
		if !ok {
			tmp.Close()
			os.Remove(tmpName)
		}
	}()
	var written int64
	for {
		m, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		d := m.GetData()
		n, err := tmp.Write(d)
		written += int64(n)
		if err != nil {
			return toStatus(err)
		}
	}
	if err := tmp.Chmod(mode); err != nil {
		return toStatus(err)
	}
	if h.Owner != "" {
		u, err := user.Lookup(h.Owner)
		if err != nil {
			return status.Errorf(codes.InvalidArgument, "owner %q: %v", h.Owner, err)
		}
		uid, _ := strconv.Atoi(u.Uid)
		gid, _ := strconv.Atoi(u.Gid)
		if err := tmp.Chown(uid, gid); err != nil {
			return toStatus(err)
		}
	}
	if err := tmp.Sync(); err != nil {
		return toStatus(err)
	}
	if err := tmp.Close(); err != nil {
		return toStatus(err)
	}
	if err := os.Rename(tmpName, p); err != nil {
		return toStatus(err)
	}
	ok = true
	return stream.SendAndClose(&agentv1.WriteFileResponse{BytesWritten: written})
}

// Mkdir implements agentv1.AgentServer.
func (s *Server) Mkdir(_ context.Context, req *agentv1.MkdirRequest) (*agentv1.Empty, error) {
	p, err := cleanAbs(req.Path)
	if err != nil {
		return nil, err
	}
	mode := os.FileMode(req.Mode).Perm()
	if mode == 0 {
		mode = 0o755
	}
	if req.Parents {
		err = os.MkdirAll(p, mode)
	} else {
		err = os.Mkdir(p, mode)
	}
	return &agentv1.Empty{}, toStatus(err)
}

// Remove implements agentv1.AgentServer.
func (s *Server) Remove(_ context.Context, req *agentv1.RemoveRequest) (*agentv1.Empty, error) {
	p, err := cleanAbs(req.Path)
	if err != nil {
		return nil, err
	}
	if p == "/" {
		return nil, status.Error(codes.PermissionDenied, "refusing to remove /")
	}
	if req.Recursive {
		if _, err := os.Lstat(p); err != nil {
			return nil, toStatus(err)
		}
		err = os.RemoveAll(p)
	} else {
		err = os.Remove(p)
	}
	return &agentv1.Empty{}, toStatus(err)
}

// Rename implements agentv1.AgentServer.
func (s *Server) Rename(_ context.Context, req *agentv1.RenameRequest) (*agentv1.Empty, error) {
	from, err := cleanAbs(req.From)
	if err != nil {
		return nil, err
	}
	to, err := cleanAbs(req.To)
	if err != nil {
		return nil, err
	}
	if !req.Overwrite {
		if _, err := os.Lstat(to); err == nil {
			return nil, status.Errorf(codes.AlreadyExists, "%s exists", to)
		}
	}
	return &agentv1.Empty{}, toStatus(os.Rename(from, to))
}
