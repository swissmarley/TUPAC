//go:build !linux

package agent

import (
	"errors"
	"log/slog"
)

// RunInit is only meaningful inside a Linux microVM.
func RunInit(*slog.Logger) error { return errors.New("init: only supported on linux") }

// EmergencyPowerOff is a no-op outside Linux.
func EmergencyPowerOff() {}
