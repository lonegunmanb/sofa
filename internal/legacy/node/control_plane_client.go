package node

import (
	daprclient "github.com/dapr/go-sdk/client"
	run "github.com/lonegunmanb/sofa/internal/actor/run"
)

// RemoteNodeControlPlane is a transitional alias for the canonical Dapr NodeActor
// control-plane client in internal/actor/run. It is removed together with the rest of
// internal/legacy/node in Slice 215c.
type RemoteNodeControlPlane = run.RemoteNodeControlPlane

// NewRemoteNodeControlPlane wraps a NodeActor ClientStub and optional execution epoch.
func NewRemoteNodeControlPlane(stub *ClientStub, epoch uint64) (*RemoteNodeControlPlane, error) {
	return run.NewRemoteNodeControlPlane(stub, epoch)
}

// NewRemoteNodeControlPlaneForNode constructs a Dapr-backed RemoteNodeControlPlane for
// (runID, canonicalNodeAddr, epoch).
func NewRemoteNodeControlPlaneForNode(client daprclient.Client, runID, canonicalNodeAddr string, epoch uint64) (*RemoteNodeControlPlane, error) {
	return run.NewRemoteNodeControlPlaneForNode(client, runID, canonicalNodeAddr, epoch)
}
