package session

import (
	"context"
	"fmt"
	"strings"

	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/harness/runtime"
)

const ToolSofaGitignore = "sofa_gitignore"

// GitignoreHost reads and edits the workspace `.gitignore` on the host side. *git.CLIAdapter
// implements it (see git.CLIAdapter.ReadGitignore / UpdateGitignore); tests inject a fake.
type GitignoreHost interface {
	ReadGitignore(ctx context.Context, workspaceDir string) (git.GitignoreReadResult, error)
	UpdateGitignore(ctx context.Context, workspaceDir, action string, patterns []string) (git.GitignoreUpdateResult, error)
}

// gitignoreMountable reports whether sofa_gitignore is available for this session. It is a Work
// tool: a read-only QC audit must never be able to widen or narrow the workspace ignore rules it is
// auditing, and the tool needs a host-side Git workspace plus a wired host editor.
func gitignoreMountable(opts WorkProtocolOptions) bool {
	if opts.GitignoreHost == nil || strings.TrimSpace(opts.GitignoreWorkspaceDir) == "" {
		return false
	}
	return !isReadOnlyQCSessionRole(opts.SessionRole)
}

func gitignoreSchemaJSON() []byte {
	return mustMarshalSchema(map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"required":             []string{"action"},
		"properties": map[string]any{
			"action": map[string]any{
				"type":        "string",
				"enum":        []string{git.GitignoreActionRead, git.GitignoreActionAdd, git.GitignoreActionRemove},
				"description": "read returns the current .gitignore; add/remove insert or delete exact patterns while preserving existing rules and comments.",
			},
			"patterns": map[string]any{
				"type":        "array",
				"maxItems":    256,
				"description": "Gitignore patterns to add or remove (ignored for read). Matched exactly, never as a regex.",
				"items":       map[string]any{"type": "string", "maxLength": 512},
			},
		},
	})
}

// gitignoreHandler lets the Agent inspect or repair `.gitignore` without touching it through bash or
// the edit tool, so the host can still detect direct tampering by comparing SHA-256 digests.
func gitignoreHandler(opts WorkProtocolOptions) runtime.ToolHandler {
	return func(ctx context.Context, call runtime.ToolInvocation) (runtime.ToolOutput, error) {
		if isReadOnlyQCSessionRole(opts.SessionRole) {
			return modelProtocolRejection(fmt.Sprintf("%s is forbidden in read-only QC sessions", ToolSofaGitignore)), nil
		}
		if opts.GitignoreHost == nil || strings.TrimSpace(opts.GitignoreWorkspaceDir) == "" {
			return runtime.ToolOutput{
				ResultType:       runtime.HostToolResultFailure,
				TextResultForLLM: fmt.Sprintf("%s host Git workspace is not configured", ToolSofaGitignore),
				HandlerError:     "host git workspace is not configured",
			}, nil
		}

		var req struct {
			Action   string   `json:"action"`
			Patterns []string `json:"patterns"`
		}
		if err := decodeStrictJSONObject(call.ArgumentsJSON, &req); err != nil {
			return modelProtocolRejection(fmt.Sprintf("invalid %s arguments: %v", ToolSofaGitignore, err)), nil
		}
		action := strings.ToLower(strings.TrimSpace(req.Action))
		switch action {
		case git.GitignoreActionRead:
			result, err := opts.GitignoreHost.ReadGitignore(ctx, opts.GitignoreWorkspaceDir)
			if err != nil {
				return gitignoreFailure(action, err), nil
			}
			return modelAcceptedJSON(map[string]any{
				"accepted": true,
				"action":   action,
				"path":     result.Path,
				"content":  result.Content,
				"patterns": result.Patterns,
				"trusted":  result.Trusted,
			}), nil
		case git.GitignoreActionAdd, git.GitignoreActionRemove:
			result, err := opts.GitignoreHost.UpdateGitignore(ctx, opts.GitignoreWorkspaceDir, action, req.Patterns)
			if err != nil {
				return gitignoreFailure(action, err), nil
			}
			return modelAcceptedJSON(map[string]any{
				"accepted": true,
				"action":   action,
				"path":     result.Path,
				"added":    result.Added,
				"removed":  result.Removed,
				"skipped":  result.Skipped,
				"patterns": result.Patterns,
				"warnings": result.Warnings,
				"sha256":   result.SHA256,
				"trusted":  result.Trusted,
			}), nil
		default:
			return modelProtocolRejection(fmt.Sprintf("invalid %s action %q: expected read, add, or remove", ToolSofaGitignore, req.Action)), nil
		}
	}
}

func gitignoreFailure(action string, err error) runtime.ToolOutput {
	return runtime.ToolOutput{
		ResultType:       runtime.HostToolResultFailure,
		TextResultForLLM: fmt.Sprintf("%s %s failed: %v", ToolSofaGitignore, action, err),
		HandlerError:     err.Error(),
	}
}
