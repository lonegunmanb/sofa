package runtime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os/exec"
	"path"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/google/uuid"
	"github.com/lonegunmanb/sofa/nib/brand"
	"github.com/lonegunmanb/sofa/nib/model"
)

// GenericContainerSpec describes a detached container without a managed workspace.
type GenericContainerSpec struct {
	// Brand controls the generated container name. Zero defaults to the engine brand.
	Brand            brand.Config
	ContainerName    string
	Backend          ContainerBackend
	Image            string
	Command          []string
	Args             []string
	KeepAlive        bool
	WorkingDir       string
	Env              map[string]string
	Labels           map[string]string
	Network          string
	Mounts           []BindMount
	ExposePorts      []uint32
	MilliCPU         int64
	MemoryBytes      uint64
	AllocatedDevices []model.AllocatedDevice
}

// GenericContainerResult identifies the container and its published endpoints.
type GenericContainerResult struct {
	ContainerName  string
	ForwardedPorts map[uint32]uint32
	ContainerIP    string
}

// GenericSandboxEngine is the optional capability for host-managed generic sandboxes.
type GenericSandboxEngine interface {
	CreateSandboxNetwork(ctx context.Context, backend ContainerBackend, name string) error
	RemoveSandboxNetwork(ctx context.Context, backend ContainerBackend, name string) error
	StartSandboxDinDSidecar(ctx context.Context, spec GenericDinDSpec) (GenericDinDHandle, error)
	StopSandboxDinDSidecar(ctx context.Context, handle GenericDinDHandle) error
	StartGenericContainer(ctx context.Context, spec GenericContainerSpec) (GenericContainerResult, error)
	ExecStreamRaw(ctx context.Context, containerName, workDir string, command []string, env map[string]string, stdin io.Reader, stdout, stderr io.Writer) (ExecResult, error)
	RemoveContainer(ctx context.Context, containerName string) error
}

var _ GenericSandboxEngine = (*PodmanEngine)(nil)

// StartGenericContainer starts a detached container with the supplied spec.
func (e *PodmanEngine) StartGenericContainer(ctx context.Context, spec GenericContainerSpec) (GenericContainerResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := validateGenericContainerSpec(spec); err != nil {
		return GenericContainerResult{}, err
	}
	containerName := strings.TrimSpace(spec.ContainerName)
	if containerName == "" {
		containerName = e.effectiveBrand(spec.Brand).AppName + "-ctr-" + uuid.NewString()[:12]
	} else if err := validateGenericName(containerName, "container"); err != nil {
		return GenericContainerResult{}, err
	}
	ports, _ := validateGenericExposePorts(spec.ExposePorts)
	if len(ports) > 0 && spec.Backend.CLIBin == "nerdctl" {
		nerdctlPortAllocMu.Lock()
		defer nerdctlPortAllocMu.Unlock()
	}
	args, err := buildGenericContainerRunArgs(spec, containerName, ports)
	if err != nil {
		return GenericContainerResult{}, err
	}
	attempt, err := e.reserveContainerAttempt(containerName, spec.Backend)
	if err != nil {
		return GenericContainerResult{}, err
	}
	if err := e.startGenericContainerRun(ctx, spec, attempt, args); err != nil {
		return GenericContainerResult{}, err
	}
	result, err := e.collectGenericContainerResult(ctx, spec, containerName, ports)
	if err != nil {
		return GenericContainerResult{}, e.rollbackGenericContainer(attempt, err)
	}
	if !e.ownsContainerAttempt(attempt) {
		return GenericContainerResult{}, e.fencedContainerStartError(attempt)
	}
	return result, nil
}

// ExecStreamRaw executes a command and streams both output channels.
func (e *PodmanEngine) ExecStreamRaw(ctx context.Context, containerName, workDir string, command []string, env map[string]string, stdin io.Reader, stdout, stderr io.Writer) (ExecResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(containerName) == "" {
		return ExecResult{ExitCode: -1}, errors.New("container name is required for exec")
	}
	if len(command) == 0 || strings.TrimSpace(command[0]) == "" {
		return ExecResult{ExitCode: -1}, errors.New("exec command must not be empty")
	}
	if err := validateGenericContainerPath(workDir); err != nil {
		return ExecResult{ExitCode: -1}, err
	}
	args := []string{"exec", "-i"}
	if workDir != "" {
		args = append(args, "-w", workDir)
	}
	for _, key := range slices.Sorted(maps.Keys(env)) {
		args = append(args, "-e", key+"="+env[key])
	}
	args = append(args, containerName)
	args = append(args, command...)
	stdoutBuf := NewCappedBuffer(DefaultMaxCapturedStdioBytes + 1)
	stderrBuf := NewCappedBuffer(DefaultMaxCapturedStdioBytes + 1)
	exitCode, runErr := e.runRawExec(ctx, e.containerBin(containerName), args, stdin,
		genericExecWriter(stdoutBuf, stdout), genericExecWriter(stderrBuf, stderr))
	result := ExecResult{ExitCode: exitCode, Stdout: stdoutBuf.String(), Stderr: stderrBuf.String()}
	if runErr == nil {
		return result, nil
	}
	if ctx.Err() != nil {
		return result, ctx.Err()
	}
	var exitErr *exec.ExitError
	if errors.As(runErr, &exitErr) || exitCode >= 0 {
		return result, nil
	}
	result.ExitCode = -1
	return result, fmt.Errorf("container exec %q: %w", containerName, runErr)
}

func validateGenericContainerSpec(spec GenericContainerSpec) error {
	if err := validateGenericSandboxBackend(spec.Backend); err != nil {
		return err
	}
	if err := validateGenericContainerImage(spec.Image); err != nil {
		return err
	}
	if len(spec.Command) > 0 && strings.TrimSpace(spec.Command[0]) == "" {
		return errors.New("generic container command entrypoint must not be empty")
	}
	if err := validateGenericContainerPath(spec.WorkingDir); err != nil {
		return err
	}
	if _, err := validateGenericExposePorts(spec.ExposePorts); err != nil {
		return err
	}
	if err := validateGenericEnvMap(spec.Env, "env"); err != nil {
		return err
	}
	if err := validateGenericEnvMap(spec.Labels, "label"); err != nil {
		return err
	}
	_, err := deviceRunArgs(spec.AllocatedDevices)
	return err
}

func validateGenericContainerPath(raw string) error {
	if raw == "" {
		return nil
	}
	if strings.ContainsAny(raw, "\\\x00\r\n") {
		return fmt.Errorf("container path %q contains forbidden characters", raw)
	}
	if !strings.HasPrefix(raw, "/") {
		return fmt.Errorf("container path %q must be an absolute POSIX path", raw)
	}
	if path.Clean(raw) != raw {
		return fmt.Errorf("container path %q must be clean", raw)
	}
	for _, segment := range strings.Split(strings.TrimPrefix(raw, "/"), "/") {
		if segment == ".." || segment == "." {
			return fmt.Errorf("container path %q must not contain %q segments", raw, segment)
		}
	}
	return nil
}

func validateGenericExposePorts(ports []uint32) ([]uint32, error) {
	if len(ports) == 0 {
		return nil, nil
	}
	unique := slices.Clone(ports)
	for _, port := range unique {
		if port == 0 || port > 65535 {
			return nil, fmt.Errorf("exposed port %d must be in 1..65535", port)
		}
	}
	slices.Sort(unique)
	return slices.Compact(unique), nil
}

func validateGenericEnvMap(entries map[string]string, kind string) error {
	for _, key := range slices.Sorted(maps.Keys(entries)) {
		value := entries[key]
		if key == "" {
			return fmt.Errorf("%s key must not be empty", kind)
		}
		if strings.ContainsAny(key, "=\x00\r\n") {
			return fmt.Errorf("%s key %q contains forbidden characters", kind, key)
		}
		if strings.ContainsAny(value, "\x00\r\n") {
			return fmt.Errorf("%s value for %q contains forbidden characters", kind, key)
		}
	}
	return nil
}

func validateGenericName(name, kind string) error {
	if strings.TrimSpace(name) == "" {
		return fmt.Errorf("%s name is required", kind)
	}
	if strings.ContainsAny(name, " \t\r\n\x00") {
		return fmt.Errorf("%s name %q must not contain whitespace or control characters", kind, name)
	}
	return nil
}

func buildGenericContainerRunArgs(spec GenericContainerSpec, containerName string, ports []uint32) ([]string, error) {
	args := []string{"run", "-d"}
	if spec.Backend.OCIRuntime != "" {
		args = append(args, "--runtime", spec.Backend.OCIRuntime)
	}
	if spec.Backend.DisablePodmanHTTPProxy {
		args = append(args, "--http-proxy=false")
	}
	args = append(args, "--name", containerName)
	if spec.WorkingDir != "" {
		args = append(args, "-w", spec.WorkingDir)
	}
	if network := strings.TrimSpace(spec.Network); network != "" {
		args = append(args, "--network", network)
	}
	var err error
	if args, err = appendGenericKeyValueFlags(args, "-e", spec.Env); err != nil {
		return nil, err
	}
	if args, err = appendGenericKeyValueFlags(args, "-l", spec.Labels); err != nil {
		return nil, err
	}
	for _, mount := range spec.Mounts {
		args = appendBindMountArg(args, mount)
	}
	for _, port := range ports {
		args = append(args, "-p", fmt.Sprintf("127.0.0.1::%d", port))
	}
	if spec.MilliCPU > 0 {
		args = append(args, "--cpus", strconv.FormatFloat(float64(spec.MilliCPU)/1000, 'f', -1, 64))
	}
	if spec.MemoryBytes > 0 {
		args = append(args, "--memory", strconv.FormatUint(spec.MemoryBytes, 10)+"b")
	}
	deviceArgs, err := deviceRunArgs(spec.AllocatedDevices)
	if err != nil {
		return nil, err
	}
	args = append(args, deviceArgs...)
	entrypoint, tail := genericContainerEntrypoint(spec)
	if entrypoint != "" {
		args = append(args, "--entrypoint", entrypoint)
	}
	args = append(args, spec.Image)
	args = append(args, tail...)
	return args, nil
}

func appendGenericKeyValueFlags(args []string, flag string, entries map[string]string) ([]string, error) {
	if len(entries) == 0 {
		return args, nil
	}
	kind := "env"
	if flag == "-l" {
		kind = "label"
	}
	if err := validateGenericEnvMap(entries, kind); err != nil {
		return nil, err
	}
	for _, key := range slices.Sorted(maps.Keys(entries)) {
		args = append(args, flag, key+"="+entries[key])
	}
	return args, nil
}

func genericContainerEntrypoint(spec GenericContainerSpec) (string, []string) {
	if len(spec.Command) > 0 {
		tail := append(slices.Clone(spec.Command[1:]), spec.Args...)
		return spec.Command[0], tail
	}
	if spec.KeepAlive && len(spec.Args) == 0 {
		return "/bin/sh", []string{"-c", NodeContainerBlockingScript}
	}
	return "", slices.Clone(spec.Args)
}

func (e *PodmanEngine) collectGenericContainerResult(ctx context.Context, spec GenericContainerSpec, containerName string, ports []uint32) (GenericContainerResult, error) {
	result := GenericContainerResult{ContainerName: containerName}
	if len(ports) > 0 {
		result.ForwardedPorts = make(map[uint32]uint32, len(ports))
		for _, port := range ports {
			addr, err := e.Port(ctx, containerName, int(port))
			if err != nil {
				return GenericContainerResult{}, fmt.Errorf("resolve forwarded port %d for container %q: %w", port, containerName, err)
			}
			hostPort, err := parseGenericHostPort(addr)
			if err != nil {
				return GenericContainerResult{}, fmt.Errorf("parse forwarded port %d for container %q: %w", port, containerName, err)
			}
			result.ForwardedPorts[port] = hostPort
		}
	}
	network := strings.TrimSpace(spec.Network)
	if network != "" && network != "none" && network != "host" {
		ip, err := e.probeGenericContainerIP(ctx, spec.Backend, containerName)
		if err != nil {
			return GenericContainerResult{}, err
		}
		result.ContainerIP = ip
	}
	return result, nil
}

func parseGenericHostPort(addr string) (uint32, error) {
	_, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return 0, err
	}
	port, err := strconv.ParseUint(portStr, 10, 32)
	if err != nil || port == 0 || port > 65535 {
		return 0, fmt.Errorf("invalid loopback host port in %q", addr)
	}
	return uint32(port), nil
}

func (e *PodmanEngine) probeGenericContainerIP(ctx context.Context, backend ContainerBackend, containerName string) (string, error) {
	stdout, stderr, _, err := e.cmdRunner().Run(ctx, backend.CLIBin,
		[]string{"inspect", "--format", isolatedSidecarIPFormat, containerName}, nil)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return "", ctxErr
		}
		return "", fmt.Errorf("inspect container %q address: %w (%s)", containerName, err, strings.TrimSpace(stderr))
	}
	ip, _ := parseIsolatedSidecarIP(stdout)
	return ip, nil
}

type containerAttempt struct {
	name    string
	seq     uint64
	backend ContainerBackend
}

func (e *PodmanEngine) reserveContainerAttempt(name string, backend ContainerBackend) (containerAttempt, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return containerAttempt{}, errors.New("container name is required")
	}
	if e == nil {
		return containerAttempt{}, errors.New("podman engine is nil")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.reserveContainerLocked(name, backend)
}

func (e *PodmanEngine) reserveContainerLocked(name string, backend ContainerBackend) (containerAttempt, error) {
	if _, exists := e.containers[name]; exists {
		return containerAttempt{}, fmt.Errorf("container %q is already owned", name)
	}
	if _, exists := e.sidecars[name]; exists {
		return containerAttempt{}, fmt.Errorf("sidecar %q is already owned", name)
	}
	if _, exists := globalContainerBackends.Load(name); exists {
		return containerAttempt{}, fmt.Errorf("container %q is already owned", name)
	}
	if e.containers == nil {
		e.containers = map[string]ContainerBackend{}
	}
	if e.containerSeq == nil {
		e.containerSeq = map[string]uint64{}
	}
	e.nextContainerSeq++
	attempt := containerAttempt{name: name, seq: e.nextContainerSeq, backend: backend}
	e.containers[name] = backend
	e.containerSeq[name] = attempt.seq
	globalContainerBackends.Store(name, backend)
	return attempt, nil
}

func (e *PodmanEngine) ownsContainerAttempt(attempt containerAttempt) bool {
	if e == nil || attempt.name == "" || attempt.seq == 0 {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	seq, ok := e.containerSeq[attempt.name]
	return ok && seq == attempt.seq
}

func (e *PodmanEngine) releaseContainerAttempt(attempt containerAttempt) {
	if e == nil || attempt.name == "" {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	seq, ok := e.containerSeq[attempt.name]
	if !ok || seq != attempt.seq {
		return
	}
	delete(e.containers, attempt.name)
	delete(e.containerSeq, attempt.name)
	if value, ok := globalContainerBackends.Load(attempt.name); ok {
		if backend, ok := value.(ContainerBackend); ok && backend == attempt.backend {
			globalContainerBackends.Delete(attempt.name)
		}
	}
}

// cleanupContainerAttempt reconciles an in-flight start with the ledger and removes only the
// container owned by this exact attempt, using a fresh bounded context. A newer attempt is never
// touched, and failed cleanup leaves ownership available for a retry.
func (e *PodmanEngine) cleanupContainerAttempt(attempt containerAttempt) error {
	if e == nil || attempt.name == "" {
		return nil
	}
	cleanupCtx, cancel := e.cleanupContext()
	defer cancel()
	if err := e.restoreContainerAttempt(attempt); err != nil {
		return err
	}
	return e.RemoveContainer(cleanupCtx, attempt.name)
}

func (e *PodmanEngine) restoreContainerAttempt(attempt containerAttempt) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if seq, ok := e.containerSeq[attempt.name]; ok {
		if seq != attempt.seq {
			return fmt.Errorf("container %q was taken over by a newer attempt", attempt.name)
		}
		return nil
	}
	if _, exists := e.containers[attempt.name]; exists {
		return fmt.Errorf("container %q was taken over by a newer attempt", attempt.name)
	}
	if _, exists := e.sidecars[attempt.name]; exists {
		return fmt.Errorf("container %q was taken over by a newer sidecar", attempt.name)
	}
	if _, exists := globalContainerBackends.Load(attempt.name); exists {
		return fmt.Errorf("container %q was taken over by a newer attempt", attempt.name)
	}
	if e.containers == nil {
		e.containers = map[string]ContainerBackend{}
	}
	if e.containerSeq == nil {
		e.containerSeq = map[string]uint64{}
	}
	e.containers[attempt.name] = attempt.backend
	e.containerSeq[attempt.name] = attempt.seq
	globalContainerBackends.Store(attempt.name, attempt.backend)
	return nil
}

func (e *PodmanEngine) startGenericContainerRun(ctx context.Context, spec GenericContainerSpec, attempt containerAttempt, args []string) error {
	_, stderr, _, runErr := e.cmdRunner().Run(ctx, spec.Backend.CLIBin, args, nil)
	if runErr != nil {
		if isGenericNameConflict(stderr, runErr) {
			e.releaseContainerAttempt(attempt)
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			return fmt.Errorf("start generic container %q: %w (%s)", attempt.name, runErr, strings.TrimSpace(stderr))
		}
		baseErr := fmt.Errorf("start generic container %q: %w (%s)", attempt.name, runErr, strings.TrimSpace(stderr))
		if ctxErr := ctx.Err(); ctxErr != nil {
			baseErr = ctxErr
		}
		if cleanupErr := e.cleanupContainerAttempt(attempt); cleanupErr != nil {
			return errors.Join(baseErr, fmt.Errorf("reconcile generic container %q: %w", attempt.name, cleanupErr))
		}
		return baseErr
	}
	if !e.ownsContainerAttempt(attempt) {
		return e.fencedContainerStartError(attempt)
	}
	return nil
}

func (e *PodmanEngine) fencedContainerStartError(attempt containerAttempt) error {
	cause := fmt.Errorf("start generic container %q: start was fenced by emergency cleanup", attempt.name)
	if cleanupErr := e.cleanupContainerAttempt(attempt); cleanupErr != nil {
		return errors.Join(cause, fmt.Errorf("clean up fenced container %q: %w", attempt.name, cleanupErr))
	}
	return cause
}

func isGenericNameConflict(stderr string, runErr error) bool {
	text := strings.ToLower(stderr)
	if runErr != nil {
		text += " " + strings.ToLower(runErr.Error())
	}
	for _, pattern := range []string{"already in use", "already exists", "name is already in use", "conflict"} {
		if strings.Contains(text, pattern) {
			return true
		}
	}
	return false
}

func validateGenericContainerImage(raw string) error {
	if raw == "" {
		return errors.New("generic container image is required")
	}
	if strings.TrimSpace(raw) != raw {
		return fmt.Errorf("generic container image %q must not have leading or trailing whitespace", raw)
	}
	if strings.HasPrefix(raw, "-") {
		return fmt.Errorf("generic container image %q must not start with '-'", raw)
	}
	if strings.IndexFunc(raw, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
		return fmt.Errorf("generic container image %q contains forbidden characters", raw)
	}
	nameAndTag := raw
	if at := strings.IndexByte(raw, '@'); at >= 0 {
		if at == 0 || !validGenericImageDigest(raw[at+1:]) {
			return fmt.Errorf("generic container image %q has an invalid digest", raw)
		}
		nameAndTag = raw[:at]
	}
	slash := strings.LastIndexByte(nameAndTag, '/')
	if colon := strings.LastIndexByte(nameAndTag, ':'); colon > slash {
		if !validGenericImageTag(nameAndTag[colon+1:]) {
			return fmt.Errorf("generic container image %q has an invalid tag", raw)
		}
		nameAndTag = nameAndTag[:colon]
	}
	if !validGenericImageName(nameAndTag) {
		return fmt.Errorf("generic container image %q is not a valid reference", raw)
	}
	return nil
}

func validGenericImageDigest(digest string) bool {
	colon := strings.IndexByte(digest, ':')
	if colon <= 0 || colon == len(digest)-1 {
		return false
	}
	for i, r := range digest[:colon] {
		alphanumeric := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')
		valid := alphanumeric || r == '+' || r == '.' || r == '_' || r == '-'
		if !valid || (i == 0 && !alphanumeric) {
			return false
		}
	}
	encoded := digest[colon+1:]
	if len(encoded) < 32 || len(encoded)%2 != 0 {
		return false
	}
	for _, r := range encoded {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') && (r < 'A' || r > 'F') {
			return false
		}
	}
	return true
}

func validGenericImageTag(tag string) bool {
	if len(tag) == 0 || len(tag) > 128 {
		return false
	}
	for i, r := range tag {
		valid := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '.' || r == '-'
		if !valid || (i == 0 && (r == '.' || r == '-')) {
			return false
		}
	}
	return true
}

func validGenericImageName(name string) bool {
	if name == "" || strings.HasPrefix(name, "/") || strings.HasSuffix(name, "/") {
		return false
	}
	for i, part := range strings.Split(name, "/") {
		if part == "" {
			return false
		}
		if i == 0 && looksLikeGenericRegistry(part) {
			if !validGenericImageRegistry(part) {
				return false
			}
			continue
		}
		if !validGenericImageComponent(part) {
			return false
		}
	}
	return true
}

func looksLikeGenericRegistry(part string) bool {
	return strings.ContainsAny(part, ".:") || strings.EqualFold(part, "localhost")
}

func validGenericImageRegistry(registry string) bool {
	if strings.HasPrefix(registry, "[") {
		closing := strings.IndexByte(registry, ']')
		if closing <= 1 {
			return false
		}
		if closing == len(registry)-1 {
			return true
		}
		return registry[closing+1] == ':' && validGenericImagePort(registry[closing+2:])
	}
	host := registry
	if colon := strings.LastIndexByte(registry, ':'); colon >= 0 {
		host = registry[:colon]
		if !validGenericImagePort(registry[colon+1:]) {
			return false
		}
	}
	if host == "" {
		return false
	}
	for _, r := range host {
		if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '.' && r != '-' {
			return false
		}
	}
	return true
}

func validGenericImagePort(port string) bool {
	if port == "" {
		return false
	}
	for _, r := range port {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func validGenericImageComponent(part string) bool {
	if part == "" || strings.Contains(part, "..") {
		return false
	}
	first, last := part[0], part[len(part)-1]
	if first == '.' || first == '_' || first == '-' || last == '.' || last == '_' || last == '-' {
		return false
	}
	for _, r := range part {
		if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '.' && r != '_' && r != '-' {
			return false
		}
	}
	return true
}

func (e *PodmanEngine) rollbackGenericContainer(attempt containerAttempt, cause error) error {
	if cleanupErr := e.cleanupContainerAttempt(attempt); cleanupErr != nil {
		return errors.Join(cause, fmt.Errorf("roll back generic container %q: %w", attempt.name, cleanupErr))
	}
	return cause
}

func genericExecWriter(captured *CappedBuffer, live io.Writer) io.Writer {
	if live == nil {
		return captured
	}
	return io.MultiWriter(captured, NewSafeStreamWriter(live))
}

func (e *PodmanEngine) runRawExec(ctx context.Context, cliBin string, args []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	if streamRunner, ok := e.cmdRunner().(StreamCommandRunner); ok {
		return streamRunner.RunStream(ctx, cliBin, args, stdin, stdout, stderr)
	}
	out, errOut, exitCode, err := e.cmdRunner().Run(ctx, cliBin, args, stdin)
	if len(out) > 0 {
		_, _ = stdout.Write([]byte(out))
	}
	if len(errOut) > 0 {
		_, _ = stderr.Write([]byte(errOut))
	}
	return exitCode, err
}
