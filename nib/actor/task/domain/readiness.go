package domain

import (
	"time"

	tasktypes "github.com/lonegunmanb/sofa/nib/actor/task"
)

// ReportReadiness applies a fenced readiness update to the active attempt.
func ReportReadiness(_ *State, _ *tasktypes.ReportReadinessReq, _ time.Time) (ReportReadinessVerdict, *tasktypes.ReportReadinessResp, error) {
	return ReadinessRejected, &tasktypes.ReportReadinessResp{Reason: "pending implementation in next worker"}, nil
}
