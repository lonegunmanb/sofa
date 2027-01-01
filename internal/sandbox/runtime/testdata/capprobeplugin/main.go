// Command capprobeplugin is the smallest possible AgentHarness plugin. Slice 140's Tier 2
// integration test cross-compiles it for linux, binds it into an isolated-kernel node container and
// asserts a real RSA-4096 TCP GetCapabilities round trip over the published 19500 port.
package main

import (
	"context"

	"github.com/lonegunmanb/sofa/nib/sdk/go"
	harnessv2 "github.com/lonegunmanb/sofa/nib/sdk/go/harnessv2"
)

type capProbeServer struct {
	harnessv2.UnimplementedAgentHarnessServer
}

func (s *capProbeServer) GetCapabilities(_ context.Context, _ *harnessv2.GetCapabilitiesRequest) (*harnessv2.GetCapabilitiesResponse, error) {
	return &harnessv2.GetCapabilitiesResponse{
		HarnessName:            "capprobe",
		HarnessVersion:         "0.1.0",
		ProtocolVersion:        2,
		SupportedProviderTypes: []string{"openai"},
		BuiltinTools: []*harnessv2.BuiltinToolSpec{
			{Name: "bash", Category: harnessv2.ToolCategory_TOOL_CATEGORY_EXEC},
		},
	}, nil
}

func main() {
	sdk.Serve(&capProbeServer{})
}
