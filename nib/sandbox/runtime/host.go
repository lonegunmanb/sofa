package runtime

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/lonegunmanb/sofa/nib/model"
	corespec "github.com/lonegunmanb/sofa/nib/spec"
)

// hostEnvStripKeys are the exact, case-insensitive environment keys removed before launching a
// host subprocess (harness plugin, gatekeeper, or tool). They either carry sofa credentials,
// select plugin binaries, or redirect git away from the workspace repository.
var hostEnvStripKeys = map[string]struct{}{
	"APP_API_TOKEN":       {},
	"SOFA_API_TOKEN":      {},
	"SOFA_HARNESS_PLUGIN": {},
	"NIB_HARNESS_PLUGIN":  {},
	"GIT_DIR":             {},
	"GIT_WORK_TREE":       {},
	"GIT_INDEX_FILE":      {},
	"GIT_TERMINAL_PROMPT": {},
}

// SanitizeHostBaseEnv returns environ minus sofa/git control tokens, preserving order and values.
// Keys are compared case-insensitively because Windows environment variables are case-insensitive.
// PATH, SYSTEMROOT, USERPROFILE, and HOME are never removed. Entries without "=" are preserved.
func SanitizeHostBaseEnv(environ []string) []string {
	out := make([]string, 0, len(environ))
	for _, entry := range environ {
		key, _, hasValue := strings.Cut(entry, "=")
		if hasValue && shouldStripHostEnvKey(key) {
			continue
		}
		out = append(out, entry)
	}
	return out
}

func shouldStripHostEnvKey(key string) bool {
	upper := strings.ToUpper(key)
	if _, found := hostEnvStripKeys[upper]; found {
		return true
	}
	// SOFA_TOOL_* is a reserved namespace: a workflow-declared variable must never be able to
	// forge the out-of-band result path.
	if strings.HasPrefix(upper, "SOFA_TOOL_") {
		return true
	}
	return strings.HasPrefix(upper, "PLUGIN_")
}

// ResolveHostWorkingDir resolves a gatekeeper/tool working_dir under hostWorkspaceDir. Absolute
// paths, drive prefixes, backslash separators, and ".." escapes are rejected. An empty value maps
// to the workspace root.
func ResolveHostWorkingDir(hostWorkspaceDir, relOrAbs string) (string, error) {
	root := strings.TrimSpace(hostWorkspaceDir)
	if root == "" {
		return "", errors.New("host workspace directory is required")
	}
	trimmed := strings.TrimSpace(relOrAbs)
	if trimmed == "" || trimmed == "." {
		return filepath.Clean(root), nil
	}
	if strings.Contains(trimmed, `\`) {
		return "", fmt.Errorf("host working_dir %q must use '/' separators", relOrAbs)
	}
	if trimmed[0] == '/' {
		return "", fmt.Errorf("host working_dir %q must be relative to the workspace", relOrAbs)
	}
	if len(trimmed) >= 2 && isASCIIAlpha(trimmed[0]) && trimmed[1] == ':' {
		return "", fmt.Errorf("host working_dir %q must not contain a drive prefix", relOrAbs)
	}
	cleaned := path.Clean(trimmed)
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", fmt.Errorf("host working_dir %q escapes the workspace", relOrAbs)
	}
	if cleaned == "." {
		return filepath.Clean(root), nil
	}
	return filepath.Join(root, filepath.FromSlash(cleaned)), nil
}

// HostEngineOptions configures a HostEngine.
type HostEngineOptions struct {
	GitAdapter     GitAdapter
	BaseEnv        func() []string
	DefaultTimeout time.Duration
}

// HostEngine implements Engine by running commands directly on the host without a container.
type HostEngine struct {
	GitAdapter GitAdapter
	BaseEnv    func() []string
	// allocatedDevices/deviceScoped carry the lease this engine executes under (see
	// WithAllocatedDevices). They stay unexported so a scoped engine is only ever produced through
	// the builder, which keeps value clones made by callers scoped too.
	allocatedDevices []model.AllocatedDevice
	deviceScoped     bool
	DefaultTimeout   time.Duration
}

// WithAllocatedDevices returns a copy of the engine scoped to devices. A scoped engine forces
// CUDA_VISIBLE_DEVICES to exactly the leased ids on Linux (and to the empty string when nothing was
// leased), applied after both base-env sanitisation and the caller's env map, so neither an
// inherited parent value nor a tool env_ref can widen or hide the device set. An unscoped engine
// leaves the device view to its caller (the runner overlays host tool exec via WithHostDeviceEnv).
func (e *HostEngine) WithAllocatedDevices(devices []model.AllocatedDevice) *HostEngine {
	if e == nil {
		return nil
	}
	clone := *e
	clone.allocatedDevices = append([]model.AllocatedDevice(nil), devices...)
	clone.deviceScoped = true
	return &clone
}

// NewHostEngine constructs a HostEngine with git CLI default and os.Environ base env defaults.
func NewHostEngine(opts HostEngineOptions) *HostEngine {
	ga := opts.GitAdapter
	if ga == nil {
		ga = defaultGitAdapter()
	}
	baseEnv := opts.BaseEnv
	if baseEnv == nil {
		baseEnv = os.Environ
	}
	return &HostEngine{
		GitAdapter:     ga,
		BaseEnv:        baseEnv,
		DefaultTimeout: opts.DefaultTimeout,
	}
}

var _ Engine = (*HostEngine)(nil)

func (e *HostEngine) gitAdapter() GitAdapter {
	if e != nil {
		return e.GitAdapter
	}
	return nil
}

func (e *HostEngine) baseEnv() []string {
	if e != nil && e.BaseEnv != nil {
		return e.BaseEnv()
	}
	return os.Environ()
}

func (e *HostEngine) defaultTimeout() time.Duration {
	if e == nil {
		return 0
	}
	return e.DefaultTimeout
}

// DetectPlatform reports the host GOOS/GOARCH without probing any container runtime.
func (e *HostEngine) DetectPlatform(ctx context.Context) (Platform, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return Platform{}, err
	}
	platform := Platform{OS: goruntime.GOOS, Arch: goruntime.GOARCH}
	if err := platform.Validate(); err != nil {
		return Platform{}, err
	}
	return platform, nil
}

// Exec runs command on the host in workDir, ignoring containerName. Caller env entries are merged
// over the sanitized host base environment. Non-zero exit codes are reported in ExecResult with a
// nil error; spawn failures and caller cancellation return an error.
func (e *HostEngine) Exec(ctx context.Context, containerName, workDir string, command []string, env map[string]string, stdin io.Reader) (ExecResult, error) {
	return e.ExecStream(ctx, containerName, workDir, command, env, stdin, nil, nil)
}

// ExecStream runs command on the host in workDir and mirrors its raw stdout/stderr into the
// supplied writers as the process produces them. Everything else matches Exec.
func (e *HostEngine) ExecStream(ctx context.Context, containerName, workDir string, command []string, env map[string]string, stdin io.Reader, stdoutStream, stderrStream io.Writer) (ExecResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return ExecResult{ExitCode: -1}, err
	}
	if len(command) == 0 || strings.TrimSpace(command[0]) == "" {
		return ExecResult{ExitCode: -1}, errors.New("host engine requires a non-empty command")
	}
	_ = containerName // host execution is containerless by design

	dir, err := resolveHostExecDir(workDir)
	if err != nil {
		return ExecResult{ExitCode: -1}, err
	}

	runCtx := ctx
	if e.defaultTimeout() > 0 {
		if _, hasDeadline := ctx.Deadline(); !hasDeadline {
			var cancel context.CancelFunc
			runCtx, cancel = context.WithTimeout(ctx, e.defaultTimeout())
			defer cancel()
		}
	}

	cmd := exec.CommandContext(runCtx, command[0], command[1:]...) //nolint:gosec // G204: host runtime intentionally executes the workflow-declared command argv
	cmd.Dir = dir
	cmd.Env = mergeHostEnv(mergeHostEnv(SanitizeHostBaseEnv(e.baseEnv()), env), e.deviceEnv())
	cmd.WaitDelay = 2 * time.Second
	if stdin != nil {
		cmd.Stdin = stdin
	}
	stdoutBuf := NewCappedBuffer(DefaultMaxCapturedStdioBytes + 1)
	stderrBuf := NewCappedBuffer(DefaultMaxCapturedStdioBytes + 1)
	var stdoutWriter io.Writer = stdoutBuf
	if stdoutStream != nil {
		stdoutWriter = io.MultiWriter(stdoutBuf, NewSafeStreamWriter(stdoutStream))
	}
	var stderrWriter io.Writer = stderrBuf
	if stderrStream != nil {
		stderrWriter = io.MultiWriter(stderrBuf, NewSafeStreamWriter(stderrStream))
	}
	cmd.Stdout = stdoutWriter
	cmd.Stderr = stderrWriter

	runErr := cmd.Run()
	result := newExecResult(stdoutBuf.String(), stderrBuf.String(), 0)
	if runErr == nil {
		return result, nil
	}
	if ctx.Err() != nil {
		result.ExitCode = -1
		return result, ctx.Err()
	}
	var exitErr *exec.ExitError
	if errors.As(runErr, &exitErr) {
		result.ExitCode = exitErr.ExitCode()
		return result, nil
	}
	result.ExitCode = -1
	return result, fmt.Errorf("run host command %q: %w", command[0], runErr)
}

func resolveHostExecDir(workDir string) (string, error) {
	trimmed := strings.TrimSpace(workDir)
	if trimmed == "" {
		return "", errors.New("host exec working directory is required")
	}
	if !filepath.IsAbs(trimmed) {
		return "", fmt.Errorf("host exec working directory %q must be absolute", workDir)
	}
	return filepath.Clean(trimmed), nil
}

// mergeHostEnv overlays env onto base. Overlay keys replace base entries case-insensitively while
// preserving base ordering; new keys are appended in sorted order for determinism.
func mergeHostEnv(base []string, overlay map[string]string) []string {
	if len(overlay) == 0 {
		return base
	}
	overlayKeyByUpper := make(map[string]string, len(overlay))
	for key := range overlay {
		overlayKeyByUpper[strings.ToUpper(key)] = key
	}
	applied := make(map[string]struct{}, len(overlay))
	out := make([]string, 0, len(base)+len(overlay))
	for _, entry := range base {
		key, _, hasValue := strings.Cut(entry, "=")
		if hasValue {
			if overlayKey, found := overlayKeyByUpper[strings.ToUpper(key)]; found {
				upper := strings.ToUpper(overlayKey)
				if _, done := applied[upper]; !done {
					out = append(out, overlayKey+"="+overlay[overlayKey])
					applied[upper] = struct{}{}
				}
				continue
			}
		}
		out = append(out, entry)
	}
	keys := make([]string, 0, len(overlay))
	for key := range overlay {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		upper := strings.ToUpper(key)
		if _, done := applied[upper]; done {
			continue
		}
		out = append(out, key+"="+overlay[key])
		applied[upper] = struct{}{}
	}
	return out
}

// HostDeviceEnv derives the CUDA device visibility overlay for a host-runtime execution. Only
// Linux is isolated: on Linux the key is always present, so a lease without an NVIDIA GPU sees
// zero cards instead of every card on the machine (an absent CUDA_VISIBLE_DEVICES means "all").
// Apple GPUs and any other vendor/type contribute no ids. Non-Linux hosts return nil so their
// environment is untouched.
func HostDeviceEnv(devices []model.AllocatedDevice, hostOS string) map[string]string {
	if hostOS != "linux" {
		return nil
	}
	ids := make([]string, 0, len(devices))
	for _, device := range devices {
		if device.Vendor != "nvidia" || device.Type != "gpu" {
			continue
		}
		ids = append(ids, device.ID)
	}
	return map[string]string{"CUDA_VISIBLE_DEVICES": strings.Join(ids, ",")}
}

// WithHostDeviceEnv returns base with its inherited CUDA_VISIBLE_DEVICES replaced (never
// duplicated) by HostDeviceEnv's derivation. The comparison is case-insensitive so a lowercase
// parent entry cannot survive next to the injected one and leak the host GPU set.
func WithHostDeviceEnv(base []string, devices []model.AllocatedDevice, hostOS string) []string {
	return mergeHostEnv(base, HostDeviceEnv(devices, hostOS))
}

// deviceEnv is the lease overlay Exec applies last, so neither an inherited variable nor a tool's
// own env_refs can widen or hide the leased device set.
func (e *HostEngine) deviceEnv() map[string]string {
	if e == nil || !e.deviceScoped {
		return nil
	}
	return HostDeviceEnv(e.allocatedDevices, goruntime.GOOS)
}

// RunGatekeepers sequentially executes each gatekeeper directly on the host. Semantics mirror
// PodmanEngine.RunGatekeepers: per-gatekeeper timeout and ExpectExitCode, and for
// RequireCleanTree a pre/post snapshot that rejects and restores any introduced workspace change.
// StartManagedContainer always fails on the host engine: a shared long-lived managed container is
// a container-runtime concept, so a host worker must never silently pretend one exists.
func (e *HostEngine) StartManagedContainer(ctx context.Context, spec ManagedContainerSpec) (ManagedContainerHandle, error) {
	return ManagedContainerHandle{}, errors.New("host engine cannot start a managed container; use a container sandbox runtime")
}

// ReapProcesses is a no-op for host execution: host rounds spawn no long-lived node container.
func (e *HostEngine) ReapProcesses(ctx context.Context, containerName string) error {
	if strings.TrimSpace(containerName) != "" {
		return fmt.Errorf("host engine cannot reap processes in container %q", containerName)
	}
	return nil
}

// StopManagedContainer is a no-op for host execution.
func (e *HostEngine) StopManagedContainer(ctx context.Context, containerName string) error {
	if strings.TrimSpace(containerName) != "" {
		return fmt.Errorf("host engine cannot stop container %q", containerName)
	}
	return nil
}

func (e *HostEngine) RunGatekeepers(ctx context.Context, spec GatekeeperRunSpec, gatekeepers []corespec.GatekeeperConfig) (*GatekeeperFailure, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if len(gatekeepers) == 0 {
		return nil, nil
	}
	if err := spec.Sandbox.Validate(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(spec.HostWorkspaceDir) == "" {
		return nil, errors.New("gatekeeper host workspace directory is required")
	}

	ga := e.gitAdapter()
	baseEnv := WithHostDeviceEnv(SanitizeHostBaseEnv(e.baseEnv()), spec.AllocatedDevices, goruntime.GOOS)
	for _, gk := range gatekeepers {
		failure, err := e.runHostGatekeeper(ctx, spec, gk, ga, baseEnv)
		if err != nil || failure != nil {
			return failure, err
		}
	}

	return nil, nil
}

func (e *HostEngine) runHostGatekeeper(
	ctx context.Context,
	spec GatekeeperRunSpec,
	gk corespec.GatekeeperConfig,
	ga GitAdapter,
	baseEnv []string,
) (*GatekeeperFailure, error) {
	timeout, workDir, cmd, err := validateHostGatekeeper(spec, gk)
	if err != nil {
		return nil, err
	}
	snap, err := captureHostGatekeeperSnapshot(ctx, ga, spec, gk)
	if err != nil {
		return nil, err
	}

	gkCtx, cancel := context.WithTimeout(ctx, timeout)
	stdout, stderr, exitCode, runErr := runHostCommand(gkCtx, workDir, cmd, baseEnv)
	timedOut := errors.Is(gkCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil
	cancel()
	if ctx.Err() != nil {
		discardHostGatekeeperSnapshot(context.Background(), snap, ga)
		return nil, ctx.Err()
	}
	if isNonExitCommandFailure(runErr, timedOut, exitCode) {
		discardHostGatekeeperSnapshot(ctx, snap, ga)
		return nil, fmt.Errorf("run gatekeeper %q: %w", gk.Name, runErr)
	}

	dirtyFiles, err := reconcileHostGatekeeperSnapshot(ctx, snap, ga)
	if err != nil {
		return nil, fmt.Errorf("verify/restore clean worktree after gatekeeper %q: %w", gk.Name, err)
	}
	return hostGatekeeperOutcome(spec, gk, cmd, stdout, stderr, exitCode, timedOut, dirtyFiles), nil
}

func validateHostGatekeeper(spec GatekeeperRunSpec, gk corespec.GatekeeperConfig) (time.Duration, string, []string, error) {
	if len(gk.Command) == 0 || strings.TrimSpace(gk.Command[0]) == "" {
		return 0, "", nil, fmt.Errorf("gatekeeper %q command must not be empty", gk.Name)
	}
	timeout, err := time.ParseDuration(gk.Timeout)
	if err != nil || timeout <= 0 {
		return 0, "", nil, fmt.Errorf("gatekeeper %q timeout %q must be a positive duration", gk.Name, gk.Timeout)
	}
	workDir, err := ResolveHostWorkingDir(spec.HostWorkspaceDir, gk.WorkingDir)
	if err != nil {
		return 0, "", nil, fmt.Errorf("gatekeeper %q working_dir: %w", gk.Name, err)
	}
	cmd := RelocateContainerCommandArgsForHost(gk.Command, ContainerCommandDirs{
		BundleDir:    spec.BundleDir,
		ImportsDir:   spec.ImportsDir,
		ArtifactsDir: spec.ArtifactsDir,
	}, spec.HostWorkspaceDir)
	return timeout, workDir, cmd, nil
}

func captureHostGatekeeperSnapshot(
	ctx context.Context,
	ga GitAdapter,
	spec GatekeeperRunSpec,
	gk corespec.GatekeeperConfig,
) (*workspaceSnapshot, error) {
	if !gk.RequireCleanTree {
		return nil, nil
	}
	if ga == nil {
		return nil, fmt.Errorf("gatekeeper %q requires a git adapter for require_clean_worktree", gk.Name)
	}
	snap, err := captureWorkspaceSnapshot(ctx, ga, spec.HostWorkspaceDir)
	if err != nil {
		return nil, fmt.Errorf("snapshot pre-gatekeeper workspace for %q: %w", gk.Name, err)
	}
	return snap, nil
}

func isNonExitCommandFailure(runErr error, timedOut bool, exitCode int) bool {
	if runErr == nil || timedOut {
		return false
	}
	var exitErr *exec.ExitError
	return !errors.As(runErr, &exitErr) && exitCode < 0
}

func discardHostGatekeeperSnapshot(ctx context.Context, snap *workspaceSnapshot, ga GitAdapter) {
	if snap == nil {
		return
	}
	_, _ = snap.reconcileAndRestore(ctx, ga)
	snap.cleanup()
}

func reconcileHostGatekeeperSnapshot(ctx context.Context, snap *workspaceSnapshot, ga GitAdapter) ([]string, error) {
	if snap == nil {
		return nil, nil
	}
	dirtyFiles, err := snap.reconcileAndRestore(ctx, ga)
	snap.cleanup()
	return dirtyFiles, err
}

func hostGatekeeperOutcome(
	spec GatekeeperRunSpec,
	gk corespec.GatekeeperConfig,
	cmd []string,
	stdout, stderr string,
	exitCode int,
	timedOut bool,
	dirtyFiles []string,
) *GatekeeperFailure {
	if timedOut || exitCode != gk.ExpectExitCode {
		return newGatekeeperFailure(GatekeeperFailure{
			Name:             gk.Name,
			Command:          slices.Clone(cmd),
			ExitCode:         exitCode,
			ExpectedExitCode: gk.ExpectExitCode,
			TimedOut:         timedOut,
			DirtyFiles:       dirtyFiles,
			Stdout:           stdout,
			Stderr:           stderr,
		})
	}
	if gatekeeperGoTestMatchedZeroTests(gk, stdout, stderr) {
		return newGoTestRunZeroMatchFailure(gk, cmd, exitCode, stdout, stderr, dirtyFiles)
	}
	if len(dirtyFiles) > 0 {
		return newGatekeeperFailure(GatekeeperFailure{
			Name:             gk.Name,
			Command:          slices.Clone(cmd),
			ExitCode:         exitCode,
			ExpectedExitCode: gk.ExpectExitCode,
			TimedOut:         timedOut,
			DirtyFiles:       dirtyFiles,
			Stdout:           stdout,
			Stderr:           stderr,
		})
	}
	appendGatekeeperResult(spec, gk.Name, exitCode, stdout, stderr)
	return nil
}

func runHostCommand(ctx context.Context, workDir string, command []string, env []string) (string, string, int, error) {
	cmd := exec.CommandContext(ctx, command[0], command[1:]...) //nolint:gosec // G204: host runtime intentionally executes the workflow-declared command argv
	cmd.Dir = workDir
	cmd.Env = env
	cmd.WaitDelay = 2 * time.Second
	var stdoutBuf, stderrBuf bytes.Buffer
	cmd.Stdout = &stdoutBuf
	cmd.Stderr = &stderrBuf

	runErr := cmd.Run()
	exitCode := 0
	if runErr != nil {
		var exitErr *exec.ExitError
		if errors.As(runErr, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			exitCode = -1
		}
	}
	return stdoutBuf.String(), stderrBuf.String(), exitCode, runErr
}
