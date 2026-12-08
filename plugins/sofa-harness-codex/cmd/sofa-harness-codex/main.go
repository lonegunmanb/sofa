// Command sofa-harness-codex serves the sofa AgentHarness gRPC contract on top
// of the codex app-server, and doubles as the MCP/hook bridge helper that codex
// spawns for host tools and tool gating.
package main

import (
	"fmt"
	"os"

	"github.com/lonegunmanb/sofa-harness-codex/internal/bridge"
	"github.com/lonegunmanb/sofa-harness-codex/internal/server"
	"github.com/lonegunmanb/sofa/pkg/harnessplugin"
)

func main() {
	invocation, ok, err := bridge.ParseArgs(os.Args[1:])
	if err != nil {
		fmt.Fprintln(os.Stderr, "sofa-harness-codex:", err)
		os.Exit(2)
	}
	if ok {
		if err := bridge.Run(invocation); err != nil {
			// A nonzero exit is deliberate: codex hooks run with
			// onFailure=block so an unreachable host fails closed.
			fmt.Fprintln(os.Stderr, "sofa-harness-codex:", err)
			os.Exit(1)
		}
		return
	}
	harnessplugin.Serve(server.New())
}
