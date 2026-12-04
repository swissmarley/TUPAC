//go:build !darwin

package agent

// maxGroups caps the groups passed to setgroups(2); 0 means no cap (Linux takes 65536).
const maxGroups = 0
