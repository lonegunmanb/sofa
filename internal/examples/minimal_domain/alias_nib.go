package minimaldomain

import (
	legacynode "github.com/lonegunmanb/sofa/internal/legacy/node"
	legacydaemon "github.com/lonegunmanb/sofa/internal/legacy/worker/daemon"
)

// Transitional aliases that keep the legacy NodeActor and WorkerDaemon constructors
// reachable until Slice 215c deletes internal/legacy/{node,worker}.
type nodeActor = legacynode.NodeActor
type nodeActorOptions = legacynode.Options
type workerDaemon = legacydaemon.WorkerDaemon
type workerDaemonOptions = legacydaemon.Options

func newNodeActor(opts nodeActorOptions) *nodeActor {
	return legacynode.NewNodeActor(opts)
}

func newWorkerDaemon(opts workerDaemonOptions) (*workerDaemon, error) {
	return legacydaemon.New(opts)
}
