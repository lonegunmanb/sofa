package executor

import "github.com/lonegunmanb/sofa/internal/worker/runner"

// NodeStateStore is a deprecated alias for runner.NodeStateStore.
type NodeStateStore = runner.NodeStateStore

// NodeControlPlane is a deprecated alias for runner.NodeControlPlane.
type NodeControlPlane = runner.NodeControlPlane

// MigrationStartBinder is a deprecated alias for runner.MigrationStartBinder.
type MigrationStartBinder = runner.MigrationStartBinder

// SessionBootstrap is a deprecated alias for runner.SessionBootstrap.
type SessionBootstrap = runner.SessionBootstrap

// BoardPostResult is a deprecated alias for runner.BoardPostResult.
type BoardPostResult = runner.BoardPostResult

// NewScrubbingNodeControlPlane wraps cp so PostBoardMessage text is scrubbed.
var NewScrubbingNodeControlPlane = runner.NewScrubbingNodeControlPlane
