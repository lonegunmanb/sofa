package runtime

import (
	"context"
	"time"
)

// GenericDinDSpec describes a DinD sidecar attached to a precreated network.
type GenericDinDSpec struct {
	SidecarName         string
	Backend             ContainerBackend
	NetworkName         string
	Image               string
	TLSTempRoot         string
	ClientExportHostDir string
	StartupTimeout      time.Duration
}

// GenericDinDHandle identifies the sidecar and its TLS endpoints and directories.
type GenericDinDHandle struct {
	SidecarName       string
	NetworkName       string
	DockerHost        string
	ClientCertHostDir string
	OuterTLSHostDir   string
	Backend           ContainerBackend
}

// CreateSandboxNetwork creates a network owned by the sandbox caller.
func (*PodmanEngine) CreateSandboxNetwork(context.Context, ContainerBackend, string) error {
	return errGenericSandboxUnimplemented
}

// RemoveSandboxNetwork removes the caller's sandbox network.
func (*PodmanEngine) RemoveSandboxNetwork(context.Context, ContainerBackend, string) error {
	return errGenericSandboxUnimplemented
}

// StartSandboxDinDSidecar starts a TLS sidecar on an existing sandbox network.
func (*PodmanEngine) StartSandboxDinDSidecar(context.Context, GenericDinDSpec) (GenericDinDHandle, error) {
	return GenericDinDHandle{}, errGenericSandboxUnimplemented
}

// StopSandboxDinDSidecar removes the sidecar but leaves its network to the caller.
func (*PodmanEngine) StopSandboxDinDSidecar(context.Context, GenericDinDHandle) error {
	return errGenericSandboxUnimplemented
}
