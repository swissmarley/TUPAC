package agent

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	agentv1 "github.com/swissmarley/tupac/api/gen/agent/v1"
)

// applyMounts mounts the sandbox's directory shares and, if rosettaTag is set, sets up
// Rosetta. Configure runs on every start and wake, so each step leaves what is already in
// place as it is.
func applyMounts(mounts []*agentv1.ShareMount, rosettaTag string) error {
	if err := checkMounts(mounts); err != nil {
		return err
	}
	// Parents first: a share mounted at /a must not hide one mounted at /a/b.
	ordered := slices.Clone(mounts)
	slices.SortFunc(ordered, func(a, b *agentv1.ShareMount) int {
		return strings.Compare(filepath.Clean(a.Target), filepath.Clean(b.Target))
	})
	for _, m := range ordered {
		if err := mountShare(m.Tag, filepath.Clean(m.Target), m.ReadOnly); err != nil {
			return fmt.Errorf("mount share %s at %s: %w", m.Tag, m.Target, err)
		}
	}
	if rosettaTag != "" {
		if err := setupRosetta(rosettaTag); err != nil {
			return fmt.Errorf("set up rosetta: %w", err)
		}
	}
	return nil
}

// checkMounts validates mount requests before anything is mounted.
func checkMounts(mounts []*agentv1.ShareMount) error {
	seen := map[string]bool{}
	for _, m := range mounts {
		if m.Tag == "" || strings.ContainsAny(m.Tag, " \t\n/") {
			return fmt.Errorf("invalid share tag %q", m.Tag)
		}
		t := filepath.Clean(m.Target)
		if !filepath.IsAbs(m.Target) || t == "/" {
			return fmt.Errorf("share %s: target must be an absolute path other than /", m.Tag)
		}
		if seen[t] {
			return fmt.Errorf("share %s: more than one share targets %s", m.Tag, t)
		}
		seen[t] = true
	}
	return nil
}

var errNoRosetta = errors.New("rosetta is only available in linux guests")
