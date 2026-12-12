package runtime_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
)

// testWorkspaceGit is a test-only WorkspaceGit backed by the git CLI. It reproduces the exact
// StatusPaths/RevertPaths semantics the sofa internal/git adapter provides, so the moved engine
// tests keep exercising real git restore behavior without a nib test importing sofa/internal.
type testWorkspaceGit struct{}

func newTestWorkspaceGit() sandboxruntime.WorkspaceGit { return testWorkspaceGit{} }

func (testWorkspaceGit) StatusPaths(ctx context.Context, workspaceDir string) ([]sandboxruntime.ChangedPath, error) {
	if strings.TrimSpace(workspaceDir) == "" {
		return nil, errors.New("workspace directory is required")
	}
	stdout, _, _, err := runTestGit(ctx, workspaceDir, "-c", "core.quotepath=false", "status", "--porcelain=v1", "-z", "-uall")
	if err != nil {
		return nil, err
	}
	return parseTestStatusPorcelainZ([]byte(stdout))
}

func parseTestStatusPorcelainZ(raw []byte) ([]sandboxruntime.ChangedPath, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	tokens := bytes.Split(raw, []byte{0})
	var out []sandboxruntime.ChangedPath
	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]
		if len(tok) == 0 {
			continue
		}
		if len(tok) < 4 || tok[2] != ' ' {
			return nil, fmt.Errorf("unexpected git status entry %q", string(tok))
		}
		x, y := tok[0], tok[1]
		entryPath := filepath.ToSlash(string(tok[3:]))
		cp := sandboxruntime.ChangedPath{
			Path:      entryPath,
			Untracked: x == '?' && y == '?',
		}
		if x == 'R' || x == 'C' || y == 'R' || y == 'C' {
			if i+1 >= len(tokens) {
				return nil, fmt.Errorf("missing origin path for rename/copy entry %q", entryPath)
			}
			i++
			cp.OldPath = filepath.ToSlash(string(tokens[i]))
		}
		out = append(out, cp)
	}
	return out, nil
}

func (testWorkspaceGit) RevertPaths(ctx context.Context, workspaceDir string, paths []string) error {
	if len(paths) == 0 {
		return nil
	}
	if strings.TrimSpace(workspaceDir) == "" {
		return errors.New("workspace directory is required")
	}

	seen := make(map[string]struct{}, len(paths))
	cleanPaths := make([]string, 0, len(paths))
	for _, raw := range paths {
		rel := filepath.ToSlash(strings.TrimSpace(raw))
		rel = strings.TrimPrefix(rel, "./")
		if rel == "" || rel == "." || rel == ".." || strings.HasPrefix(rel, "../") || filepath.IsAbs(raw) {
			return fmt.Errorf("workspace path %q must stay inside the workspace", raw)
		}
		if _, dup := seen[rel]; dup {
			continue
		}
		seen[rel] = struct{}{}
		cleanPaths = append(cleanPaths, rel)
	}
	sort.Strings(cleanPaths)

	var headBacked []string
	var stagedNew []string
	var removeFiles []string
	for _, rel := range cleanPaths {
		_, _, headCode, headErr := runTestGit(ctx, workspaceDir, "cat-file", "-e", "HEAD:"+rel)
		if headErr == nil && headCode == 0 {
			headBacked = append(headBacked, rel)
			continue
		}
		_, _, idxCode, _ := runTestGit(ctx, workspaceDir, "ls-files", "--error-unmatch", "--", rel)
		if idxCode == 0 {
			stagedNew = append(stagedNew, rel)
		}
		removeFiles = append(removeFiles, rel)
	}

	if len(stagedNew) > 0 {
		args := append([]string{"reset", "HEAD", "--"}, stagedNew...)
		if _, _, _, err := runTestGit(ctx, workspaceDir, args...); err != nil {
			return err
		}
	}
	if len(headBacked) > 0 {
		args := append([]string{"checkout", "HEAD", "--"}, headBacked...)
		if _, _, _, err := runTestGit(ctx, workspaceDir, args...); err != nil {
			return err
		}
	}
	for _, rel := range removeFiles {
		if err := os.Remove(filepath.Join(workspaceDir, filepath.FromSlash(rel))); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

func runTestGit(ctx context.Context, workDir string, args ...string) (string, string, int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", "", -1, err
	}
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = workDir
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err == nil {
		return stdout.String(), stderr.String(), 0, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return stdout.String(), stderr.String(), exitErr.ExitCode(), nil
	}
	return stdout.String(), stderr.String(), -1, err
}
