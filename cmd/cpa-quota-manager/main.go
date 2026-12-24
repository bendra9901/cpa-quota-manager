// Command cpa-quota-manager manages Claude account quotas for CLIProxyAPI.
package main

import (
	"os"

	"cpa-quota-manager/internal/cli"
)

func main() { os.Exit(cli.Main(os.Args[1:])) }
