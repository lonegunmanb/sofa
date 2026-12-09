// Command capprobeplugin is the smallest possible AgentHarness plugin. Slice 140's Tier 2
// integration test cross-compiles it for linux, binds it into an isolated-kernel node container and
// asserts a real RSA-4096 TCP GetCapabilities round trip over the published 19500 port.
package main

import (
	"context"

	"github.com/lonegunmanb/sofa/pkg/harnessplugin"
	harnessv1 "github.com/lonegunmanb/sofa/pkg/harnessplugin/v1"
)

type capProbeServer struct {
	harnessv1.UnimplementedAgentHarnessServer
}

func (s *capProbeServer) GetCapabilities(_ context.Context, _ *harnessv1.GetCapabilitiesRequest) (*harnessv1.GetCapabilitiesResponse, error) {
	return &harnessv1.GetCapabilitiesResponse{
		HarnessName:            "capprobe",
		HarnessVersion:         "0.1.0",
		ProtocolVersion:        1,
		SupportedProviderTypes: []string{"openai"},
	}, nil
}

func main() {
	harnessplugin.Serve(&capProbeServer{})
}
