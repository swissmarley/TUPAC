// Package macos holds files installed into macOS guests when an image is sealed.
package macos

import _ "embed"

// AgentLaunchDaemon is the LaunchDaemon that runs tupac-agent on vsock port 1024.
//
//go:embed dev.tupac.agent.plist
var AgentLaunchDaemon []byte

// AgentInstallPath is where the agent binary is installed in the guest.
const AgentInstallPath = "/usr/local/libexec/tupac-agent"

// LaunchDaemonPath is where the LaunchDaemon plist is installed in the guest.
const LaunchDaemonPath = "/Library/LaunchDaemons/dev.tupac.agent.plist"
