package runner

import (
	"context"
	"net/http"
	"time"

	actionruntime "github.com/lonegunmanb/sofa/internal/action/runtime"
	gitpkg "github.com/lonegunmanb/sofa/internal/git"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/harness"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/lonegunmanb/sofa/nib/redact"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
)

// ExecutionEnv carries the process- and task-scoped boundaries the substrate has already
// assembled for one execution. A domain executor never reaches for Dapr, the scheduler, or a
// container runtime itself: everything it may touch is here.
type ExecutionEnv struct {
	RunID    string
	NodeAddr string
	Epoch    uint64

	// BlobStore is the zero-credential store scoped to this task, already pointed at the run's
	// presigned URLs when the storage backend supports them.
	BlobStore blob.Store
	// Redactor scrubs this execution's secrets from anything the executor authors.
	Redactor *redact.Redactor
	// ControlPlane is the epoch-fenced diary/checkpoint/decision channel. It is required by
	// NodeExecutor and nil for the action and trap paths, which never persist run state.
	ControlPlane NodeControlPlane
	// GitAdapter is the control-plane-configured Git boundary; nil asks the executor to build its
	// own isolated adapter.
	GitAdapter gitpkg.GitAdapter
	// SandboxEngine is the device-neutral sandbox boundary.
	SandboxEngine sandboxruntime.Engine

	// HostEngineFor and ContainerFor resolve the host-runtime and container boundaries for the
	// concrete accelerator devices leased to this execution. Both are always non-nil.
	HostEngineFor func(devices []sandboxspec.AllocatedDevice) *sandboxruntime.HostEngine
	ContainerFor  func(devices []sandboxspec.AllocatedDevice) actionruntime.ContainerRunner

	// LookupEnv resolves one environment reference to its value. Secret values never leave the
	// process that owns them.
	LookupEnv func(string) (string, bool)

	// BundleDir, ImportsDir, WorkspaceDir and SkillDirs are the resolved on-disk inputs of this
	// execution. The substrate prepares and cleans them; the executor only reads them.
	BundleDir    string
	ImportsDir   string
	WorkspaceDir string
	SkillDirs    []string
	// TempRoot is the daemon scratch root shared by every attempt.
	TempRoot string
	// HostOS is the plugin-transport host family (the daemon's runtime.GOOS).
	HostOS string
	// PluginDir is the installed harness-plugin search root.
	PluginDir string
	// PluginLockFile is the plugin lock carried by the extracted run bundle. The executor prefers
	// it over the request's own lock file whenever the request carries a plan blob key.
	PluginLockFile harness.PluginLockFile
	// AllowHost reports whether host-runtime sandboxes are permitted on this worker.
	AllowHost bool

	GitHubAPIBase     string
	HTTPClient        *http.Client
	RegisterProtected func(ctx context.Context, remoteURL, branch string) error

	// OnEvent streams harness events to the substrate's per-node log pipeline.
	OnEvent func(event harnessruntime.Event)
	// LiveSessions receives the live Work and QC harness sessions of this execution so a read-only
	// sidecar ask can natively fork them.
	LiveSessions *LiveSessionRegistry
	// PauseRequested is the pull-based cooperative-pause signal handed to the Work session.
	PauseRequested func() bool
	// Sleep and Jitter are the injectable timing boundaries used by retry and watchdog loops.
	Sleep  func(ctx context.Context, d time.Duration) error
	Jitter func(d time.Duration) time.Duration
}

// Lookup returns the environment value for ref, tolerating a nil LookupEnv.
func (e ExecutionEnv) Lookup(ref string) (string, bool) {
	if e.LookupEnv == nil {
		return "", false
	}
	return e.LookupEnv(ref)
}

// HostEngine resolves the host-runtime boundary for the given devices.
func (e ExecutionEnv) HostEngine(devices []sandboxspec.AllocatedDevice) *sandboxruntime.HostEngine {
	if e.HostEngineFor == nil {
		return nil
	}
	return e.HostEngineFor(devices)
}

// Container resolves the container boundary for the given devices.
func (e ExecutionEnv) Container(devices []sandboxspec.AllocatedDevice) actionruntime.ContainerRunner {
	if e.ContainerFor == nil {
		return nil
	}
	return e.ContainerFor(devices)
}
