package worker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
)

const scratchCleanupScript = `for f in /cleanup-target/* /cleanup-target/.[!.]* /cleanup-target/..?*; do [ -e "$f" ] || [ -L "$f" ] || continue; chmod -R u+rwx -- "$f" 2>/dev/null || true; rm -rf -- "$f"; done`

type scratchExecRunner struct{}

func (scratchExecRunner) Run(ctx context.Context, bin string, args []string, stdin io.Reader) (string, string, int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	cmd := exec.CommandContext(ctx, bin, args...) //nolint:gosec // G204: bin is a vetted container CLI configured by the worker host
	cmd.Stdin = stdin
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err == nil {
		return stdout.String(), stderr.String(), 0, nil
	}
	code := -1
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		code = exitErr.ExitCode()
	}
	return stdout.String(), stderr.String(), code, err
}

type scratchCleanupFS struct {
	lstat     func(string) (fs.FileInfo, error)
	remove    func(string) error
	removeAll func(string) error
	chmod     func(string, fs.FileMode) error
	walkDir   func(string, fs.WalkDirFunc) error
}

var osScratchCleanupFS = scratchCleanupFS{
	lstat:     os.Lstat,
	remove:    os.Remove,
	removeAll: os.RemoveAll,
	chmod:     os.Chmod,
	walkDir:   filepath.WalkDir,
}

// CleanupScratchDir reclaims a task's scratch directory.
func CleanupScratchDir(ctx context.Context, cliBin, fallbackImage, scratchDir string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	return cleanupScratchDirWithRunner(ctx, runtime.GOOS, scratchExecRunner{}, cliBin, fallbackImage, scratchDir)
}

func cleanupScratchDirWithRunner(ctx context.Context, goos string, runner sandboxruntime.CommandRunner, cliBin, fallbackImage, scratchDir string) error {
	return cleanupScratchDirWithFS(ctx, goos, runner, osScratchCleanupFS, cliBin, fallbackImage, scratchDir)
}

func cleanupScratchDirWithFS(ctx context.Context, goos string, runner sandboxruntime.CommandRunner, fsOps scratchCleanupFS, cliBin, fallbackImage, scratchDir string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	canonical, err := canonicalScratchCleanupPath(scratchDir)
	if err != nil {
		return err
	}
	ordinary, err := recheckScratchCleanupDir(fsOps, canonical)
	if err != nil || !ordinary {
		return err
	}
	removeErr := removeScratchWithPermissionRepair(fsOps, canonical)
	if removeErr == nil {
		return nil
	}
	if errors.Is(removeErr, os.ErrPermission) && goos == "linux" && cliBin != "" && isPodmanBin(cliBin) {
		ordinary, err = recheckScratchCleanupDir(fsOps, canonical)
		if err != nil || !ordinary {
			return err
		}
		_, _, _, _ = runner.Run(ctx, cliBin, []string{"unshare", "rm", "-rf", "--", canonical}, nil)
		ordinary, err = recheckScratchCleanupDir(fsOps, canonical)
		if err != nil || !ordinary {
			return err
		}
	}
	if cliBin != "" && fallbackImage != "" {
		ordinary, err = recheckScratchCleanupDir(fsOps, canonical)
		if err != nil || !ordinary {
			return err
		}
		_, _, _, _ = runner.Run(ctx, cliBin, scratchCleanupContainerArgs(cliBin, fallbackImage, canonical), nil)
	}
	if finalErr := fsOps.removeAll(canonical); finalErr != nil && !errors.Is(finalErr, os.ErrNotExist) {
		return finalErr
	}
	return nil
}

// canonicalScratchCleanupPath validates the raw entry path and returns the single
// canonical path used for every filesystem and CLI operation.
func canonicalScratchCleanupPath(scratchDir string) (string, error) {
	if scratchDir == "" || strings.TrimSpace(scratchDir) == "" {
		return "", fmt.Errorf("%w: empty scratch dir", executor.ErrSandboxInvalidArgument)
	}
	if strings.ContainsAny(scratchDir, "\x00\r\n") {
		return "", fmt.Errorf("%w: scratch dir contains a control character", executor.ErrSandboxInvalidArgument)
	}
	if !filepath.IsAbs(scratchDir) {
		return "", fmt.Errorf("%w: scratch dir must be absolute", executor.ErrSandboxInvalidArgument)
	}
	if hasUnsafeColon(scratchDir) {
		return "", fmt.Errorf("%w: scratch dir contains an unsafe colon", executor.ErrSandboxInvalidArgument)
	}
	for _, part := range strings.FieldsFunc(scratchDir, func(r rune) bool { return r == '/' || r == '\\' }) {
		if part == ".." {
			return "", fmt.Errorf("%w: scratch dir must not contain parent segments", executor.ErrSandboxInvalidArgument)
		}
	}
	cleaned := filepath.Clean(scratchDir)
	if filepath.Dir(cleaned) == cleaned {
		return "", fmt.Errorf("%w: scratch dir must not be a filesystem root", executor.ErrSandboxInvalidArgument)
	}
	return cleaned, nil
}

// validateScratchCleanupPath is the pure entry fence for cleanupScratchDirWithRunner.
// It must reject invalid paths without touching the filesystem.
func validateScratchCleanupPath(scratchDir string) error {
	_, err := canonicalScratchCleanupPath(scratchDir)
	return err
}

// recheckScratchCleanupDir verifies path is an ordinary directory before an
// external cleanup tier may receive it. It returns false when the path is gone
// or was a non-directory entry that has been removed.
func recheckScratchCleanupDir(fsOps scratchCleanupFS, path string) (bool, error) {
	info, err := fsOps.lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if info.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 || !info.IsDir() {
		if removeErr := fsOps.remove(path); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			return false, removeErr
		}
		return false, nil
	}
	return true, nil
}

func removeScratchWithPermissionRepair(fsOps scratchCleanupFS, scratchDir string) error {
	err := fsOps.removeAll(scratchDir)
	if err == nil || !errors.Is(err, os.ErrPermission) {
		return err
	}
	if repairErr := repairScratchPermissions(fsOps, scratchDir); repairErr != nil {
		return err
	}
	return fsOps.removeAll(scratchDir)
}

func repairScratchPermissions(fsOps scratchCleanupFS, scratchDir string) error {
	return fsOps.walkDir(scratchDir, func(path string, entry fs.DirEntry, _ error) error {
		if entry == nil || entry.Type()&(os.ModeSymlink|os.ModeIrregular) != 0 {
			return nil
		}
		if entry.IsDir() {
			_ = fsOps.chmod(path, 0o700)
			return nil
		}
		if entry.Type().IsRegular() {
			_ = fsOps.chmod(path, 0o600)
		}
		return nil
	})
}

func scratchCleanupContainerArgs(cliBin, fallbackImage, scratchDir string) []string {
	args := []string{"run", "--rm", "--user", "0:0", "--network", "none", "--pull=never"}
	if isPodmanBin(cliBin) {
		args = append(args, "--http-proxy=false")
	}
	return append(args,
		"--entrypoint", "/bin/sh",
		"-v", scratchDir+":/cleanup-target:rw",
		fallbackImage,
		"-c", scratchCleanupScript,
	)
}

func containerCLIName(cliBin string) string {
	return strings.TrimSuffix(strings.ToLower(filepath.Base(cliBin)), ".exe")
}

func isPodmanBin(cliBin string) bool {
	return containerCLIName(cliBin) == "podman"
}
