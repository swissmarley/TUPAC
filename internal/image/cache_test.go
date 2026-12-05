package image

import (
	"context"
	"errors"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"

	"github.com/swissmarley/tupac/internal/storage"
)

func pushLinux(t *testing.T, host, repo string) string {
	t.Helper()
	img, err := random.Image(2048, 2)
	if err != nil {
		t.Fatal(err)
	}
	img = withPlatform(t, img, "arm64", v1.Config{})
	ref, _ := name.ParseReference(host + "/" + repo)
	if err := remote.Write(ref, img); err != nil {
		t.Fatal(err)
	}
	return ref.String()
}

func archiveExists(img Image) bool {
	_, err := os.Stat(filepath.Join(img.Dir, archiveName))
	return err == nil
}

// With images.keep_blobs off the archive goes once a disk is built, and comes back, by
// digest, when a disk of another size is needed.
func TestDroppedArchiveIsFetchedAgain(t *testing.T) {
	srv := httptest.NewServer(registry.New())
	defer srv.Close()
	u, _ := url.Parse(srv.URL)
	ref := pushLinux(t, u.Host, "test/linux:1")
	s := newStore(t)
	s.DropArchives = true
	ctx := context.Background()
	img, err := s.Pull(ctx, ref, PullOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !archiveExists(img) {
		t.Fatal("the archive is needed until a disk is built")
	}
	if _, err := s.RootFSPath(ctx, img, 1<<30); err != nil {
		t.Fatal(err)
	}
	if archiveExists(img) {
		t.Fatal("the archive must be dropped once a disk is built")
	}
	// The tag moves on: the archive comes back by digest, not by tag.
	pushLinux(t, u.Host, "test/linux:1")
	p, err := s.RootFSPath(ctx, img, 2<<30)
	if err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(p); err != nil || fi.Size() != 2<<30 || archiveExists(img) {
		t.Fatalf("a second size: %v %v, archive kept %v", fi, err, archiveExists(img))
	}
	// Pulling the same digest again finds the image cached.
	if _, err := s.Pull(ctx, u.Host+"/test/linux@"+img.Digest, PullOptions{}); err != nil {
		t.Fatal(err)
	}
	// Without the registry, a new size fails and says why.
	srv.Close()
	if _, err := s.RootFSPath(ctx, img, 3<<30); err == nil || !strings.Contains(err.Error(), "keep_blobs") {
		t.Fatalf("a new size without the registry: %v", err)
	}
	// Sizes already built need no archive.
	if _, err := s.RootFSPath(ctx, img, 1<<30); err != nil {
		t.Fatal(err)
	}
}

// Archives of images pulled while images.keep_blobs was on are dropped once it is off.
func TestDropBuiltArchives(t *testing.T) {
	host := localRegistry(t)
	s := newStore(t)
	ctx := context.Background()
	built, err := s.Pull(ctx, pushLinux(t, host, "a/built:1"), PullOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.RootFSPath(ctx, built, 1<<30); err != nil {
		t.Fatal(err)
	}
	fresh, err := s.Pull(ctx, pushLinux(t, host, "a/fresh:1"), PullOptions{})
	if err != nil {
		t.Fatal(err)
	}
	s.DropBuiltArchives()
	if archiveExists(built) || !archiveExists(fresh) {
		t.Fatalf("built %v, fresh %v: only archives with a disk built go", archiveExists(built), archiveExists(fresh))
	}
}

func TestEntriesTouchAndRemoveDigest(t *testing.T) {
	host := localRegistry(t)
	s := newStore(t)
	ctx := context.Background()
	ref := pushLinux(t, host, "b/img:1")
	img, err := s.Pull(ctx, ref, PullOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Pull(ctx, ref, PullOptions{}); err != nil { // a second ref form, same digest
		t.Fatal(err)
	}
	alias := strings.Replace(ref, ":1", ":stable", 1)
	if err := s.put(alias, img); err != nil {
		t.Fatal(err)
	}
	when := time.Now().Add(time.Minute).UTC()
	if err := s.Touch(img.Digest, when); err != nil {
		t.Fatal(err)
	}
	entries, err := s.Entries()
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || len(entries[0].Refs) != 2 || !entries[0].LastUsed.Equal(when) || !entries[0].LastActive().Equal(when) {
		t.Fatalf("entries: %+v", entries)
	}
	if !entries[0].Refetchable() {
		t.Fatal("a pulled Linux image can be pulled again")
	}
	if err := s.RemoveDigest(img.Digest, storage.NewManager(filepath.Dir(s.Layout.Root))); err != nil {
		t.Fatal(err)
	}
	for _, r := range []string{ref, alias} {
		if _, err := s.Get(r); !errors.Is(err, ErrNotFound) {
			t.Fatalf("%s after RemoveDigest: %v", r, err)
		}
	}
	if _, err := os.Stat(img.Dir); !os.IsNotExist(err) {
		t.Fatal("the image directory must go to the trash")
	}
	sealed := Image{OS: MacOS, MacOS: &MacOSMeta{Source: "tart-oci+sealed"}}
	if sealed.Refetchable() {
		t.Fatal("a sealed image cannot be pulled again")
	}
}
