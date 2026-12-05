//go:build !linux && !darwin

package agent

import (
	"errors"
	"net"
	"time"

	agentv1 "github.com/swissmarley/tupac/api/gen/agent/v1"
)

func listenVsock(uint32) (net.Listener, error) { return nil, errors.New("vsock unsupported") }
func bootTime() time.Time                      { return time.Now() }
func osRelease() string                        { return "" }
func kernelRelease() string                    { return "" }
func memTotal() uint64                         { return 0 }
func setHostname(string) error                 { return errors.New("unsupported") }
func systemStats() *agentv1.StatsResponse      { return &agentv1.StatsResponse{} }
func resizeRootFS() (bool, string, error)      { return false, "unsupported", nil }
func powerOff(bool, bool) error                { return errors.New("unsupported") }
func mountShare(string, string, bool) error    { return errors.New("unsupported") }
func setupRosetta(string) error                { return errNoRosetta }
func setClock(time.Time) error                 { return errors.New("unsupported") }
