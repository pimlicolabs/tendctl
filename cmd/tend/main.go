// Command tend declares what is on a Linux host in HCL and keeps it that way.
package main

import (
	"os"

	"github.com/pimlicolabs/tendctl/internal/cli"
)

// version is set at build time by the release workflow.
var version = "dev"

func main() { os.Exit(cli.Run(version)) }
