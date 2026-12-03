// Package version exposes build metadata injected via -ldflags.
package version

import "runtime"

// Set at build time: -ldflags "-X github.com/swissmarley/tupac/internal/version.Version=v0.2.0".
var (
	Version = "0.2.0-dev"
	Commit  = "unknown"
	Date    = "unknown"
)

// Info is the structured build information.
type Info struct {
	Version string `json:"version"`
	Commit  string `json:"commit"`
	Date    string `json:"date"`
	Go      string `json:"go"`
	OS      string `json:"os"`
	Arch    string `json:"arch"`
}

// Get returns the current build information.
func Get() Info {
	return Info{
		Version: Version,
		Commit:  Commit,
		Date:    Date,
		Go:      runtime.Version(),
		OS:      runtime.GOOS,
		Arch:    runtime.GOARCH,
	}
}

// String returns a one-line human readable version string.
func (i Info) String() string {
	return i.Version + " (" + i.Commit + ", " + i.OS + "/" + i.Arch + ", " + i.Go + ")"
}
