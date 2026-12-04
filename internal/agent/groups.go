package agent

// supplementaryGroups orders the groups a command runs with for setgroups(2): the primary
// group first, then the groups that matter most on macOS (admin, staff, everyone,
// localaccounts), then the rest in their original order, without duplicates and capped at max
// (0: no cap). macOS takes at most 16 groups and fails the exec with EINVAL beyond that, while
// an admin account there usually belongs to more.
func supplementaryGroups(primary uint32, gids []uint32, max int) []uint32 {
	in := make(map[uint32]bool, len(gids))
	for _, g := range gids {
		in[g] = true
	}
	out := []uint32{primary}
	seen := map[uint32]bool{primary: true}
	add := func(g uint32) {
		if !seen[g] && (max <= 0 || len(out) < max) {
			seen[g] = true
			out = append(out, g)
		}
	}
	for _, g := range []uint32{80, 20, 12, 61} {
		if in[g] {
			add(g)
		}
	}
	for _, g := range gids {
		add(g)
	}
	return out
}
