package session

import (
	"context"
	"fmt"
	"strings"
)

const (
	// DefaultNoChangeCheckpointSoftThreshold is the number of consecutive no-change
	// checkpoints before the Work session starts nudging the Agent to persist findings and code.
	DefaultNoChangeCheckpointSoftThreshold = 4
	// DefaultNoChangeCheckpointHardThreshold is the number of consecutive no-change
	// checkpoints before the Work session escalates to a hard progress-or-decision warning.
	DefaultNoChangeCheckpointHardThreshold = 8
)

// CheckpointResult reports the workspace outcome of a persisted checkpoint. NoChanges is the
// preferred explicit signal; CommitSHA lets callers that only report a commit baseline participate
// in the watchdog without turning a zero-value NoChanges into a false no-progress report.
type CheckpointResult struct {
	NoChanges bool
	CommitSHA string
}

// CheckpointResultHooks is an optional extension of ControlHooks. Existing ControlHooks
// implementations keep using OnCheckpointRequested unchanged; hosts that can report workspace
// progress implement this interface instead.
type CheckpointResultHooks interface {
	OnCheckpointRequestedWithResult(ctx context.Context, diary DiaryInput) (CheckpointResult, error)
}

// CheckpointProgressHooks is a second optional ControlHooks extension for hosts that report the
// same progress signal through primitive values, keeping their import surface free of the session
// result type. noChanges is the explicit no-change flag and commitSHA is the post-checkpoint HEAD.
type CheckpointProgressHooks interface {
	OnCheckpointRequestedWithProgress(ctx context.Context, diary DiaryInput) (noChanges bool, commitSHA string, err error)
}

type checkpointWatchdogReport struct {
	Count    int
	Warning  string
	Guidance string
}

func requestCheckpoint(
	ctx context.Context,
	hooks ControlHooks,
	diary DiaryInput,
) (CheckpointResult, error) {
	if reporter, ok := hooks.(CheckpointResultHooks); ok {
		return reporter.OnCheckpointRequestedWithResult(ctx, diary)
	}
	if reporter, ok := hooks.(CheckpointProgressHooks); ok {
		noChanges, commitSHA, err := reporter.OnCheckpointRequestedWithProgress(ctx, diary)
		if err != nil {
			return CheckpointResult{}, err
		}
		return CheckpointResult{NoChanges: noChanges, CommitSHA: commitSHA}, nil
	}
	return CheckpointResult{}, hooks.OnCheckpointRequested(ctx, diary)
}

func isReadOnlyCheckpointRole(role string) bool {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case "qc", "expert1", "expert2":
		return true
	default:
		return false
	}
}

func resolveNoChangeThresholds(soft, hard int) (int, int) {
	if soft <= 0 {
		soft = DefaultNoChangeCheckpointSoftThreshold
	}
	if hard <= 0 {
		hard = DefaultNoChangeCheckpointHardThreshold
	}
	if hard < soft {
		hard = soft
	}
	return soft, hard
}

func (g *GateController) updateNoChangeWatchdogLocked(result CheckpointResult) {
	if isReadOnlyCheckpointRole(g.sessionRole) {
		g.consecutiveNoChangeCheckpoints = 0
		return
	}
	if result.NoChanges {
		g.recordNoChangesCheckpointLocked(result.CommitSHA)
		return
	}
	g.recordLegacyCheckpointLocked(result.CommitSHA)
}

func (g *GateController) recordNoChangesCheckpointLocked(commitSHA string) {
	advanced := commitSHA != "" && g.lastCheckpointCommitSHA != "" && commitSHA != g.lastCheckpointCommitSHA
	if advanced {
		g.lastCheckpointCommitSHA = commitSHA
		g.consecutiveNoChangeCheckpoints = 0
		return
	}
	g.consecutiveNoChangeCheckpoints++
	if commitSHA != "" {
		g.lastCheckpointCommitSHA = commitSHA
	}
}

func (g *GateController) recordLegacyCheckpointLocked(commitSHA string) {
	if commitSHA == "" {
		g.consecutiveNoChangeCheckpoints = 0
		g.lastCheckpointCommitSHA = ""
		return
	}
	sameCommit := g.lastCheckpointCommitSHA != "" && commitSHA == g.lastCheckpointCommitSHA
	g.lastCheckpointCommitSHA = commitSHA
	if sameCommit {
		g.consecutiveNoChangeCheckpoints++
		return
	}
	g.consecutiveNoChangeCheckpoints = 0
}

func (g *GateController) noChangeWatchdogReportLocked() checkpointWatchdogReport {
	count := g.consecutiveNoChangeCheckpoints
	if count < g.noChangeSoftThreshold {
		return checkpointWatchdogReport{Count: count}
	}
	if count >= g.noChangeHardThreshold {
		return checkpointWatchdogReport{
			Count:    count,
			Warning:  noChangeHardWarning(count),
			Guidance: g.noChangeGuidance(noChangeHardGuidance()),
		}
	}
	return checkpointWatchdogReport{
		Count:    count,
		Warning:  noChangeSoftWarning(count),
		Guidance: g.noChangeGuidance(noChangeSoftGuidance()),
	}
}

func (g *GateController) noChangeGuidance(base string) string {
	if !g.qcListIssuesAvailable {
		return base
	}
	return base + " If you are reworking QC findings, call `" + ToolSofaQCListIssues + "` to re-fetch the current issue list instead of re-reading files."
}

func noChangeSoftWarning(count int) string {
	return fmt.Sprintf(
		"no workspace progress detected (%d consecutive no-change checkpoints): stop re-reading files, persist confirmed findings to a spec/research/plan file, and start implementing",
		count,
	)
}

func noChangeSoftGuidance() string {
	return "Stop re-reading files or repeating broad exploration. Immediately persist your confirmed findings into a spec, research, or plan file on disk, then begin implementing the first task."
}

func noChangeHardWarning(count int) string {
	return fmt.Sprintf(
		"no-progress loop detected (%d consecutive no-change checkpoints): make concrete file progress immediately or call %s",
		count,
		ToolSofaRequestDecision,
	)
}

func noChangeHardGuidance() string {
	return fmt.Sprintf(
		"You have reached the hard no-progress threshold. Either make concrete file progress immediately by writing or modifying the required spec, implementation, or test files on disk, or call %s to report exactly what is blocking you instead of looping.",
		ToolSofaRequestDecision,
	)
}

func checkpointAcceptedPayload(report checkpointWatchdogReport) map[string]any {
	payload := map[string]any{"accepted": true}
	if report.Count > 0 {
		payload["consecutive_no_change_checkpoints"] = report.Count
	}
	if report.Warning != "" {
		payload["warning"] = report.Warning
	}
	if report.Guidance != "" {
		payload["guidance"] = report.Guidance
	}
	return payload
}
