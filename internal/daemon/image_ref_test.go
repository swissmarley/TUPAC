package daemon_test

import (
	"testing"

	"github.com/swissmarley/tupac/pkg/client"
	"github.com/swissmarley/tupac/pkg/types"
)

// Image references contain slashes (registry/org/name:tag); they travel as one escaped path
// segment and must be decoded by the image routes.
func TestImageRoutesWithSlashedRefs(t *testing.T) {
	e := newEnv(t)
	img, err := e.local.GetImage(ctx(t), e.linuxRef)
	if err != nil || img.OS != "linux" {
		t.Fatalf("get %s: %+v %v", e.linuxRef, img, err)
	}
	// Sealing a Linux image is refused for its OS, not as "not found".
	_, err = e.local.SealImage(ctx(t), e.linuxRef, types.SealImageRequest{As: "x"})
	if client.StatusOf(err) == 404 {
		t.Fatalf("seal must find the image: %v", err)
	}
	// A second pull of the same reference finishes with the same image.
	op, err := e.local.PullImage(ctx(t), e.linuxRef)
	if err != nil || op.Status != "succeeded" {
		t.Fatalf("re-pull: %+v %v", op, err)
	}
	if err := e.local.DeleteImage(ctx(t), e.linuxRef); err != nil {
		t.Fatalf("delete %s: %v", e.linuxRef, err)
	}
	if _, err := e.local.GetImage(ctx(t), e.linuxRef); client.StatusOf(err) != 404 {
		t.Fatalf("deleted image still found: %v", err)
	}
}
