//go:build darwin

package agent

// maxGroups is NGROUPS on macOS: setgroups(2) fails with EINVAL for more.
const maxGroups = 16
