package engine

import (
	"os/exec"
	"strings"
	"testing"
)

// The diagnostics script is wrapped in sh -c '…' over SSH: it must parse and must not
// contain single quotes.
func TestSealDiagScriptParses(t *testing.T) {
	s := sealDiagScript()
	if strings.Contains(s, "'") {
		t.Fatalf("script contains a single quote: %s", s)
	}
	if out, err := exec.Command("sh", "-n", "-c", s).CombinedOutput(); err != nil {
		t.Fatalf("sh -n: %v: %s", err, out)
	}
}
