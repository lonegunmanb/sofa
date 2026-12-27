package domain

import (
	"time"

	tasktypes "github.com/lonegunmanb/sofa/nib/actor/task"
)

// DependenciesSatisfied is a compile-only stub for Slice 290a.
func DependenciesSatisfied(_ *State, _ *tasktypes.DependenciesSatisfiedReq, _ time.Time) (DepsSatisfiedVerdict, *tasktypes.DependenciesSatisfiedResp) {
	return DepsSatisfiedRejected, &tasktypes.DependenciesSatisfiedResp{}
}

// DependencyFailed is a compile-only stub for Slice 290a.
func DependencyFailed(_ *State, _ *tasktypes.DependencyFailedReq, _ time.Time) (DepsFailedVerdict, *tasktypes.DependencyFailedResp, error) {
	return DepsFailedRejected, &tasktypes.DependencyFailedResp{}, nil
}
