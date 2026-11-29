// Command tupacd is the TUPAC daemon (control plane + compute worker). Phase 2 ships the
// engine and the local CLI; the REST/WebSocket API server lands in Phase 3.
package main

import (
	"fmt"
	"os"

	"github.com/swissmarley/tupac/internal/version"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "version" {
		fmt.Println("tupacd", version.Get().String())
		return
	}
	fmt.Fprintln(os.Stderr, "tupacd: the API server arrives in Phase 3; use the `tupac` CLI (local mode) for now")
	os.Exit(2)
}
