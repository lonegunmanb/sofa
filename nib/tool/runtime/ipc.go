package runtime

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

const (
	// ToolResultPathEnv carries the absolute path a tool must write its result payload to. It is
	// the only way a large payload leaves the tool process without entering stdout.
	ToolResultPathEnv = "NIB_TOOL_RESULT_PATH"
	// compat: legacy tool result environment variable
	LegacyToolResultPathEnv = "SOFA_TOOL_RESULT_PATH"
	// ReservedToolEnvPrefix is the reserved environment namespace of the out-of-band channel. A
	// workflow-declared env var must never be able to occupy it.
	ReservedToolEnvPrefix = "NIB_TOOL_"
	// compat: legacy tool environment namespace
	legacyReservedToolEnvPrefix = "SOFA_TOOL_"
	// DefaultMaxToolResultBytes caps one out-of-band result payload.
	DefaultMaxToolResultBytes int64 = 4 << 20
	// ContainerToolIPCDir is the neutral one-shot workspace-external container root of the
	// result channel. Shared dual-root sessions use their role-specific sandbox roots instead.
	ContainerToolIPCDir = "/.nib/tool-ipc"
	// ContainerToolIPCMountPerm is the outer mount permission: a non-root container user must be
	// able to traverse into the directory but never list it.
	ContainerToolIPCMountPerm fs.FileMode = 0o711
	// HostToolIPCRootPerm is the host-mode outer permission: nothing but the owner may traverse.
	HostToolIPCRootPerm fs.FileMode = 0o700
	// callDirPerm is the initial permission of one per-call directory before it is widened.
	callDirPerm fs.FileMode = 0o700
	// resultFileName is the fixed payload name inside a per-call directory.
	resultFileName = "result.json"
)

// IsReservedToolEnvKey reports whether key belongs to the reserved out-of-band namespace.
func IsReservedToolEnvKey(key string) bool {
	upper := strings.ToUpper(strings.TrimSpace(key))
	return strings.HasPrefix(upper, ReservedToolEnvPrefix) || strings.HasPrefix(upper, legacyReservedToolEnvPrefix)
}

// perCallResultChannel is one 128-bit call directory together with the root handle that keeps
// every subsequent access anchored to it.
type perCallResultChannel struct {
	root          *os.Root
	hostRootDir   string
	callDirName   string
	ownedHostRoot bool
	maxBytes      int64
	targetPath    string
}

// HostDir returns the host directory whose lifecycle this channel owns entirely.
func (c *perCallResultChannel) HostDir() string {
	if c == nil {
		return ""
	}
	return filepath.Join(c.hostRootDir, c.callDirName)
}

// TargetPath is the value injected as NIB_TOOL_RESULT_PATH (and its legacy alias): a container
// path when a container root was supplied, otherwise the host path.
func (c *perCallResultChannel) TargetPath() string {
	if c == nil {
		return ""
	}
	return c.targetPath
}

// openPerCallResultChannel creates the per-call directory inside a 0711 (container) or 0700
// (host) root. A host-mode call without a configured root gets a private throw-away root instead
// of writing into a shared temporary directory.
func openPerCallResultChannel(hostToolIPCDir, containerToolIPCDir string, hostMode bool, maxResultBytes int64) (*perCallResultChannel, error) {
	rootDir := strings.TrimSpace(hostToolIPCDir)
	ownedHostRoot := false
	perm := ContainerToolIPCMountPerm
	if hostMode {
		perm = HostToolIPCRootPerm
	}
	if rootDir == "" {
		if !hostMode {
			return nil, nil
		}
		tmp, err := os.MkdirTemp("", "nib-tool-ipc-")
		if err != nil {
			return nil, errors.New("create tool ipc root failed")
		}
		if chmodErr := os.Chmod(tmp, HostToolIPCRootPerm); chmodErr != nil { //nolint:gosec // G302: private tool IPC directory requires the owner execute bit (0700)
			_ = os.RemoveAll(tmp)
			return nil, errors.New("create tool ipc root failed")
		}
		rootDir = tmp
		ownedHostRoot = true
	} else {
		if err := os.MkdirAll(rootDir, HostToolIPCRootPerm); err != nil {
			return nil, errors.New("create tool ipc root failed")
		}
		if err := os.Chmod(rootDir, perm); err != nil {
			return nil, errors.New("create tool ipc root failed")
		}
	}

	fail := func(err error) (*perCallResultChannel, error) {
		if ownedHostRoot {
			_ = os.RemoveAll(rootDir)
		}
		return nil, err
	}

	root, err := os.OpenRoot(rootDir)
	if err != nil {
		return fail(errors.New("open tool ipc root failed"))
	}
	callDirName, err := newToolIPCCallDirName()
	if err != nil {
		_ = root.Close()
		return fail(errors.New("allocate tool ipc call directory failed"))
	}
	if err := root.Mkdir(callDirName, callDirPerm); err != nil {
		_ = root.Close()
		return fail(errors.New("allocate tool ipc call directory failed"))
	}
	if hostMode {
		if err := root.Chmod(callDirName, HostToolIPCRootPerm); err != nil {
			_ = root.RemoveAll(callDirName)
			_ = root.Close()
			return fail(errors.New("allocate tool ipc call directory failed"))
		}
	} else if err := root.Chmod(callDirName, 0o777); err != nil {
		_ = root.RemoveAll(callDirName)
		_ = root.Close()
		return fail(errors.New("allocate tool ipc call directory failed"))
	}

	targetPath := filepath.Join(rootDir, callDirName, resultFileName)
	if trimmed := strings.TrimSpace(containerToolIPCDir); trimmed != "" {
		targetPath = path.Join(trimmed, callDirName, resultFileName)
	}
	return &perCallResultChannel{
		root:          root,
		hostRootDir:   rootDir,
		callDirName:   callDirName,
		ownedHostRoot: ownedHostRoot,
		maxBytes:      maxResultBytes,
		targetPath:    targetPath,
	}, nil
}

// Close removes the per-call directory and the throw-away root when this channel owns one.
func (c *perCallResultChannel) Close() error {
	if c == nil {
		return nil
	}
	failed := false
	if c.root != nil {
		if err := c.root.RemoveAll(c.callDirName); err != nil {
			failed = true
		}
		if err := c.root.Close(); err != nil {
			failed = true
		}
		c.root = nil
	}
	if c.ownedHostRoot && strings.TrimSpace(c.hostRootDir) != "" {
		if err := os.RemoveAll(c.hostRootDir); err != nil {
			failed = true
		}
	}
	if failed {
		return errors.New("cleanup tool ipc channel failed")
	}
	return nil
}

// ReadResult reads the optional payload. The second return value reports whether the tool used
// the out-of-band channel at all; a missing file is not an error.
func (c *perCallResultChannel) ReadResult() (json.RawMessage, bool, error) {
	if c == nil || c.root == nil {
		return nil, false, nil
	}
	info, err := c.root.Lstat(c.callDirName)
	if err != nil {
		return nil, false, nil
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, false, errors.New("tool ipc call directory is not a directory")
	}
	callRoot, err := c.root.OpenRoot(c.callDirName)
	if err != nil {
		return nil, false, errors.New("open tool ipc call directory failed")
	}
	defer func() { _ = callRoot.Close() }()

	file, err := openRegularNoFollow(callRoot, resultFileName)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, false, nil
		}
		return nil, true, errors.New("open out-of-band tool result failed")
	}
	defer func() { _ = file.Close() }()

	stat, err := file.Stat()
	if err != nil {
		return nil, true, errors.New("inspect out-of-band tool result failed")
	}
	if !stat.Mode().IsRegular() {
		return nil, true, errors.New("out-of-band tool result must be a regular file")
	}
	if err := checkRegularSingleLink(stat); err != nil {
		return nil, true, err
	}

	limit := c.maxBytes
	if limit <= 0 {
		limit = DefaultMaxToolResultBytes
	}
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return nil, true, errors.New("read out-of-band tool result failed")
	}
	if int64(len(data)) > limit {
		return nil, true, errors.New("out-of-band tool result exceeds maximum size")
	}

	dirFile, err := callRoot.Open(".")
	if err != nil {
		return nil, true, errors.New("inspect tool ipc call directory failed")
	}
	names, readErr := dirFile.Readdirnames(2)
	_ = dirFile.Close()
	if readErr != nil && !errors.Is(readErr, io.EOF) {
		return nil, true, errors.New("inspect tool ipc call directory failed")
	}
	if len(names) > 1 {
		return nil, true, errors.New("tool ipc call directory contains unexpected entries")
	}

	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, true, nil
	}
	if !json.Valid(trimmed) {
		return nil, true, errors.New("invalid out-of-band result: not valid JSON")
	}
	return json.RawMessage(append([]byte(nil), trimmed...)), true, nil
}

// RestrictHostToolIPCDir locks a host-mode out-of-band result root down to the current user.
// On Unix this is a permission no-op (the caller already created the directory 0700); on
// Windows it installs a protected DACL so no other principal can read or replace results.
func RestrictHostToolIPCDir(dir string) error {
	trimmed := strings.TrimSpace(dir)
	if trimmed == "" {
		return nil
	}
	if err := os.Chmod(trimmed, HostToolIPCRootPerm); err != nil { //nolint:gosec // G302: private tool IPC directory requires the owner execute bit (0700)
		return errors.New("restrict tool ipc directory failed")
	}
	return restrictHostIPCRoot(trimmed)
}

// ScrubToolIPCDir removes every per-call directory left behind by a previous attempt. Directory
// permissions are restored before deletion because a non-root container user may have created
// 0755 directories of its own.
func ScrubToolIPCDir(hostDir string, hostMode bool) error {
	trimmed := strings.TrimSpace(hostDir)
	if trimmed == "" {
		return nil
	}
	targetPerm := ContainerToolIPCMountPerm
	if hostMode {
		targetPerm = HostToolIPCRootPerm
	}
	if err := os.MkdirAll(trimmed, HostToolIPCRootPerm); err != nil {
		return errors.New("prepare tool ipc directory failed")
	}
	if err := os.Chmod(trimmed, HostToolIPCRootPerm); err != nil { //nolint:gosec // G302: private tool IPC directory requires the owner execute bit (0700)
		return errors.New("prepare tool ipc directory failed")
	}
	root, err := os.OpenRoot(trimmed)
	if err != nil {
		return errors.New("open tool ipc directory failed")
	}
	defer func() { _ = root.Close() }()

	dirFile, err := root.Open(".")
	if err != nil {
		return errors.New("inspect tool ipc directory failed")
	}
	names, readErr := dirFile.Readdirnames(-1)
	_ = dirFile.Close()
	if readErr != nil && !errors.Is(readErr, io.EOF) {
		return errors.New("inspect tool ipc directory failed")
	}
	for _, name := range names {
		restoreToolIPCDirPerms(root, name)
		if err := root.RemoveAll(name); err != nil {
			return errors.New("clean tool ipc directory failed")
		}
	}
	if err := os.Chmod(trimmed, targetPerm); err != nil {
		return errors.New("clean tool ipc directory failed")
	}
	if hostMode {
		if err := restrictHostIPCRoot(trimmed); err != nil {
			return err
		}
	}
	return nil
}

// restoreToolIPCDirPerms re-grants traversal on nested directories so RemoveAll stays effective
// regardless of who created them.
func restoreToolIPCDirPerms(root *os.Root, name string) {
	info, err := root.Lstat(name)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return
	}
	_ = root.Chmod(name, 0o700)
	sub, err := root.OpenRoot(name)
	if err != nil {
		return
	}
	defer func() { _ = sub.Close() }()
	dirFile, err := sub.Open(".")
	if err != nil {
		return
	}
	names, readErr := dirFile.Readdirnames(-1)
	_ = dirFile.Close()
	if readErr != nil && !errors.Is(readErr, io.EOF) {
		return
	}
	for _, child := range names {
		restoreToolIPCDirPerms(sub, child)
	}
}

// newToolIPCCallDirName draws the 128-bit per-call directory name.
func newToolIPCCallDirName() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("read random bytes: %w", err)
	}
	return "call-" + hex.EncodeToString(raw[:]), nil
}
