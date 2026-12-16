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
	// DefaultPostCommitStallSoftThreshold is the number of consecutive tool calls without
	// any workspace file change before the post-commit stall soft warning is raised.
	DefaultPostCommitStallSoftThreshold = 45
	// DefaultPostCommitStallHardThreshold is the number of consecutive tool calls without
	// any workspace file change before the post-commit stall hard warning is raised.
	DefaultPostCommitStallHardThreshold = 60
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
	Count                  int
	CallsSinceLastMutation int
	Warning                string
	Guidance               string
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

func resolvePostCommitStallThresholds(soft, hard int) (int, int) {
	if soft <= 0 {
		soft = DefaultPostCommitStallSoftThreshold
	}
	if hard <= 0 {
		hard = DefaultPostCommitStallHardThreshold
	}
	if hard < soft {
		hard = soft
	}
	return soft, hard
}

func (g *GateController) updateNoChangeWatchdogLocked(result CheckpointResult) {
	if g.handoffDraining {
		return
	}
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
	callsStalled := g.callsSinceLastMutationLocked()
	softStall, hardStall := g.resolvedPostCommitStallThresholdsLocked()
	report := checkpointWatchdogReport{Count: count, CallsSinceLastMutation: callsStalled}
	switch {
	case callsStalled >= hardStall:
		report.Warning = postCommitStallHardWarning(callsStalled)
		report.Guidance = g.noChangeGuidance(postCommitStallHardGuidance())
	case count >= g.noChangeHardThreshold:
		report.Warning = noChangeHardWarning(count)
		report.Guidance = g.noChangeGuidance(noChangeHardGuidance())
	case callsStalled >= softStall:
		report.Warning = postCommitStallSoftWarning(callsStalled)
		report.Guidance = g.noChangeGuidance(postCommitStallSoftGuidance())
	case count >= g.noChangeSoftThreshold:
		report.Warning = noChangeSoftWarning(count)
		report.Guidance = g.noChangeGuidance(noChangeSoftGuidance())
	default:
		return report
	}
	return report
}

func (g *GateController) resolvedPostCommitStallThresholdsLocked() (int, int) {
	return resolvePostCommitStallThresholds(g.postCommitStallSoftThreshold, g.postCommitStallHardThreshold)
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

func postCommitStallSoftWarning(calls int) string {
	return fmt.Sprintf(
		"post-commit stall detected (%d consecutive tool calls with no workspace file changes): stop re-reading files, edit workspace files or run a verification test, then call %s",
		calls,
		ToolSofaCheckpoint,
	)
}

func postCommitStallSoftGuidance() string {
	return "Stop read-only looping. Persist a concrete file change or run a verification command, then call " + ToolSofaCheckpoint + "."
}

func postCommitStallHardWarning(calls int) string {
	return fmt.Sprintf(
		"post-commit stall loop detected (%d consecutive tool calls with no workspace file changes): make concrete file progress immediately or call %s",
		calls,
		ToolSofaRequestDecision,
	)
}

func postCommitStallHardGuidance() string {
	return fmt.Sprintf(
		"You have crossed the post-commit stall threshold without changing any workspace file. Make concrete file progress immediately or call %s to report what is blocking you instead of looping.",
		ToolSofaRequestDecision,
	)
}

func checkpointAcceptedPayload(report checkpointWatchdogReport) map[string]any {
	payload := map[string]any{"accepted": true}
	if report.Count > 0 {
		payload["consecutive_no_change_checkpoints"] = report.Count
	}
	if report.CallsSinceLastMutation > 0 {
		payload["calls_since_last_mutation"] = report.CallsSinceLastMutation
	}
	if report.Warning != "" {
		payload["warning"] = report.Warning
	}
	if report.Guidance != "" {
		payload["guidance"] = report.Guidance
	}
	return payload
}
