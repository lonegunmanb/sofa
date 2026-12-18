package executor

import "github.com/lonegunmanb/sofa/internal/worker/runner"

const (
	SidecarRoleWork = runner.SidecarRoleWork
	SidecarRoleQC   = runner.SidecarRoleQC
)

var (
	ErrSidecarSessionNotFound = runner.ErrSidecarSessionNotFound
	ErrSidecarUnsupported     = runner.ErrSidecarUnsupported
)

// LiveSessionRecord is a deprecated alias for runner.LiveSessionRecord.
type LiveSessionRecord = runner.LiveSessionRecord

// LiveSessionRegistry is a deprecated alias for runner.LiveSessionRegistry.
type LiveSessionRegistry = runner.LiveSessionRegistry

// NewLiveSessionRegistry returns an empty registry.
var NewLiveSessionRegistry = runner.NewLiveSessionRegistry

// NormalizeSidecarRole maps a caller-supplied role onto the canonical role names.
var NormalizeSidecarRole = runner.NormalizeSidecarRole

// IsSidecarRole reports whether role is a forkable source role.
var IsSidecarRole = runner.IsSidecarRole

// SidecarSession is a deprecated alias for runner.SidecarSessionHandle.
type SidecarSession = runner.SidecarSessionHandle

// SidecarOpener is a deprecated alias for runner.SidecarOpener.
type SidecarOpener = runner.SidecarOpener

// SidecarSessionRegistrar is a deprecated alias for runner.SidecarSessionRegistrar.
type SidecarSessionRegistrar = runner.SidecarSessionRegistrar

// SidecarHook is a deprecated alias for runner.SidecarHook.
type SidecarHook = runner.SidecarHook
