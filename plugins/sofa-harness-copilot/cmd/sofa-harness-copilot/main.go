package main

import (
	sdk "github.com/lonegunmanb/nib/sdk/go"
	"github.com/lonegunmanb/sofa-harness-copilot/internal/server"
)

func main() {
	server.EnsureCopilotHome()
	sdk.Serve(server.New())
}
