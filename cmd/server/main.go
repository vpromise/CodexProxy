package main

import (
	"os"

	"github.com/router-for-me/CLIProxyAPI/v7/sdk/command"
)

// These symbols are populated by the release linker flags.
var (
	Version           = "dev"
	Commit            = "none"
	BuildDate         = "unknown"
	DefaultConfigPath = ""
)

func main() {
	os.Exit(command.Run(command.Build{Version: Version, Commit: Commit, BuildDate: BuildDate, DefaultConfigPath: DefaultConfigPath}))
}
