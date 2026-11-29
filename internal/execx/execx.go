// Package execx abstracts running host commands so diagnostics and setup steps
// can be unit-tested with canned outputs.
package execx

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// Result is the outcome of a command.
type Result struct {
	Stdout   string
	Stderr   string
	ExitCode int
}

// Runner runs commands.
type Runner interface {
	Run(ctx context.Context, name string, args ...string) (Result, error)
	LookPath(name string) (string, error)
}

// ErrNotFound is returned by fakes when no canned response is registered.
var ErrNotFound = errors.New("execx: command not found")

// OS runs real commands with a default timeout.
type OS struct{ Timeout time.Duration }

// Run executes the command. A non-zero exit is reported in Result.ExitCode with a nil error;
// err is non-nil only if the command could not be started or timed out.
func (o OS) Run(ctx context.Context, name string, args ...string) (Result, error) {
	timeout := o.Timeout
	if timeout == 0 {
		timeout = 30 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	res := Result{Stdout: stdout.String(), Stderr: stderr.String()}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		res.ExitCode = ee.ExitCode()
		if ctx.Err() != nil {
			return res, fmt.Errorf("%s: %w", name, ctx.Err())
		}
		return res, nil
	}
	return res, err
}

// LookPath finds an executable in PATH.
func (OS) LookPath(name string) (string, error) { return exec.LookPath(name) }

// Fake returns canned results keyed by the full command line ("pmset -g custom").
type Fake struct {
	mu        sync.Mutex
	Responses map[string]Result
	Errors    map[string]error
	Paths     map[string]string
	Calls     []string
}

// NewFake creates an empty Fake.
func NewFake() *Fake {
	return &Fake{Responses: map[string]Result{}, Errors: map[string]error{}, Paths: map[string]string{}}
}

// Set registers a canned stdout (exit 0) for a command line.
func (f *Fake) Set(cmdline, stdout string) *Fake {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Responses[cmdline] = Result{Stdout: stdout}
	return f
}

// SetResult registers a full result for a command line.
func (f *Fake) SetResult(cmdline string, r Result) *Fake {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Responses[cmdline] = r
	return f
}

// Run implements Runner.
func (f *Fake) Run(_ context.Context, name string, args ...string) (Result, error) {
	key := strings.TrimSpace(name + " " + strings.Join(args, " "))
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Calls = append(f.Calls, key)
	if err, ok := f.Errors[key]; ok {
		return Result{}, err
	}
	if r, ok := f.Responses[key]; ok {
		return r, nil
	}
	return Result{}, fmt.Errorf("%w: %s", ErrNotFound, key)
}

// LookPath implements Runner.
func (f *Fake) LookPath(name string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if p, ok := f.Paths[name]; ok {
		return p, nil
	}
	return "", fmt.Errorf("%w: %s", ErrNotFound, name)
}
