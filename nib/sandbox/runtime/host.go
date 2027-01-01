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
)

// hostEnvStripKeys are the exact, case-insensitive environment keys removed before launching a
// host subprocess (harness plugin, command, or tool). They either carry control-plane credentials,
// select plugin binaries, or redirect git away from the workspace repository.
var hostEnvStripKeys = map[string]struct{}{
	"APP_API_TOKEN":       {},
	"NIB_API_TOKEN":       {},
	"NIB_HARNESS_PLUGIN":  {},
	"GIT_DIR":             {},
	"GIT_WORK_TREE":       {},
	"GIT_INDEX_FILE":      {},
	"GIT_TERMINAL_PROMPT": {},
}

// hostEnvStripPrefixes are reserved environment prefixes removed before launching a host subprocess.
var hostEnvStripPrefixes = []string{"NIB_TOOL_", "PLUGIN_"}

// SanitizeHostBaseEnv returns environ minus control-plane and git tokens, preserving order and
// values.
// Keys are compared case-insensitively because Windows environment variables are case-insensitive.
// PATH, SYSTEMROOT, USERPROFILE, and HOME are never removed. Entries without "=" are preserved.
func SanitizeHostBaseEnv(environ []string) []string {
	return SanitizeHostBaseEnvWithPolicy(environ, nil, nil)
}

// SanitizeHostBaseEnvWithPolicy returns environ minus the default control-plane/git tokens plus
// any caller-supplied extra keys and prefixes. Extra keys and prefixes are compared
// case-insensitively and never remove PATH, SYSTEMROOT, USERPROFILE, or HOME.
func SanitizeHostBaseEnvWithPolicy(environ, extraKeys, extraPrefixes []string) []string {
	extraKeySet := make(map[string]struct{}, len(extraKeys))
	for _, key := range extraKeys {
		upper := strings.ToUpper(strings.TrimSpace(key))
		if upper != "" {
			extraKeySet[upper] = struct{}{}
		}
	}
	extraPrefixesUpper := make([]string, 0, len(extraPrefixes))
	for _, prefix := range extraPrefixes {
		upper := strings.ToUpper(prefix)
		if upper != "" {
			extraPrefixesUpper = append(extraPrefixesUpper, upper)
		}
	}
	out := make([]string, 0, len(environ))
	for _, entry := range environ {
		key, _, hasValue := strings.Cut(entry, "=")
		if hasValue && shouldStripHostEnvKey(key, extraKeySet, extraPrefixesUpper) {
			continue
		}
		out = append(out, entry)
	}
	return out
}

func shouldStripHostEnvKey(key string, extraKeys map[string]struct{}, extraPrefixes []string) bool {
	upper := strings.ToUpper(key)
	if _, found := hostEnvStripKeys[upper]; found {
		return true
	}
	if _, found := extraKeys[upper]; found {
		return true
	}
	for _, prefix := range hostEnvStripPrefixes {
		if strings.HasPrefix(upper, prefix) {
			return true
		}
	}
	for _, prefix := range extraPrefixes {
		if strings.HasPrefix(upper, prefix) {
			return true
		}
	}
	return false
}

// ResolveHostWorkingDir resolves a command/tool working_dir under hostWorkspaceDir. Absolute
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
	GitAdapter            GitAdapter
	BaseEnv               func() []string
	DefaultTimeout        time.Duration
	ExtraStripEnvKeys     []string
	ExtraStripEnvPrefixes []string
}

// HostEngine implements Engine by running commands directly on the host without a container.
type HostEngine struct {
	GitAdapter GitAdapter
	BaseEnv    func() []string
	// extraStripEnvKeys/extraStripEnvPrefixes extend the default host environment strip policy.
	extraStripEnvKeys     []string
	extraStripEnvPrefixes []string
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
	clone.extraStripEnvKeys = append([]string(nil), e.extraStripEnvKeys...)
	clone.extraStripEnvPrefixes = append([]string(nil), e.extraStripEnvPrefixes...)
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
		GitAdapter:            ga,
		BaseEnv:               baseEnv,
		extraStripEnvKeys:     append([]string(nil), opts.ExtraStripEnvKeys...),
		extraStripEnvPrefixes: append([]string(nil), opts.ExtraStripEnvPrefixes...),
		DefaultTimeout:        opts.DefaultTimeout,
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

func (e *HostEngine) sanitizeBaseEnv(environ []string) []string {
	if e == nil {
		return SanitizeHostBaseEnv(environ)
	}
	return SanitizeHostBaseEnvWithPolicy(environ, e.extraStripEnvKeys, e.extraStripEnvPrefixes)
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
	cmd.Env = mergeHostEnv(mergeHostEnv(e.sanitizeBaseEnv(e.baseEnv()), env), e.deviceEnv())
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

// RunCommands sequentially executes each command directly on the host. Semantics mirror
// PodmanEngine.RunCommands: per-command timeout and ExpectExitCode, and for
// RequireCleanWorktree a pre/post snapshot that rejects and restores any introduced workspace change.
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

func (e *HostEngine) RunCommands(ctx context.Context, spec CommandBatchSpec) (*CommandFailure, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if len(spec.Commands) == 0 {
		return nil, nil
	}
	if err := spec.Sandbox.Validate(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(spec.HostWorkspaceDir) == "" {
		return nil, errors.New("command host workspace directory is required")
	}
	if _, err := ResolveCommandContainerPrefix(spec.ContainerPrefix); err != nil {
		return nil, err
	}

	ga := e.gitAdapter()
	baseEnv := WithHostDeviceEnv(e.sanitizeBaseEnv(e.baseEnv()), spec.AllocatedDevices, goruntime.GOOS)
	for _, command := range spec.Commands {
		failure, err := e.runHostCommandSpec(ctx, spec, command, ga, baseEnv)
		if err != nil || failure != nil {
			return failure, err
		}
	}

	return nil, nil
}

func (e *HostEngine) runHostCommandSpec(
	ctx context.Context,
	spec CommandBatchSpec,
	command CommandSpec,
	ga GitAdapter,
	baseEnv []string,
) (*CommandFailure, error) {
	timeout, workDir, cmd, err := validateHostCommand(spec, command)
	if err != nil {
		return nil, err
	}
	snap, err := captureHostCommandSnapshot(ctx, ga, spec, command)
	if err != nil {
		return nil, err
	}

	commandCtx, cancel := context.WithTimeout(ctx, timeout)
	stdout, stderr, exitCode, runErr := runHostCommand(commandCtx, workDir, cmd, baseEnv)
	timedOut := errors.Is(commandCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil
	cancel()
	if ctx.Err() != nil {
		discardHostCommandSnapshot(context.Background(), snap, ga)
		return nil, ctx.Err()
	}
	if isNonExitCommandFailure(runErr, timedOut, exitCode) {
		discardHostCommandSnapshot(ctx, snap, ga)
		return nil, fmt.Errorf("run command %q: %w", command.Name, runErr)
	}

	dirtyFiles, err := reconcileHostCommandSnapshot(ctx, snap, ga)
	if err != nil {
		return nil, fmt.Errorf("verify/restore clean worktree after command %q: %w", command.Name, err)
	}
	return hostCommandOutcome(spec, command, cmd, stdout, stderr, exitCode, timedOut, dirtyFiles), nil
}

func validateHostCommand(spec CommandBatchSpec, command CommandSpec) (time.Duration, string, []string, error) {
	if len(command.Command) == 0 || strings.TrimSpace(command.Command[0]) == "" {
		return 0, "", nil, fmt.Errorf("command %q command must not be empty", command.Name)
	}
	timeout, err := time.ParseDuration(command.Timeout)
	if err != nil || timeout <= 0 {
		return 0, "", nil, fmt.Errorf("command %q timeout %q must be a positive duration", command.Name, command.Timeout)
	}
	workDir, err := ResolveHostWorkingDir(spec.HostWorkspaceDir, command.WorkingDir)
	if err != nil {
		return 0, "", nil, fmt.Errorf("command %q working_dir: %w", command.Name, err)
	}
	cmd := RelocateContainerCommandArgsForHost(command.Command, ContainerCommandDirs{
		BundleDir:    spec.BundleDir,
		ImportsDir:   spec.ImportsDir,
		ArtifactsDir: spec.ArtifactsDir,
	}, spec.HostWorkspaceDir)
	return timeout, workDir, cmd, nil
}

func captureHostCommandSnapshot(
	ctx context.Context,
	ga GitAdapter,
	spec CommandBatchSpec,
	command CommandSpec,
) (*workspaceSnapshot, error) {
	if !command.RequireCleanWorktree {
		return nil, nil
	}
	if ga == nil {
		return nil, fmt.Errorf("command %q requires a git adapter for require_clean_worktree", command.Name)
	}
	snap, err := captureWorkspaceSnapshotWithEphemeral(
		ctx, ga, spec.HostWorkspaceDir, spec.EphemeralWritablePaths,
		ReservedControlDirNamesForRoot(spec.ContainerRoot),
	)
	if err != nil {
		return nil, fmt.Errorf("snapshot pre-command workspace for %q: %w", command.Name, err)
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

func discardHostCommandSnapshot(ctx context.Context, snap *workspaceSnapshot, ga GitAdapter) {
	if snap == nil {
		return
	}
	_, _ = snap.reconcileAndRestore(ctx, ga)
	snap.cleanup()
}

func reconcileHostCommandSnapshot(ctx context.Context, snap *workspaceSnapshot, ga GitAdapter) ([]string, error) {
	if snap == nil {
		return nil, nil
	}
	dirtyFiles, err := snap.reconcileAndRestore(ctx, ga)
	snap.cleanup()
	return dirtyFiles, err
}

func hostCommandOutcome(
	spec CommandBatchSpec,
	command CommandSpec,
	cmd []string,
	stdout, stderr string,
	exitCode int,
	timedOut bool,
	dirtyFiles []string,
) *CommandFailure {
	if timedOut || exitCode != command.ExpectExitCode {
		return newCommandFailure(CommandFailure{
			CommandName: command.Name,
			Command:     slices.Clone(cmd),
			ExitCode:    exitCode,
			Expected:    command.ExpectExitCode,
			TimedOut:    timedOut,
			DirtyPaths:  dirtyFiles,
			Stdout:      stdout,
			Stderr:      stderr,
		})
	}
	if commandGoTestMatchedZeroTests(command, stdout, stderr) {
		return newGoTestRunZeroMatchFailure(command, cmd, exitCode, stdout, stderr, dirtyFiles)
	}
	if len(dirtyFiles) > 0 {
		return newCommandFailure(CommandFailure{
			CommandName: command.Name,
			Command:     slices.Clone(cmd),
			ExitCode:    exitCode,
			Expected:    command.ExpectExitCode,
			TimedOut:    timedOut,
			DirtyPaths:  dirtyFiles,
			Stdout:      stdout,
			Stderr:      stderr,
		})
	}
	appendCommandResult(spec, command.Name, exitCode, stdout, stderr)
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
