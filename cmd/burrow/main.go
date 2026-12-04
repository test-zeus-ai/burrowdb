// Command burrow is burrowDB: the server (burrow serve) and the client, deploy, MCP and skills CLI.
package main

import (
	"fmt"
	"os"

	"github.com/test-zeus-ai/burrowdb/internal/cli"
)

func main() {
	if err := cli.Execute(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(cli.ExitCode(err))
	}
}
