package runner

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/go-hclog"
	"github.com/hashicorp/go-plugin"
	pluginrunner "github.com/hashicorp/go-plugin/runner"

	harnessinstaller "github.com/lonegunmanb/sofa/nib/harness/installer"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	sb "github.com/lonegunmanb/sofa/nib/worker/executor"
)

// sandboxRPCSessionLauncher launches harness sessions through the host-managed SandboxManager
// instead of invoking a local container runtime CLI.
type sandboxRPCSessionLauncher struct {
	engine      *sandboxRPCEngine
	useLLMProxy bool
}

type sandboxLaunchContext struct {
	mu  sync.Mutex
	ctx context.Context
}

func (c *sandboxLaunchContext) take() context.Context {
	c.mu.Lock()
	defer c.mu.Unlock()
	ctx := c.ctx
	c.ctx = nil
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

var _ SessionLauncher = (*sandboxRPCSessionLauncher)(nil)

func (l *sandboxRPCSessionLauncher) Launch(ctx context.Context, req SessionLaunchRequest) (SessionHandle, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if l == nil || l.engine == nil || l.engine.sb == nil {
		return nil, errors.New("sandbox RPC session launcher: sandbox manager is required")
	}
	timeout := req.StartTimeout
	if timeout <= 0 {
		timeout = 1 * time.Minute
	}
	cfg, err := l.buildClientConfig(ctx, req, harnessruntime.OpenerOptions{
		Logger:       req.PluginLogger,
		SyncStderr:   req.PluginStderr,
		StartTimeout: timeout,
	})
	if err != nil {
		return nil, err
	}
	opener, err := harnessruntime.NewOpenerFromClientConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("open sandbox RPC harness %q: %w", req.Harness.Name, err)
	}
	return &containerSessionHandle{opener: opener}, nil
}

func (l *sandboxRPCSessionLauncher) clientConfig(req SessionLaunchRequest, opts harnessruntime.OpenerOptions) (*plugin.ClientConfig, error) {
	return l.buildClientConfig(context.Background(), req, opts)
}

func (l *sandboxRPCSessionLauncher) buildClientConfig(
	ctx context.Context,
	req SessionLaunchRequest,
	opts harnessruntime.OpenerOptions,
) (*plugin.ClientConfig, error) {
	if l == nil || l.engine == nil || l.engine.sb == nil {
		return nil, errors.New("sandbox RPC session launcher: sandbox manager is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	inst := harnessinstaller.NewInstaller()
	prepared, err := prepareHarnessPlugin(ctx, inst, req.Harness, req.Platform, req.ResolveOpts)
	if err != nil {
		return nil, fmt.Errorf("prepare harness %q: %w", req.Harness.Name, err)
	}
	layout := sessionMountLayoutFor(req, prepared)
	if req.NodeContainer == nil {
		staged, stageErr := l.stageSidecarHarness(prepared, req.Harness.Name)
		if stageErr != nil {
			return nil, stageErr
		}
		layout.HarnessDir = staged
	}
	if err := (&ContainerSessionLauncher{Installer: inst}).prepareLaunchTools(ctx, req, &layout); err != nil {
		return nil, err
	}
	entry := strings.TrimSpace(layout.Entrypoint)
	if entry == "" {
		entry = req.Harness.Name
	}
	cfg := harnessruntime.NewClientConfig(opts)
	launchCtx := &sandboxLaunchContext{ctx: ctx}
	cfg.RunnerFunc = func(_ hclog.Logger, cmd *exec.Cmd, _ string) (pluginrunner.Runner, error) {
		return l.newRunner(launchCtx.take(), req, layout, entry, cmd)
	}
	return cfg, nil
}

// stageSidecarHarness keeps a standalone sidecar's harness tree inside the task-owned scratch
// directory so the host mount jail can accept it even when the harness was resolved from the
// default ~/.sofa/plugins install or an external cache. The staged tree is keyed by resolved
// harness identity and validated against the resolved bundle's content fingerprint so repeated
// sidecar restarts reuse one copy while an operator reinstalling the bundle at the same path is
// picked up on the next launch.
func (l *sandboxRPCSessionLauncher) stageSidecarHarness(
	prepared harnessinstaller.PreparedPlugin,
	name string,
) (string, error) {
	scratch := strings.TrimSpace(l.engine.sb.Capabilities().ScratchDir)
	if scratch == "" {
		return "", errors.New("sandbox RPC sidecar launch requires scratch_dir")
	}
	if rpcPathWithinScratch(scratch, prepared.HostDir) {
		return prepared.HostDir, nil
	}
	target, err := sidecarHarnessStageTarget(scratch, name, prepared.HostDir)
	if err != nil {
		return "", err
	}
	fingerprint, err := sidecarHarnessFingerprint(prepared.HostDir)
	if err != nil {
		return "", fmt.Errorf("fingerprint sidecar harness %q: %w", name, err)
	}
	if sidecarHarnessPublished(target, prepared, fingerprint) {
		return target, nil
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return "", fmt.Errorf("create sidecar harness staging dir: %w", err)
	}
	tmp, err := os.MkdirTemp(filepath.Dir(target), filepath.Base(target)+"-tmp-*")
	if err != nil {
		return "", fmt.Errorf("create sidecar harness staging dir: %w", err)
	}
	if err := stageSidecarHarnessTree(prepared.HostDir, tmp, fingerprint); err != nil {
		_ = os.RemoveAll(tmp)
		return "", fmt.Errorf("stage sidecar harness %q under scratch_dir: %w", name, err)
	}
	if err := publishSidecarHarness(tmp, target, prepared, fingerprint); err != nil {
		_ = os.RemoveAll(tmp)
		return "", fmt.Errorf("publish sidecar harness %q under scratch_dir: %w", name, err)
	}
	return target, nil
}

const sidecarHarnessFingerprintMarker = ".sofa-sidecar-stage.sha256"

func stageSidecarHarnessTree(src, dst, fingerprint string) error {
	if err := copyRPCPluginTree(src, dst); err != nil {
		return err
	}
	marker := filepath.Join(dst, sidecarHarnessFingerprintMarker)
	return os.WriteFile(marker, []byte(fingerprint+"\n"), 0o600)
}

// sidecarHarnessFingerprint hashes the resolved bundle's relative paths, modes, symlink targets,
// and file contents so a replacement install at the same path is never mistaken for the cached
// staged copy.
func sidecarHarnessFingerprint(root string) (string, error) {
	digest := sha256.New()
	err := filepath.WalkDir(root, func(current string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if current == root {
			return nil
		}
		return hashSidecarHarnessEntry(digest, root, current, entry)
	})
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(digest.Sum(nil)), nil
}

func hashSidecarHarnessEntry(digest io.Writer, root, current string, entry fs.DirEntry) error {
	rel, err := filepath.Rel(root, current)
	if err != nil {
		return err
	}
	info, err := entry.Info()
	if err != nil {
		return err
	}
	kind := sidecarHarnessEntryKind(info.Mode())
	if err := writeSidecarHarnessField(digest, []byte{kind}); err != nil {
		return err
	}
	if err := writeSidecarHarnessField(digest, []byte(filepath.ToSlash(rel))); err != nil {
		return err
	}
	if err := writeSidecarHarnessField(digest, []byte(fmt.Sprintf("%o", info.Mode().Perm()))); err != nil {
		return err
	}
	switch kind {
	case 'l':
		target, readErr := os.Readlink(current)
		if readErr != nil {
			return readErr
		}
		return writeSidecarHarnessField(digest, []byte(target))
	case 'f':
		return writeSidecarHarnessFileDigest(digest, current)
	default:
		return nil
	}
}

func sidecarHarnessEntryKind(mode fs.FileMode) byte {
	switch {
	case mode.IsDir():
		return 'd'
	case mode&os.ModeSymlink != 0:
		return 'l'
	case mode.IsRegular():
		return 'f'
	default:
		return 'o'
	}
}

func writeSidecarHarnessFileDigest(digest io.Writer, path string) error {
	file, err := os.Open(path) //nolint:gosec // G304: path is walked from the resolved harness bundle root
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	content := sha256.New()
	if _, err := io.Copy(content, file); err != nil {
		return err
	}
	return writeSidecarHarnessField(digest, content.Sum(nil))
}

func writeSidecarHarnessField(digest io.Writer, data []byte) error {
	var size [8]byte
	binary.BigEndian.PutUint64(size[:], uint64(len(data)))
	if _, err := digest.Write(size[:]); err != nil {
		return err
	}
	_, err := digest.Write(data)
	return err
}

func sidecarHarnessStageTarget(scratch, name, hostDir string) (string, error) {
	absHost, err := filepath.Abs(hostDir)
	if err != nil {
		return "", fmt.Errorf("resolve sidecar harness path %q: %w", hostDir, err)
	}
	sum := sha256.Sum256([]byte(filepath.Clean(absHost)))
	key := sanitizePathSegment(name, "harness") + "-" + hex.EncodeToString(sum[:8])
	return filepath.Join(scratch, "harness", "sidecar", key), nil
}

func publishSidecarHarness(tmp, target string, prepared harnessinstaller.PreparedPlugin, fingerprint string) error {
	if err := os.Rename(tmp, target); err == nil {
		return nil
	} else if sidecarHarnessPublished(target, prepared, fingerprint) {
		_ = os.RemoveAll(tmp)
		return nil
	} else if removeErr := os.RemoveAll(target); removeErr != nil {
		return err
	}
	if err := os.Rename(tmp, target); err != nil {
		if sidecarHarnessPublished(target, prepared, fingerprint) {
			_ = os.RemoveAll(tmp)
			return nil
		}
		return err
	}
	return nil
}

func sidecarHarnessPublished(target string, prepared harnessinstaller.PreparedPlugin, fingerprint string) bool {
	info, err := os.Stat(target)
	if err != nil || !info.IsDir() {
		return false
	}
	if !sidecarHarnessEntryPresent(target, prepared) {
		return false
	}
	marker := filepath.Join(target, sidecarHarnessFingerprintMarker)
	recorded, err := os.ReadFile(marker) //nolint:gosec // G304: marker is inside the task-owned staged tree
	if err != nil {
		return false
	}
	return strings.TrimSpace(string(recorded)) == fingerprint
}

func sidecarHarnessEntryPresent(target string, prepared harnessinstaller.PreparedPlugin) bool {
	entry := sidecarHarnessEntryRel(prepared)
	if entry == "" {
		return true
	}
	info, err := os.Stat(filepath.Join(target, entry))
	return err == nil && !info.IsDir()
}

func sidecarHarnessEntryRel(prepared harnessinstaller.PreparedPlugin) string {
	rel, err := filepath.Rel(filepath.Clean(prepared.HostDir), filepath.Clean(prepared.HostPath))
	if err != nil || rel == "." || !filepath.IsLocal(rel) {
		return ""
	}
	return rel
}

func (l *sandboxRPCSessionLauncher) newRunner(
	launchCtx context.Context,
	req SessionLaunchRequest,
	layout sandboxruntime.SessionMountLayout,
	entry string,
	passed *exec.Cmd,
) (*sandboxPluginRunner, error) {
	cmd := sandboxPluginCmd(entry, passed)
	if req.NodeContainer != nil {
		return l.newSharedRunner(launchCtx, req, cmd)
	}
	return l.newSidecarRunner(launchCtx, req, layout, cmd)
}

func sandboxPluginCmd(entry string, passed *exec.Cmd) *exec.Cmd {
	cmd := exec.CommandContext(context.Background(), entry)
	if passed != nil {
		cmd.Env = append([]string(nil), passed.Env...)
	}
	return cmd
}

func (l *sandboxRPCSessionLauncher) newSharedRunner(
	launchCtx context.Context,
	req SessionLaunchRequest,
	cmd *exec.Cmd,
) (*sandboxPluginRunner, error) {
	target := req.NodeContainer
	_, containerID, ok := l.engine.lookupContainer(target.ContainerName)
	if !ok {
		return nil, fmt.Errorf("managed node container %q is not running: %w", target.ContainerName, sb.ErrSandboxNotFound)
	}
	role := target.Role(req.Phase)
	containerPort, hostPort, portOK := target.PluginPortForRole(role)
	useTCP := target.UseTCPPlugin || (strings.TrimSpace(target.HostOS) != "" && target.HostOS != "linux")
	if useTCP && !portOK {
		return nil, fmt.Errorf("node container role %q has no published plugin port", role)
	}
	containerPluginDir := strings.TrimSpace(target.ContainerPluginDir)
	if containerPluginDir == "" {
		containerPluginDir = sandboxruntime.ContainerPluginDirForRoot("/.sofa")
	}
	return &sandboxPluginRunner{
		cmd:                cmd,
		id:                 target.ContainerName,
		manager:            l.engine.sb,
		containerID:        containerID,
		pidFile:            newSandboxPluginPIDFile(),
		useTCP:             useTCP,
		containerPort:      containerPort,
		hostPort:           hostPort,
		containerPluginDir: containerPluginDir,
		dialSocketDir:      strings.TrimSpace(target.PluginSocketDir),
		launchCtx:          launchCtx,
	}, nil
}

func (l *sandboxRPCSessionLauncher) newSidecarRunner(
	launchCtx context.Context,
	req SessionLaunchRequest,
	layout sandboxruntime.SessionMountLayout,
	cmd *exec.Cmd,
) (*sandboxPluginRunner, error) {
	caps := l.engine.sb.Capabilities()
	scratch := strings.TrimSpace(caps.ScratchDir)
	if scratch == "" {
		return nil, errors.New("sandbox RPC sidecar launch requires scratch_dir")
	}
	hostOS := strings.TrimSpace(layout.HostOS)
	if hostOS == "" {
		hostOS = runtime.GOOS
	}
	useTCP := sandboxruntime.RequiresTCPPluginTransport(hostOS, req.Sandbox.Runtime)
	containerRoot := strings.TrimSpace(layout.ContainerRoot)
	if containerRoot == "" {
		containerRoot = "/.sofa"
	}
	containerPluginDir := sandboxruntime.ContainerPluginDirForRoot(containerRoot)
	mounts, err := sandboxSidecarMounts(layout, req, caps, l.engine.opts)
	if err != nil {
		return nil, err
	}
	containerReq := sb.ContainerCreateRequest{
		RoleName:   "sidecar",
		Image:      req.Sandbox.Image,
		Command:    []string{"/bin/sh"},
		Args:       []string{"-c", sandboxruntime.NodeContainerBlockingScript},
		WorkingDir: sandboxruntime.DefaultContainerWorkingDir,
		Env: map[string]string{
			"HOME":               "/tmp/sofa-home",
			"TMPDIR":             "/tmp",
			"GIT_OPTIONAL_LOCKS": "0",
		},
		Mounts:      mounts,
		UseLLMProxy: l.useLLMProxy,
	}
	if useTCP {
		containerReq.ExposePorts = []uint32{uint32(sandboxruntime.ContainerPluginPort)}
	}
	startBudget := req.StartTimeout
	if startBudget <= 0 {
		startBudget = time.Minute
	}
	return &sandboxPluginRunner{
		cmd:                cmd,
		manager:            l.engine.sb,
		pidFile:            newSandboxPluginPIDFile(),
		useTCP:             useTCP,
		containerPort:      sandboxruntime.ContainerPluginPort,
		containerPluginDir: containerPluginDir,
		launchCtx:          launchCtx,
		startBudget:        startBudget,
		sidecar: &sandboxSidecarPlan{
			sandboxReq: sb.SandboxCreateRequest{
				Runtime: req.Sandbox.Runtime,
				Driver:  req.Sandbox.Driver,
				Network: req.Sandbox.Network,
			},
			containerReq:       containerReq,
			useTCP:             useTCP,
			containerPort:      sandboxruntime.ContainerPluginPort,
			containerPluginDir: containerPluginDir,
			scratchDir:         scratch,
		},
	}, nil
}

func sandboxSidecarMounts(
	layout sandboxruntime.SessionMountLayout,
	req SessionLaunchRequest,
	caps sb.SandboxCapabilities,
	opts sandboxRPCEngineOptions,
) ([]sb.ContainerMount, error) {
	if err := req.Sandbox.ValidateMounts(); err != nil {
		return nil, err
	}
	workspaceMounts, err := sandboxruntime.ComputeWorkspaceMounts(layout.HostWorkspaceDir, true, nil)
	if err != nil {
		return nil, err
	}
	mounts := make([]sandboxruntime.BindMount, 0, len(workspaceMounts)+8)
	mounts = append(mounts, workspaceMounts...)
	add := func(source, target string, readOnly bool) {
		if strings.TrimSpace(source) != "" {
			mounts = append(mounts, sandboxruntime.BindMount{Source: source, Target: target, ReadOnly: readOnly})
		}
	}
	add(layout.BundleDir, "/.sofa/bundle", true)
	add(layout.ImportsDir, "/.sofa/imports", true)
	add(layout.ArtifactsDir, "/.sofa/artifacts", true)
	add(layout.HarnessDir, "/.sofa/harness", true)
	add(layout.SessionStoreDir, "/.sofa/session-store", false)
	add(layout.ToolsDir, "/.sofa/tools", true)
	for _, mount := range req.Sandbox.Mounts {
		mounts = append(mounts, sandboxruntime.BindMount{
			Source:   mount.Source,
			Target:   mount.Target,
			ReadOnly: mount.ReadOnly,
			Overlay:  mount.Overlay,
		})
	}
	return sandboxRPCMountTranslator{caps: caps, opts: opts}.translate(mounts)
}
