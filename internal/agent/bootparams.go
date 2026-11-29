package agent

import "strings"

// BootParams are parsed from the kernel command line (tupac.* keys).
type BootParams struct {
	Root      string // block device with the image rootfs (default /dev/vda)
	RootFS    string // filesystem type (default ext4)
	Net       string // "none" | "dhcp" | "static:<ip/cidr>,<gw>,<dns>"
	SandboxID string
	Listen    string // agent listen address (default vsock:1024)
}

// ParseCmdline extracts tupac.* parameters from a kernel command line.
func ParseCmdline(cmdline string) BootParams {
	p := BootParams{Root: "/dev/vda", RootFS: "ext4", Net: "dhcp", Listen: "vsock:1024"}
	for _, f := range strings.Fields(cmdline) {
		k, v, ok := strings.Cut(f, "=")
		if !ok {
			continue
		}
		switch k {
		case "tupac.root":
			p.Root = v
		case "tupac.rootfs":
			p.RootFS = v
		case "tupac.net":
			p.Net = v
		case "tupac.id":
			p.SandboxID = v
		case "tupac.listen":
			p.Listen = v
		}
	}
	return p
}
