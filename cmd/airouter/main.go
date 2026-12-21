// Command airouter is the CLI entry point. All subcommand logic lives in
// github.com/mrmhthegreat/airouter/v2/pkg/clicmd — this file just dispatches.
//
// Build a binary from this package and you get the standalone airouter CLI.
// Import the clicmd package from any other Go program and you get the same
// subcommands as Go functions (clicmd.Provider, clicmd.Bootstrap, etc.).
package main

import (
	"fmt"
	"os"
	_ "time/tzdata" // embed the IANA zone database (Windows has none)

	"github.com/mrmhthegreat/airouter/v2/pkg/clicmd"
)

// version is stamped at build time by the Makefile, GoReleaser and the
// Dockerfile:  go build -ldflags "-X main.version=1.2.3" ./cmd/airouter
var version = "dev"

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "version", "-v", "--version":
			fmt.Println("airouter", version)
			return
		}
	}
	startupEnv(os.Args[1:])          // load ./.env (see dotenv.go)
	_ = clicmd.Dispatch(os.Args[1:]) // prints the error and sets the exit code itself
}
