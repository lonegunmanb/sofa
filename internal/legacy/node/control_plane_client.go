package node

import (
	daprclient "github.com/dapr/go-sdk/client"
	"github.com/lonegunmanb/sofa/internal/actor/run"
)

type RemoteNodeControlPlane = run.RemoteNodeControlPlane

func NewRemoteNodeControlPlane(stub *ClientStub, epoch uint64) (*RemoteNodeControlPlane, error) {
	return run.NewRemoteNodeControlPlane(stub, epoch)
}

func NewRemoteNodeControlPlaneForNode(client daprclient.Client, runID, canonicalNodeAddr string, epoch uint64) (*RemoteNodeControlPlane, error) {
	return run.NewRemoteNodeControlPlaneForNode(client, runID, canonicalNodeAddr, epoch)
}

type ClientStub = run.ClientStub

func NewClientStub(actorID string, client daprclient.Client) *ClientStub {
	return run.NewClientStub(actorID, client)
}

func NewClientStubForNode(runID, canonicalNodeAddr string, client daprclient.Client) (*ClientStub, error) {
	return run.NewClientStubForNode(runID, canonicalNodeAddr, client)
}
