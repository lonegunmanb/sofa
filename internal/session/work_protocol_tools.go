package session

import (
	"strings"
	"sync"

	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	nibsession "github.com/lonegunmanb/sofa/nib/session"
)

// WorkProtocolOptions configures which Work protocol tools are mounted and how they validate.
type WorkProtocolOptions struct {
	HasCustomTerminate      bool
	AgentEscalatedFallbacks []string
	WritablePaths           []string
	// HostWorkspaceDir is the host-side Git workspace root. It is non-empty only for host-mode
	// sessions, where the Windows-only sofa_git_chmod tool can stage index modes.
	HostWorkspaceDir string
	// SessionRole is the phase role. Policy ReadOnlyRoles control which roles are read-only.
	SessionRole string
	// HostOS overrides runtime.GOOS so host-platform gating is deterministic in unit tests.
	HostOS func() string
	// GitExecutableMode records executable bits in the host Git index. Nil disables sofa_git_chmod.
	GitExecutableMode GitExecutableModeSetter
	// GitignoreHost edits the workspace .gitignore on the host side. Nil disables sofa_gitignore.
	GitignoreHost GitignoreHost
	// GitignoreWorkspaceDir is the host-side workspace whose .gitignore the tool may read or edit.
	GitignoreWorkspaceDir string
	// PreviousEpoch is the read-only previous-baseline descriptor. The sofa host extension mounts
	// the inspection tools when it is non-nil; the substrate itself stays Git-agnostic.
	PreviousEpoch *PreviousEpochReference
	// ExtraTools optionally mounts domain-specific host tools into the Work session.
	ExtraTools func(gates *GateController) ([]runtime.HostToolSpec, map[string]runtime.ToolHandler)
}

// WorkProtocolExtension contributes domain-specific host tools to Work sessions.
// sofa registers git_chmod and gitignore; r42 can register its own tools.
type WorkProtocolExtension interface {
	ContributeWorkProtocolTools(gates *GateController, opts WorkProtocolOptions) ([]runtime.HostToolSpec, map[string]runtime.ToolHandler)
}

var (
	workProtocolExtensionMu sync.RWMutex
	workProtocolExtensions  []WorkProtocolExtension
)

// RegisterWorkProtocolExtension appends ext to the Work-session tool extensions.
// Registration is intended for init-time wiring; it is safe for concurrent use.
func RegisterWorkProtocolExtension(ext WorkProtocolExtension) {
	if ext == nil {
		return
	}
	workProtocolExtensionMu.Lock()
	workProtocolExtensions = append(workProtocolExtensions, ext)
	workProtocolExtensionMu.Unlock()
}

func registeredWorkProtocolExtensions() []WorkProtocolExtension {
	workProtocolExtensionMu.RLock()
	defer workProtocolExtensionMu.RUnlock()
	return append([]WorkProtocolExtension(nil), workProtocolExtensions...)
}

// WorkProtocolTools builds HostToolSpecs and gated ToolHandlers for a Work session.
func WorkProtocolTools(gates *GateController, opts WorkProtocolOptions) ([]runtime.HostToolSpec, map[string]runtime.ToolHandler) {
	if gates != nil && strings.TrimSpace(opts.SessionRole) != "" {
		gates.SetSessionRole(opts.SessionRole)
	}
	specs, handlers := baseWorkProtocolTools(gates, opts)

	if len(opts.AgentEscalatedFallbacks) > 0 {
		spec, handler := nibsession.NewEscalateTool(ToolSofaEscalate, "", gates, opts.AgentEscalatedFallbacks)
		specs = append(specs, spec)
		handlers[spec.Name] = handler
	}

	for _, ext := range registeredWorkProtocolExtensions() {
		extSpecs, extHandlers := ext.ContributeWorkProtocolTools(gates, opts)
		specs = append(specs, extSpecs...)
		for name, handler := range extHandlers {
			handlers[name] = handler
		}
	}

	if opts.ExtraTools != nil {
		extraSpecs, extraHandlers := opts.ExtraTools(gates)
		specs = append(specs, extraSpecs...)
		for name, handler := range extraHandlers {
			handlers[name] = handler
		}
	}
	if gates != nil {
		gates.RegisterHostToolSpecs(specs)
	}

	return specs, handlers
}

func baseWorkProtocolTools(gates *GateController, opts WorkProtocolOptions) ([]runtime.HostToolSpec, map[string]runtime.ToolHandler) {
	specs := make([]runtime.HostToolSpec, 0, 10)
	handlers := make(map[string]runtime.ToolHandler, 10)
	add := func(spec runtime.HostToolSpec, handler runtime.ToolHandler) {
		specs = append(specs, spec)
		handlers[spec.Name] = handler
	}

	spec, handler := nibsession.NewCheckpointTool(ToolSofaCheckpoint, "", gates, opts.WritablePaths)
	add(spec, handler)
	spec, handler = nibsession.NewPauseTool(ToolSofaPause, "", gates, opts.WritablePaths)
	add(spec, handler)

	if !opts.HasCustomTerminate {
		spec, handler = nibsession.NewCompleteTool(ToolSofaCompleteWork, "Signal that all requested work is complete and ready for gatekeeper/QC verification.", gates, opts.WritablePaths)
		add(spec, handler)
	}

	spec, handler = nibsession.NewRequestDecisionTool(ToolSofaRequestDecision, "", gates)
	add(spec, handler)
	spec, handler = nibsession.NewPauseForHumanTool(ToolSofaPauseForHuman, "", gates)
	add(spec, handler)
	spec, handler = nibsession.NewPostMessageTool(ToolSofaPostMessage, "", gates)
	add(spec, handler)

	return specs, handlers
}
