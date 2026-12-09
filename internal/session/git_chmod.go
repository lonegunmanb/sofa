package session

import (
	"context"
	"fmt"
	goruntime "runtime"
	"strings"

	"github.com/lonegunmanb/sofa/internal/harness/runtime"
)

const ToolSofaGitChmod = "sofa_git_chmod"

// GitExecutableModeSetter records a Git executable bit without touching `.git` from the Agent side.
// *git.CLIAdapter implements it; tests inject a fake.
type GitExecutableModeSetter interface {
	SetExecutableMode(ctx context.Context, workspaceDir string, paths []string, executable bool) error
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
	return mustMarshalSchema(map[string]any{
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
			return modelProtocolRejection(fmt.Sprintf("%s is forbidden in read-only QC sessions", ToolSofaGitChmod)), nil
		}
		if gitChmodHostOS(opts) != "windows" {
			return modelProtocolRejection(fmt.Sprintf("%s is only available on Windows hosts", ToolSofaGitChmod)), nil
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
		if err := decodeStrictJSONObject(call.ArgumentsJSON, &req); err != nil {
			return modelProtocolRejection(fmt.Sprintf("invalid %s arguments: %v", ToolSofaGitChmod, err)), nil
		}
		executable := true
		if req.Executable != nil {
			executable = *req.Executable
		}

		paths, err := validateGitChmodPaths(opts.HostWorkspaceDir, req.Paths, opts.WritablePaths)
		if err != nil {
			return modelProtocolRejection(err.Error()), nil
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
		return modelAcceptedJSON(map[string]any{
			"accepted":   true,
			"paths":      paths,
			"executable": executable,
			"mode":       mode,
		}), nil
	}
}
