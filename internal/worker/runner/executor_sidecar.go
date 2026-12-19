package runner

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	harnessspec "github.com/lonegunmanb/sofa/internal/harness/spec"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	harnessinstaller "github.com/lonegunmanb/sofa/nib/harness/installer"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
)

// Sidecar roles are the only harness session roles a read-only sidecar ask may fork from. The
// duo_review arbitration experts are deliberately excluded: their sessions are short-lived,
// single-shot audits that must never be exposed to an operator question.
const (
	// SidecarRoleWork is the worker (Work) harness session role.
	SidecarRoleWork = "work"
	// SidecarRoleQC is the quality-control (QC) harness session role.
	SidecarRoleQC = "qc"
)

var (
	// ErrSidecarSessionNotFound reports that no live harness session is registered for the
	// requested role (or for the active role when the request omits one).
	ErrSidecarSessionNotFound = errors.New("worker runner: no live harness session registered for the requested role")
	// ErrSidecarUnsupported reports that the harness plugin cannot serve a native session fork.
	ErrSidecarUnsupported = errors.New("worker runner: harness does not support native session fork")
)

// LiveSessionRecord is the immutable snapshot of one live harness session that a read-only
// sidecar ask can fork from. It carries everything a sidecar opener needs to launch an independent
// plugin process, so the record never holds a live Session or Opener handle.
type LiveSessionRecord struct {
	// Role is the harness role of the source session: SidecarRoleWork or SidecarRoleQC.
	Role string
	// SessionID is the plugin session id the sidecar forks from.
	SessionID string
	// SupportsSessionFork is the live plugin capability reported when the source session opened.
	SupportsSessionFork bool
	// HarnessName is the harness plugin name (e.g. "claude", "codex", "copilot").
	HarnessName string

	Model              string
	Profile            string
	ReasoningEffort    string
	Provider           *harnessruntime.ProviderConfig
	HarnessEnv         map[string]string
	HarnessOptionsJSON []byte

	// Sandbox is the sandbox configuration of the source session. Container sidecars reuse it with
	// the nesting/device plumbing removed; host sidecars require runtime = "host".
	Sandbox sandboxspec.SandboxConfig
	// ExecRoot is the node execution root, used for sidecar-local derived directories.
	ExecRoot string
	// HostOS is the plugin-transport host family the source session used; empty means the current
	// process host.
	HostOS string
	// BundleDir, ImportsDir and ArtifactsDir are the read-only inputs of the source execution.
	BundleDir    string
	ImportsDir   string
	ArtifactsDir string
	// HostWorkspaceDir is the host directory holding the session's workspace, mounted read-only.
	HostWorkspaceDir string
	// HostSessionStoreDir is the host harness session store the source session writes to. A
	// container sidecar mounts it read-write at the container session-store path so the fork can
	// persist its own transcript; the host sidecar uses it as its SessionStoreDirectory.
	HostSessionStoreDir string
	// WorkingDirectory is the working directory handed to the sidecar harness plugin.
	WorkingDirectory string
	// HarnessDir is the host harness tree observed at registration time. It is diagnostic only:
	// the launcher always resolves the prepared harness directory itself.
	HarnessDir string

	// Harness, Platform and ResolveOpts are the launch inputs needed to start the same plugin
	// build the source session used.
	Harness     harnessspec.HarnessConfig
	Platform    harnessinstaller.Platform
	ResolveOpts harnessinstaller.ResolveOptions
}

// NormalizeSidecarRole maps a caller-supplied role onto the canonical role names. Empty stays
// empty so callers can ask for the active role.
func NormalizeSidecarRole(role string) string {
	return strings.ToLower(strings.TrimSpace(role))
}

// IsSidecarRole reports whether role is a forkable source role.
func IsSidecarRole(role string) bool {
	switch NormalizeSidecarRole(role) {
	case SidecarRoleWork, SidecarRoleQC:
		return true
	default:
		return false
	}
}

func isSidecarRole(role string) bool { return IsSidecarRole(role) }

func normalizeSidecarRole(role string) string { return NormalizeSidecarRole(role) }

// Clone returns a deep copy whose maps and byte slices never alias the receiver, so a caller can
// never mutate registry state through a snapshot.
func (r LiveSessionRecord) Clone() LiveSessionRecord {
	out := r
	if r.Provider != nil {
		provider := *r.Provider
		out.Provider = &provider
	}
	if r.HarnessEnv != nil {
		out.HarnessEnv = make(map[string]string, len(r.HarnessEnv))
		for k, v := range r.HarnessEnv {
			out.HarnessEnv[k] = v
		}
	}
	if r.HarnessOptionsJSON != nil {
		out.HarnessOptionsJSON = append([]byte(nil), r.HarnessOptionsJSON...)
	}
	if r.Sandbox.Mounts != nil {
		out.Sandbox.Mounts = append([]sandboxspec.MountSpec(nil), r.Sandbox.Mounts...)
	}
	out.ResolveOpts = r.ResolveOpts
	return out
}

// LiveSessionRegistry tracks the live Work and QC harness sessions of one node execution so a
// read-only sidecar ask can fork from them. It is safe for concurrent use and never stores a live
// Session, Opener or container handle.
type LiveSessionRegistry struct {
	mu         sync.RWMutex
	records    map[string]LiveSessionRecord
	active     string
	onRegister func(LiveSessionRecord)
}

// NewLiveSessionRegistry returns an empty registry.
func NewLiveSessionRegistry() *LiveSessionRegistry {
	return &LiveSessionRegistry{records: make(map[string]LiveSessionRecord, 2)}
}

// Register stores rec under its normalized role and makes it the active role. It reports false
// without touching any state when rec has no forkable role, so duo_review expert sessions (and a
// session without a role) can never overwrite the active Work or QC record.
func (r *LiveSessionRegistry) Register(rec LiveSessionRecord) bool {
	if r == nil || !IsSidecarRole(rec.Role) {
		return false
	}
	role := NormalizeSidecarRole(rec.Role)
	stored := rec.Clone()
	stored.Role = role

	r.mu.Lock()
	if r.records == nil {
		r.records = make(map[string]LiveSessionRecord, 2)
	}
	r.records[role] = stored
	r.active = role
	observer := r.onRegister
	r.mu.Unlock()
	if observer != nil {
		observer(stored.Clone())
	}
	return true
}

// SetObserver installs a callback invoked after each successful registration. The runtime bridge
// uses it to mirror live sessions into a host-visible session manager without changing callers.
func (r *LiveSessionRegistry) SetObserver(observer func(LiveSessionRecord)) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.onRegister = observer
	r.mu.Unlock()
}

// ActiveRole returns the role of the most recently registered session, or "" when nothing has been
// registered yet.
func (r *LiveSessionRegistry) ActiveRole() string {
	if r == nil {
		return ""
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.active
}

// Resolve returns the record of the requested role, or of the active role when role is empty. A
// role that was never registered reports ErrSidecarSessionNotFound; the returned record is a copy.
func (r *LiveSessionRegistry) Resolve(role string) (LiveSessionRecord, error) {
	if r == nil {
		return LiveSessionRecord{}, ErrSidecarSessionNotFound
	}
	wanted := NormalizeSidecarRole(role)

	r.mu.RLock()
	defer r.mu.RUnlock()
	if wanted == "" {
		wanted = r.active
	}
	if wanted == "" {
		return LiveSessionRecord{}, ErrSidecarSessionNotFound
	}
	rec, ok := r.records[wanted]
	if !ok {
		return LiveSessionRecord{}, fmt.Errorf("%w: role %q", ErrSidecarSessionNotFound, wanted)
	}
	return rec.Clone(), nil
}

// Snapshot returns copies of every registered record in a deterministic order (work before qc) so
// projections and diagnostics stay stable.
func (r *LiveSessionRegistry) Snapshot() []LiveSessionRecord {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]LiveSessionRecord, 0, len(r.records))
	for _, role := range []string{SidecarRoleWork, SidecarRoleQC} {
		if rec, ok := r.records[role]; ok {
			out = append(out, rec.Clone())
		}
	}
	return out
}

// SidecarSessionHandle is one open read-only forked harness session a worker daemon drives.
// The concrete *SidecarSession in this package satisfies it.
type SidecarSessionHandle interface {
	// ID returns the plugin session id of the sidecar.
	ID() string
	// RunTurn streams one answer from the forked session.
	RunTurn(ctx context.Context, prompt string, onEvent func(harnessruntime.Event)) (harnessruntime.TurnSummary, error)
	// Close tears the session and its plugin process/container down. It must be idempotent.
	Close(ctx context.Context) error
}

// SidecarOpener forks a live harness session into a read-only sidecar.
type SidecarOpener interface {
	Open(ctx context.Context, rec LiveSessionRecord) (SidecarSessionHandle, error)
}

// SidecarSessionRegistrar is the name the substrate design uses for SidecarOpener: the seam that
// turns a live session record into an independently driven read-only sidecar session.
type SidecarSessionRegistrar = SidecarOpener

// SidecarHook is the name the worker-executor slice uses for SidecarOpener.
type SidecarHook = SidecarOpener
