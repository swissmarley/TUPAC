// Command tupac is the TUPAC command line interface.
package main

import (
	"os"

	"github.com/swissmarley/tupac/internal/cli"
)

func main() { os.Exit(cli.Main()) }
