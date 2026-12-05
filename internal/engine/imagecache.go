package engine

import (
	"sort"
	"strings"
	"time"

	"github.com/swissmarley/tupac/internal/image"
	"github.com/swissmarley/tupac/internal/storage"
)

// The image cache policy (RFC 0001 §10.2): images that no sandbox, snapshot or warm pool
// uses, and that can be pulled again, are removed least recently used first while the image
// cache is larger than images.max_cache_size. Sealed macOS images are made on this Mac and
// cannot be pulled again: the policy never removes them.

// imageGrace protects images pulled or used recently from the automatic policy: a create
// that has just resolved its image is not yet recorded as using it.
const imageGrace = time.Hour

// PrunedImage is an image the cache policy removed.
type PrunedImage struct {
	Digest string   `json:"digest"`
	Refs   []string `json:"refs,omitempty"`
	OS     string   `json:"os"`
	Bytes  uint64   `json:"bytes"`
}

// imageRefs resolves image references the way image.Store.Get does, without reading the
// index for each one.
type imageRefs map[string]string // ref -> digest

func newImageRefs(entries []image.Entry) imageRefs {
	r := imageRefs{}
	for _, e := range entries {
		for _, ref := range e.Refs {
			r[ref] = e.Digest
		}
		r[e.Digest] = e.Digest
	}
	return r
}

func (r imageRefs) digest(ref string) string {
	if d, ok := r[ref]; ok {
		return d
	}
	return r[image.NormalizeRef(ref)]
}

// sameRef reports whether two image references name the same reference.
func sameRef(a, b string) bool {
	return a == b || image.NormalizeRef(a) == image.NormalizeRef(b)
}

// ImageUser names a sandbox, snapshot or warm pool that uses the image reference ref, which
// removing the reference would leave without its image, or returns "".
func (e *Engine) ImageUser(ref string) string {
	if all, err := e.Store.ListSandboxes(false); err == nil {
		for _, sb := range all {
			if sb.Pool == "" && sameRef(sb.Spec.Image, ref) {
				return "sandbox " + sb.ID
			}
		}
	}
	if e.Snapshots != nil {
		if snaps, err := e.Snapshots.ListSnapshots(""); err == nil {
			for _, sn := range snaps {
				if sameRef(sn.Image, ref) {
					return "snapshot " + sn.ID
				}
			}
		}
	}
	if e.PoolKeeps(ref) {
		return "compute.linux.warm_pool (remove its class from the configuration and restart tupacd first)"
	}
	return ""
}

// PoolKeeps reports whether a configured warm-pool class uses the image reference ref.
func (e *Engine) PoolKeeps(ref string) bool {
	for _, c := range e.poolClasses() {
		if sameRef(c.Spec.Image, ref) {
			return true
		}
	}
	return false
}

// usedImages returns the digests of the images in use: those of sandboxes (warm-pool members
// included), snapshots and warm-pool classes.
func (e *Engine) usedImages(refs imageRefs) (map[string]bool, error) {
	used := map[string]bool{}
	mark := func(ref string) {
		if d := refs.digest(ref); d != "" {
			used[d] = true
		}
	}
	all, err := e.Store.ListSandboxes(false)
	if err != nil {
		return nil, err
	}
	for _, sb := range all {
		mark(sb.Spec.Image)
		if sb.ImageDigest != "" {
			used[sb.ImageDigest] = true
		}
	}
	if e.Snapshots != nil {
		snaps, err := e.Snapshots.ListSnapshots("")
		if err != nil {
			return nil, err
		}
		for _, sn := range snaps {
			mark(sn.Image)
		}
	}
	for _, c := range e.poolClasses() {
		mark(c.Spec.Image)
	}
	return used, nil
}

// EnforceImageCache applies the image cache policy: with images.keep_blobs off it drops the
// root file system archives of Linux images that have a disk built, and it removes unused
// images, least recently used first, while the cache is larger than images.max_cache_size
// (0: no limit). Images pulled or used within the last hour stay.
func (e *Engine) EnforceImageCache() ([]PrunedImage, error) {
	if e.Images.DropArchives {
		e.Images.DropBuiltArchives()
	}
	limit := uint64(e.Cfg.Images.MaxCacheSize)
	if limit == 0 {
		return nil, nil
	}
	return e.pruneImages(limit, imageGrace)
}

// PruneImages removes every image that nothing uses and that can be pulled again (tupac
// image prune). Images resolved by a create in the last minute stay.
func (e *Engine) PruneImages() ([]PrunedImage, error) {
	return e.pruneImages(0, time.Minute)
}

func (e *Engine) pruneImages(limit uint64, grace time.Duration) ([]PrunedImage, error) {
	e.imageGC.Lock()
	defer e.imageGC.Unlock()
	entries, err := e.Images.Entries()
	if err != nil {
		return nil, err
	}
	refs := newImageRefs(entries)
	used, err := e.usedImages(refs)
	if err != nil {
		return nil, err
	}
	type candidate struct {
		image.Entry
		bytes uint64
	}
	var total uint64
	var cands []candidate
	now := e.Now()
	for _, en := range entries {
		var b uint64
		if en.Dir != "" {
			b, _ = storage.Allocated(en.Dir)
		}
		total += b
		if used[en.Digest] || !en.Refetchable() || now.Sub(en.LastActive()) < grace {
			continue
		}
		cands = append(cands, candidate{en, b})
	}
	if limit > 0 && total <= limit {
		return nil, nil
	}
	sort.Slice(cands, func(i, j int) bool { return cands[i].LastActive().Before(cands[j].LastActive()) })
	var out []PrunedImage
	for _, c := range cands {
		if limit > 0 && total <= limit {
			break
		}
		if err := e.Images.RemoveDigest(c.Digest, e.Storage); err != nil {
			e.Log.Warn("image cache: remove image", "digest", c.Digest, "err", err)
			continue
		}
		total -= c.bytes
		p := PrunedImage{Digest: c.Digest, Refs: c.Refs, OS: c.OS, Bytes: c.bytes}
		out = append(out, p)
		e.Log.Info("image cache: removed unused image", "refs", strings.Join(c.Refs, ","), "digest", c.Digest,
			"bytes", c.bytes, "lastUsed", c.LastActive())
		e.emit("image.removed", c.Digest, p)
	}
	if limit > 0 && total > limit {
		e.Log.Warn("image cache: still over images.max_cache_size; the remaining images are in use or cannot be pulled again",
			"bytes", total, "limit", limit)
	}
	return out, nil
}
