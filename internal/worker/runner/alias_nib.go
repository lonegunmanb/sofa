package runner

import (
	nibexecutor "github.com/lonegunmanb/sofa/nib/worker/executor"
)

// The Worker executor SPI moved into nib/worker/executor so the Worker daemon can consume it
// without importing this package. The aliases below keep every existing caller compiling while
// the substrate import rewrite lands (cleaned up in slice 191).

// Deprecated: use nibexecutor.OutcomeStatus instead.
type OutcomeStatus = nibexecutor.OutcomeStatus

const (
	// Deprecated: use nibexecutor.StatusSucceeded instead.
	StatusSucceeded = nibexecutor.StatusSucceeded
	// Deprecated: use nibexecutor.StatusWaitingHuman instead.
	StatusWaitingHuman = nibexecutor.StatusWaitingHuman
	// Deprecated: use nibexecutor.StatusPaused instead.
	StatusPaused = nibexecutor.StatusPaused
	// Deprecated: use nibexecutor.StatusFallbackTriggered instead.
	StatusFallbackTriggered = nibexecutor.StatusFallbackTriggered
	// Deprecated: use nibexecutor.StatusFailed instead.
	StatusFailed = nibexecutor.StatusFailed
)

// Deprecated: use nibexecutor.NodeOutcome instead.
type NodeOutcome = nibexecutor.NodeOutcome

// Deprecated: use nibexecutor.ArbitrationDecisionPayload instead.
type ArbitrationDecisionPayload = nibexecutor.ArbitrationDecisionPayload

// Deprecated: use nibexecutor.ArbitrationDirectiveAction instead.
type ArbitrationDirectiveAction = nibexecutor.ArbitrationDirectiveAction

const (
	// Deprecated: use nibexecutor.ArbitrationDirectiveApproveE2 instead.
	ArbitrationDirectiveApproveE2 = nibexecutor.ArbitrationDirectiveApproveE2
	// Deprecated: use nibexecutor.ArbitrationDirectiveAdoptExpert1 instead.
	ArbitrationDirectiveAdoptExpert1 = nibexecutor.ArbitrationDirectiveAdoptExpert1
	// Deprecated: use nibexecutor.ArbitrationDirectiveAdoptExpert2 instead.
	ArbitrationDirectiveAdoptExpert2 = nibexecutor.ArbitrationDirectiveAdoptExpert2
	// Deprecated: use nibexecutor.ArbitrationDirectiveClarifyAndRework instead.
	ArbitrationDirectiveClarifyAndRework = nibexecutor.ArbitrationDirectiveClarifyAndRework
)

// Deprecated: use nibexecutor.ArbitrationResumeDirective instead.
type ArbitrationResumeDirective = nibexecutor.ArbitrationResumeDirective

// Deprecated: use nibexecutor.NodeControlPlane instead.
type NodeControlPlane = nibexecutor.NodeControlPlane

// Deprecated: use nibexecutor.MigrationStartBinder instead.
type MigrationStartBinder = nibexecutor.MigrationStartBinder

// Deprecated: use nibexecutor.SessionBootstrap instead.
type SessionBootstrap = nibexecutor.SessionBootstrap

// Deprecated: use nibexecutor.BoardPostResult instead.
type BoardPostResult = nibexecutor.BoardPostResult

// Deprecated: use nibexecutor.ExternalToolEnvConfig instead.
type ExternalToolEnvConfig = nibexecutor.ExternalToolEnvConfig

// Deprecated: use nibexecutor.MergeStatus instead.
type MergeStatus = nibexecutor.MergeStatus

const (
	// Deprecated: use nibexecutor.MergeStatusSucceeded instead.
	MergeStatusSucceeded = nibexecutor.MergeStatusSucceeded
	// Deprecated: use nibexecutor.MergeStatusReworkSource instead.
	MergeStatusReworkSource = nibexecutor.MergeStatusReworkSource
)

// Deprecated: use nibexecutor.MergeCandidateResult instead.
type MergeCandidateResult = nibexecutor.MergeCandidateResult

// Deprecated: use nibexecutor.LiveSessionRecord instead.
type LiveSessionRecord = nibexecutor.LiveSessionRecord

// Deprecated: use nibexecutor.LiveSessionRegistry instead.
type LiveSessionRegistry = nibexecutor.LiveSessionRegistry

const (
	// Deprecated: use nibexecutor.SidecarRoleWork instead.
	SidecarRoleWork = nibexecutor.SidecarRoleWork
	// Deprecated: use nibexecutor.SidecarRoleQC instead.
	SidecarRoleQC = nibexecutor.SidecarRoleQC
)

var (
	// Deprecated: use nibexecutor.ErrSidecarSessionNotFound instead.
	ErrSidecarSessionNotFound = nibexecutor.ErrSidecarSessionNotFound
	// Deprecated: use nibexecutor.ErrSidecarUnsupported instead.
	ErrSidecarUnsupported = nibexecutor.ErrSidecarUnsupported
	// Deprecated: use nibexecutor.NewLiveSessionRegistry instead.
	NewLiveSessionRegistry = nibexecutor.NewLiveSessionRegistry
)

func isSidecarRole(role string) bool { return nibexecutor.IsSidecarRole(role) }

func normalizeSidecarRole(role string) string { return nibexecutor.NormalizeSidecarRole(role) }
