package session

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	goruntime "runtime"
	"strings"

	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	nibsession "github.com/lonegunmanb/sofa/nib/session"
)

const ToolSofaGitChmod = "sofa_git_chmod"

// GitExecutableModeSetter records a Git executable bit without touching `.git`
// from the Agent side. *git.CLIAdapter implements it; tests inject a fake.
type GitExecutableModeSetter interface {
	SetExecutableMode(ctx context.Context, workspaceDir string, paths []string, executable bool) error
}

// GitignoreHost reads and edits the workspace `.gitignore` on the host side.
// *git.CLIAdapter implements it; tests inject a fake.
type GitignoreHost interface {
	ReadGitignore(ctx context.Context, workspaceDir string) (git.GitignoreReadResult, error)
	UpdateGitignore(ctx context.Context, workspaceDir, action string, patterns []string) (git.GitignoreUpdateResult, error)
}

// gitChmodHostOS resolves the injected host-platform check, defaulting to runtime.GOOS.
func gitChmodHostOS(opts WorkProtocolOptions) string {
	if opts.HostOS != nil {
		if value := strings.ToLower(strings.TrimSpace(opts.HostOS())); value != "" {
			return value
		}
	}
	return goruntime.GOOS
}

// gitChmodMountable reports whether the Windows-only executable-mode tool is available: a Work
// session (never a read-only QC session), running on a Windows host, with a host-side Git workspace
// and a setter wired by the worker runner.
func gitChmodMountable(opts WorkProtocolOptions) bool {
	if opts.GitExecutableMode == nil || strings.TrimSpace(opts.HostWorkspaceDir) == "" {
		return false
	}
	if isReadOnlyQCSessionRole(opts.SessionRole) {
		return false
	}
	return gitChmodHostOS(opts) == "windows"
}

func gitChmodSchemaJSON() []byte {
	return nibsession.MustMarshalSchema(map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"required":             []string{"paths"},
		"properties": map[string]any{
			"paths": map[string]any{
				"type":        "array",
				"minItems":    1,
				"description": "Workspace-relative '/'-separated file paths to record in the Git index.",
				"items":       map[string]any{"type": "string"},
			},
			"executable": map[string]any{
				"type":        "boolean",
				"default":     true,
				"description": "true records mode 100755 (default); false records mode 100644.",
			},
		},
	})
}

// gitChmodHandler stages validated paths and records their executable bit through the host Git
// boundary, so the Agent never has to read or write `.git` itself.
func gitChmodHandler(opts WorkProtocolOptions) runtime.ToolHandler {
	return func(ctx context.Context, call runtime.ToolInvocation) (runtime.ToolOutput, error) {
		if isReadOnlyQCSessionRole(opts.SessionRole) {
			return nibsession.ModelProtocolRejection(fmt.Sprintf("%s is forbidden in read-only QC sessions", ToolSofaGitChmod)), nil
		}
		if gitChmodHostOS(opts) != "windows" {
			return nibsession.ModelProtocolRejection(fmt.Sprintf("%s is only available on Windows hosts", ToolSofaGitChmod)), nil
		}
		if opts.GitExecutableMode == nil || strings.TrimSpace(opts.HostWorkspaceDir) == "" {
			return runtime.ToolOutput{
				ResultType:       runtime.HostToolResultFailure,
				TextResultForLLM: fmt.Sprintf("%s host Git workspace is not configured", ToolSofaGitChmod),
				HandlerError:     "host git workspace is not configured",
			}, nil
		}

		var req struct {
			Paths      []string `json:"paths"`
			Executable *bool    `json:"executable"`
		}
		if err := nibsession.DecodeStrictJSONObject(call.ArgumentsJSON, &req); err != nil {
			return nibsession.ModelProtocolRejection(fmt.Sprintf("invalid %s arguments: %v", ToolSofaGitChmod, err)), nil
		}
		executable := true
		if req.Executable != nil {
			executable = *req.Executable
		}

		paths, err := validateGitChmodPaths(opts.HostWorkspaceDir, req.Paths, opts.WritablePaths)
		if err != nil {
			return nibsession.ModelProtocolRejection(err.Error()), nil
		}
		if err := opts.GitExecutableMode.SetExecutableMode(ctx, opts.HostWorkspaceDir, paths, executable); err != nil {
			return runtime.ToolOutput{
				ResultType:       runtime.HostToolResultFailure,
				TextResultForLLM: fmt.Sprintf("%s failed: %v", ToolSofaGitChmod, err),
				HandlerError:     err.Error(),
			}, nil
		}

		mode := "100644"
		if executable {
			mode = "100755"
		}
		return nibsession.ModelAcceptedJSON(map[string]any{
			"accepted":   true,
			"paths":      paths,
			"executable": executable,
			"mode":       mode,
		}), nil
	}
}

// validateGitChmodPaths enforces the sofa_git_chmod path fence. Every path must be a normalized
// workspace-relative POSIX path that stays inside the workspace, is not a symlink, resolves to a
// regular file inside the workspace root, never touches Git metadata, and matches writable_paths.
func validateGitChmodPaths(workspaceDir string, paths, writablePaths []string) ([]string, error) {
	if strings.TrimSpace(workspaceDir) == "" {
		return nil, errors.New("git chmod requires a host workspace directory")
	}
	if len(paths) == 0 {
		return nil, errors.New("git chmod requires at least one workspace-relative path")
	}
	root, err := filepath.Abs(filepath.Clean(workspaceDir))
	if err != nil {
		return nil, fmt.Errorf("git chmod workspace %q: %w", workspaceDir, err)
	}
	rootInfo, err := os.Stat(root)
	if err != nil {
		return nil, fmt.Errorf("git chmod workspace %q: %w", workspaceDir, err)
	}
	if !rootInfo.IsDir() {
		return nil, fmt.Errorf("git chmod workspace %q is not a directory", workspaceDir)
	}
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil, fmt.Errorf("git chmod workspace %q: %w", workspaceDir, err)
	}

	seen := make(map[string]struct{}, len(paths))
	validated := make([]string, 0, len(paths))
	for _, raw := range paths {
		rel, err := normalizeGitChmodPath(raw)
		if err != nil {
			return nil, err
		}
		if _, dup := seen[rel]; dup {
			continue
		}
		if !gitChmodPathWritable(rel, writablePaths) {
			return nil, fmt.Errorf("git chmod path %q is outside writable_paths", raw)
		}
		target := filepath.Join(root, filepath.FromSlash(rel))
		info, err := os.Lstat(target)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil, fmt.Errorf("git chmod path %q does not exist", raw)
			}
			return nil, fmt.Errorf("git chmod path %q: %w", raw, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("git chmod path %q must not be a symlink", raw)
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("git chmod path %q must be a regular file", raw)
		}
		resolved, err := filepath.EvalSymlinks(target)
		if err != nil {
			return nil, fmt.Errorf("git chmod path %q: %w", raw, err)
		}
		if !pathWithinRoot(resolvedRoot, resolved) {
			return nil, fmt.Errorf("git chmod path %q resolves outside the workspace", raw)
		}
		seen[rel] = struct{}{}
		validated = append(validated, rel)
	}
	return validated, nil
}

// normalizeGitChmodPath accepts only canonical workspace-relative '/'-separated paths. Inputs are
// never cleaned into shape: an absolute path, a drive prefix, a Windows stream name, a backslash, a
// '.' or '..' segment, a duplicate separator, or any '.git' segment is rejected outright.
func normalizeGitChmodPath(raw string) (string, error) {
	if strings.TrimSpace(raw) == "" {
		return "", errors.New("git chmod path must not be empty")
	}
	if strings.ContainsRune(raw, 0) {
		return "", fmt.Errorf("git chmod path %q must not contain NUL", raw)
	}
	if strings.Contains(raw, `\`) {
		return "", fmt.Errorf("git chmod path %q must use '/' separators", raw)
	}
	if strings.HasPrefix(raw, "/") || (len(raw) >= 2 && ((raw[0] >= 'a' && raw[0] <= 'z') || (raw[0] >= 'A' && raw[0] <= 'Z')) && raw[1] == ':') {
		return "", fmt.Errorf("git chmod path %q must be workspace-relative", raw)
	}
	if strings.Contains(raw, ":") {
		return "", fmt.Errorf("git chmod path %q must not contain ':'", raw)
	}
	segments := strings.Split(raw, "/")
	for _, segment := range segments {
		switch segment {
		case "":
			return "", fmt.Errorf("git chmod path %q must be normalized", raw)
		case ".", "..":
			return "", fmt.Errorf("git chmod path %q must not contain '.' or '..' segments", raw)
		}
		if strings.EqualFold(segment, ".git") {
			return "", fmt.Errorf("git chmod path %q must not target .git", raw)
		}
	}
	if cleaned := path.Clean(raw); cleaned != raw {
		return "", fmt.Errorf("git chmod path %q must be normalized", raw)
	}
	return raw, nil
}

// gitChmodPathWritable mirrors writable_paths semantics: nil allows every path, an explicit empty
// list forbids every path, and otherwise the path must match one glob.
func gitChmodPathWritable(rel string, writablePaths []string) bool {
	if writablePaths == nil {
		return true
	}
	for _, pattern := range writablePaths {
		if git.MatchGlob(pattern, rel) {
			return true
		}
	}
	return false
}

// pathWithinRoot reports whether resolved stays inside resolvedRoot (both absolute, symlink-free).
func pathWithinRoot(resolvedRoot, resolved string) bool {
	rel, err := filepath.Rel(resolvedRoot, resolved)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// sofaGitWorkProtocolExtension mounts the sofa-only host Git tools through the
// generic nib/session Work tool extension point.
type sofaGitWorkProtocolExtension struct{}

func (sofaGitWorkProtocolExtension) ContributeWorkProtocolTools(
	gates *GateController,
	opts WorkProtocolOptions,
) ([]runtime.HostToolSpec, map[string]runtime.ToolHandler) {
	var specs []runtime.HostToolSpec
	handlers := make(map[string]runtime.ToolHandler)

	if gitChmodMountable(opts) {
		specs = append(specs, runtime.HostToolSpec{
			Name:                 ToolSofaGitChmod,
			Description:          "Record the Git executable bit (100755/100644) for workspace files on a Windows host without touching .git. Paths must stay inside the workspace and writable_paths.",
			ParametersJSONSchema: gitChmodSchemaJSON(),
		})
		handlers[ToolSofaGitChmod] = gates.WrapHostTool(ToolSofaGitChmod, HostToolBusiness, "", gitChmodHandler(opts))
	}

	if gitignoreMountable(opts) {
		specs = append(specs, runtime.HostToolSpec{
			Name:                 ToolSofaGitignore,
			Description:          "Read or update the workspace .gitignore without disturbing existing rules or comments. Use it instead of editing .gitignore directly so the change stays exempt from writable_paths.",
			ParametersJSONSchema: gitignoreSchemaJSON(),
		})
		handlers[ToolSofaGitignore] = gates.WrapHostTool(ToolSofaGitignore, HostToolBusiness, "", gitignoreHandler(opts))
	}

	return specs, handlers
}

func init() {
	RegisterWorkProtocolExtension(sofaGitWorkProtocolExtension{})
	nibsession.IgnoreRuleToolName = ToolSofaGitignore
}
