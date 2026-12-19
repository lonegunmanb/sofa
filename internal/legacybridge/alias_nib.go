// Package legacybridge is the single transitional bridge for non-legacy tests that still
// need to construct the legacy NodeActor and WorkerDaemon until Slice 215c deletes
// internal/legacy/{node,worker}. The file name is intentionally alias_nib.go so the slice
// 215b boundary scan treats it like the other transitional alias files.
package legacybridge

import (
	legacynode "github.com/lonegunmanb/sofa/internal/legacy/node"
	legacydaemon "github.com/lonegunmanb/sofa/internal/legacy/worker/daemon"
)

type NodeActor = legacynode.NodeActor
type NodeOptions = legacynode.Options
type WorkerDaemon = legacydaemon.WorkerDaemon
type WorkerDaemonOptions = legacydaemon.Options

// NewNodeActor constructs the legacy NodeActor.
func NewNodeActor(opts NodeOptions) *NodeActor {
	return legacynode.NewNodeActor(opts)
}

// NewWorkerDaemon constructs the legacy WorkerDaemon.
func NewWorkerDaemon(opts WorkerDaemonOptions) (*WorkerDaemon, error) {
	return legacydaemon.New(opts)
}
