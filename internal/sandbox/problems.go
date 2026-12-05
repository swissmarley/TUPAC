package sandbox

import (
	"errors"
	"fmt"
	"net/http"
	"time"
)

// ProblemBase is the URI prefix of TUPAC problem types (RFC 9457).
const ProblemBase = "https://tupac.dev/problems/"

// Problem types used across the engine and API.
const (
	ProblemMacOSSlots     = "capacity/macos-slots-exhausted"
	ProblemMemory         = "capacity/memory-exhausted"
	ProblemCPU            = "capacity/cpu-exhausted"
	ProblemStorage        = "storage/insufficient-space"
	ProblemTransition     = "state/invalid-transition"
	ProblemNoCapableNode  = "scheduling/no-capable-node"
	ProblemQueueTimeout   = "scheduling/queue-timeout"
	ProblemInvalidSpec    = "validation/invalid-spec"
	ProblemNotFound       = "resource/not-found"
	ProblemNameTaken      = "resource/name-taken"
	ProblemForeignMacOSVM = "capacity/foreign-macos-vm"
)

// Problem is an error that maps to an RFC 9457 problem+json response.
type Problem struct {
	Type       string         `json:"type"`
	Title      string         `json:"title"`
	Status     int            `json:"status"`
	Detail     string         `json:"detail,omitempty"`
	RetryAfter time.Duration  `json:"-"`
	Extensions map[string]any `json:"-"`
}

func (p *Problem) Error() string {
	if p.Detail != "" {
		return p.Title + ": " + p.Detail
	}
	return p.Title
}

// URI returns the absolute problem type URI.
func (p *Problem) URI() string { return ProblemBase + p.Type }

// AsProblem extracts a *Problem from err.
func AsProblem(err error) (*Problem, bool) {
	var p *Problem
	ok := errors.As(err, &p)
	return p, ok
}

// IsProblem reports whether err is a Problem of the given type.
func IsProblem(err error, typ string) bool {
	p, ok := AsProblem(err)
	return ok && p.Type == typ
}

// SlotsInfo describes macOS slot usage for error payloads and capacity reports.
type SlotsInfo struct {
	Total   int `json:"total"`
	Used    int `json:"used"`
	Foreign int `json:"foreign"`
	Queued  int `json:"queued"`
}

// ErrMacOSSlotsExhausted builds the 429 problem returned when both macOS slots are busy.
func ErrMacOSSlotsExhausted(info SlotsInfo, retryAfter time.Duration) *Problem {
	return &Problem{
		Type:       ProblemMacOSSlots,
		Title:      "macOS VM slots exhausted",
		Status:     http.StatusTooManyRequests,
		Detail:     fmt.Sprintf("this host allows %d concurrent macOS VMs and %d are in use (%d by other tools)", info.Total, info.Used+info.Foreign, info.Foreign),
		RetryAfter: retryAfter,
		Extensions: map[string]any{"slots": info},
	}
}

// ErrCapacity builds a 429 resource-exhaustion problem.
func ErrCapacity(typ, detail string) *Problem {
	title := map[string]string{ProblemMemory: "Insufficient memory", ProblemCPU: "Insufficient CPU"}[typ]
	return &Problem{Type: typ, Title: title, Status: http.StatusTooManyRequests, Detail: detail, RetryAfter: 30 * time.Second}
}

// ErrStorage builds the 507 problem.
func ErrStorage(detail string) *Problem {
	return &Problem{Type: ProblemStorage, Title: "Insufficient storage", Status: http.StatusInsufficientStorage, Detail: detail}
}

// ErrInvalid builds a 422 validation problem.
func ErrInvalid(err error) *Problem {
	return &Problem{Type: ProblemInvalidSpec, Title: "Invalid sandbox spec", Status: http.StatusUnprocessableEntity, Detail: err.Error()}
}

// ErrState builds a 409 state problem.
func ErrState(err error) *Problem {
	return &Problem{Type: ProblemTransition, Title: "Invalid state transition", Status: http.StatusConflict, Detail: err.Error()}
}

// ErrNotFound builds a 404 problem.
func ErrNotFound(kind, id string) *Problem {
	return &Problem{Type: ProblemNotFound, Title: kind + " not found", Status: http.StatusNotFound, Detail: id}
}
