package cli

import (
	legacynode "github.com/lonegunmanb/sofa/internal/legacy/node"
	legacydaemon "github.com/lonegunmanb/sofa/internal/legacy/worker/daemon"
)

// Transitional aliases that keep the legacy NodeActor and WorkerDaemon constructors
// reachable until Slice 215c deletes internal/legacy/{node,worker}. No non-alias file in
// internal/cli imports an internal/legacy package.
type legacyNodeActor = legacynode.NodeActor
type legacyNodeActorOptions = legacynode.Options
type legacyWorkerDaemon = legacydaemon.WorkerDaemon
type legacyWorkerDaemonOptions = legacydaemon.Options

func newLegacyNodeActor(opts legacyNodeActorOptions) *legacyNodeActor {
	return legacynode.NewNodeActor(opts)
}

func newLegacyWorkerDaemon(opts legacyWorkerDaemonOptions) (*legacyWorkerDaemon, error) {
	return legacydaemon.New(opts)
}
