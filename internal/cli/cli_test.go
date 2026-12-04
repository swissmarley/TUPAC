package cli

import (
	"archive/tar"
	"bytes"
	"encoding/xml"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/swissmarley/tupac/pkg/types"
)

func tarOf(t *testing.T, entries []tar.Header) *bytes.Buffer {
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	for _, h := range entries {
		h := h
		if h.Typeflag == tar.TypeReg {
			h.Size = int64(len("data"))
		}
		if err := tw.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			tw.Write([]byte("data"))
		}
	}
	tw.Close()
	return &b
}

func TestExtractTarRejectsEscapes(t *testing.T) {
	for name, hdr := range map[string]tar.Header{
		"dotdot":      {Name: "../evil", Typeflag: tar.TypeReg, Mode: 0o644},
		"nested":      {Name: "a/../../evil", Typeflag: tar.TypeReg, Mode: 0o644},
		"abs-symlink": {Name: "link", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"},
		"rel-symlink": {Name: "link", Typeflag: tar.TypeSymlink, Linkname: "../../outside"},
	} {
		dst := filepath.Join(t.TempDir(), "out")
		if err := extractTar(tarOf(t, []tar.Header{hdr}), dst); err == nil {
			t.Errorf("%s: malicious entry accepted", name)
		}
		if _, err := os.Lstat(filepath.Join(filepath.Dir(dst), "evil")); err == nil {
			t.Errorf("%s: file written outside destination", name)
		}
	}
}

func TestTarRoundTrip(t *testing.T) {
	src := t.TempDir()
	os.MkdirAll(filepath.Join(src, "sub"), 0o755)
	os.WriteFile(filepath.Join(src, "sub", "f.txt"), []byte("hello"), 0o600)
	os.Symlink("sub/f.txt", filepath.Join(src, "link"))
	pr, pw := io.Pipe()
	go func() { pw.CloseWithError(writeTar(pw, src)) }()
	dst := filepath.Join(t.TempDir(), "copy")
	if err := extractTar(pr, dst); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dst, "sub", "f.txt")); string(b) != "hello" {
		t.Fatalf("content %q", b)
	}
	if target, _ := os.Readlink(filepath.Join(dst, "link")); target != "sub/f.txt" {
		t.Fatalf("symlink %q", target)
	}
	if fi, _ := os.Stat(filepath.Join(dst, "sub", "f.txt")); fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", fi.Mode())
	}
}

func TestSplitRemote(t *testing.T) {
	cases := []struct {
		in, id, path string
		remote       bool
	}{
		{"sbx-abc:/tmp/x", "sbx-abc", "/tmp/x", true},
		{"web:/", "web", "/", true},
		{"./local:/x", "", "./local:/x", false},
		{"/abs/path", "", "/abs/path", false},
		{"file.txt", "", "file.txt", false},
	}
	for _, c := range cases {
		id, p, r := splitRemote(c.in)
		if id != c.id || p != c.path || r != c.remote {
			t.Errorf("splitRemote(%q) = %q %q %v", c.in, id, p, r)
		}
	}
}

func TestRenderPlistIsValidXML(t *testing.T) {
	b, err := RenderPlist("/usr/local/bin/tupacd", "/Library/Application Support/TUPAC/tupac.toml", "_tupac", "/Volumes/T/tupac/logs/tupacd.log")
	if err != nil {
		t.Fatal(err)
	}
	dec := xml.NewDecoder(bytes.NewReader(b))
	dec.Strict = false
	for {
		if _, err := dec.Token(); err == io.EOF {
			break
		} else if err != nil {
			t.Fatalf("plist is not well-formed XML: %v\n%s", err, b)
		}
	}
	for _, want := range []string{"<string>dev.tupac.tupacd</string>", "<key>UserName</key>", "<string>_tupac</string>", "<key>KeepAlive</key>", "Application Support/TUPAC/tupac.toml"} {
		if !strings.Contains(string(b), want) {
			t.Errorf("plist lacks %q", want)
		}
	}
	nouser, _ := RenderPlist("/x", "/c", "", "/l")
	if strings.Contains(string(nouser), "UserName") {
		t.Error("no UserName without a service account")
	}
}

func TestParseVolume(t *testing.T) {
	for _, c := range []struct {
		in   string
		want types.Mount
		ok   bool
	}{
		{"cache:/cache", types.Mount{Volume: "cache", Target: "/cache"}, true},
		{"/Users/me/src:/src", types.Mount{HostPath: "/Users/me/src", Target: "/src"}, true},
		{"/Users/me/data:/data:ro", types.Mount{HostPath: "/Users/me/data", Target: "/data", ReadOnly: true}, true},
		{"cache:/cache:rw", types.Mount{Volume: "cache", Target: "/cache"}, true},
		{"cache", types.Mount{}, false},
		{"cache:/cache:rx", types.Mount{}, false},
		{":/cache", types.Mount{}, false},
		{"a:/b:ro:x", types.Mount{}, false},
	} {
		got, err := parseVolume(c.in)
		if (err == nil) != c.ok || got != c.want {
			t.Errorf("parseVolume(%q) = %+v, %v", c.in, got, err)
		}
	}
}
