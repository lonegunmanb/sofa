package session

// The previous-epoch inspection tools are a sofa-host concern: they need a real Git executable to
// read a superseded baseline. The nib substrate only carries the pure PreviousEpochReference DTO,
// and this file injects the concrete implementations through the generic Work tool extension point.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	nibsession "github.com/lonegunmanb/sofa/nib/session"
)

const (
	// ToolSofaPreviousChangedFiles lists the files changed between the previous baseline's source
	// base and final commit.
	ToolSofaPreviousChangedFiles = "sofa_previous_changed_files"
	// ToolSofaPreviousFile reads one file exactly as it existed in the previous final commit.
	ToolSofaPreviousFile = "sofa_previous_file"
	// ToolSofaPreviousDiff returns the unified diff between the previous source base and final commit.
	ToolSofaPreviousDiff = "sofa_previous_diff"
	// ToolSofaPreviousArtifact lists or reads the previous attempt's staged artifacts.
	ToolSofaPreviousArtifact = "sofa_previous_artifact"

	previousEpochArtifactReadLimit = 4 << 20
	previousEpochToolOutputLimit   = 8 << 20
	previousEpochArtifactMaxFiles  = 2000
)

// commitSHALowerPattern mirrors the frozen Git commit-SHA shape (40-hex SHA-1 or 64-hex SHA-256)
// without importing a concrete git implementation into the substrate.
var commitSHALowerPattern = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)

func isValidCommitSHA(sha string) bool {
	return commitSHALowerPattern.MatchString(sha)
}

// PreviousEpochReference is the host-side, read-only view of the baseline a rework replaced.
// WorkspaceDir is a full Git checkout of SourceFinalSHA and ArtifactsDir is the restored staging
// tree. Nothing in this descriptor is ever resumed as the active workspace.
//
// The descriptor is a pure DTO: the concrete Git and filesystem inspection lives on the sofa host
// side so the substrate never has to run a Git executable.
type PreviousEpochReference struct {
	Seq uint64 `json:"seq"`
	// SourceBranch is the superseded epoch's checkpoint branch. It is where the deterministic
	// migration fetches SourceFinalSHA from on a fresh machine.
	SourceBranch   string `json:"source_branch,omitempty"`
	SourceBaseSHA  string `json:"source_base_sha"`
	SourceFinalSHA string `json:"source_final_sha"`
	WorkspaceDir   string `json:"workspace_dir"`
	ArtifactsDir   string `json:"artifacts_dir"`
	HasArtifacts   bool   `json:"has_artifacts"`
}

// Valid reports whether the reference can serve read-only queries.
func (r *PreviousEpochReference) Valid() bool {
	return r != nil &&
		isValidCommitSHA(r.SourceBaseSHA) &&
		isValidCommitSHA(r.SourceFinalSHA) &&
		strings.TrimSpace(r.WorkspaceDir) != ""
}

// PreviousEpochProtocolTools mounts the read-only previous-epoch inspection tools. It returns no
// specs when no valid reference exists, so a fresh node never sees dangling tools.
func PreviousEpochProtocolTools(gates *GateController, ref *PreviousEpochReference) ([]runtime.HostToolSpec, map[string]runtime.ToolHandler) {
	if !ref.Valid() {
		return nil, nil
	}
	specs := []runtime.HostToolSpec{
		{
			Name:                 ToolSofaPreviousChangedFiles,
			Description:          "List files changed between the previous baseline's SourceBaseSHA and SourceFinalSHA. Arguments: {}.",
			ParametersJSONSchema: previousEpochEmptySchemaJSON(),
		},
		{
			Name:                 ToolSofaPreviousFile,
			Description:          "Read a file exactly as it existed at the previous baseline's SourceFinalSHA. Arguments: {\"path\":\"workspace/relative/path\"}.",
			ParametersJSONSchema: previousEpochPathSchemaJSON(),
		},
		{
			Name:                 ToolSofaPreviousDiff,
			Description:          "Return the unified diff SourceBaseSHA..SourceFinalSHA. Arguments: {\"path\":\"optional/workspace/relative/path\"}.",
			ParametersJSONSchema: previousEpochPathSchemaJSON(),
		},
		{
			Name:                 ToolSofaPreviousArtifact,
			Description:          "List the previous attempt's staged artifacts, or read one regular file. Arguments: {\"path\":\"optional/artifacts/relative/path\"}.",
			ParametersJSONSchema: previousEpochPathSchemaJSON(),
		},
	}
	handlers := map[string]runtime.ToolHandler{
		ToolSofaPreviousChangedFiles: previousChangedFilesHandler(ref),
		ToolSofaPreviousFile:         previousFileHandler(ref),
		ToolSofaPreviousDiff:         previousDiffHandler(ref),
		ToolSofaPreviousArtifact:     previousArtifactHandler(ref),
	}
	if gates != nil {
		for name, handler := range handlers {
			handlers[name] = gates.WrapHostTool(name, HostToolReadOnly, "", handler)
		}
	}
	return specs, handlers
}

// sofaPreviousEpochWorkProtocolExtension mounts the previous-epoch tools only when a Work session
// carries a valid reference.
type sofaPreviousEpochWorkProtocolExtension struct{}

func (sofaPreviousEpochWorkProtocolExtension) ContributeWorkProtocolTools(
	gates *GateController,
	opts WorkProtocolOptions,
) ([]runtime.HostToolSpec, map[string]runtime.ToolHandler) {
	return PreviousEpochProtocolTools(gates, opts.PreviousEpoch)
}

func init() {
	RegisterWorkProtocolExtension(sofaPreviousEpochWorkProtocolExtension{})
}

func previousChangedFilesHandler(ref *PreviousEpochReference) runtime.ToolHandler {
	return func(ctx context.Context, _ runtime.ToolInvocation) (runtime.ToolOutput, error) {
		if !ref.Valid() {
			return previousEpochRejection("previous epoch reference is not available")
		}
		out, err := runPreviousGit(ctx, ref.WorkspaceDir, "diff", "--name-status", "--no-color", ref.SourceBaseSHA, ref.SourceFinalSHA)
		if err != nil {
			return previousEpochRejection(err.Error())
		}
		files := parsePreviousNameStatus(out)
		return nibsession.ModelAcceptedJSON(map[string]any{
			"seq":              ref.Seq,
			"source_base_sha":  ref.SourceBaseSHA,
			"source_final_sha": ref.SourceFinalSHA,
			"files":            files,
		}), nil
	}
}

type previousFileChange struct {
	Status  string `json:"status"`
	Path    string `json:"path"`
	OldPath string `json:"old_path,omitempty"`
}

func parsePreviousNameStatus(out string) []previousFileChange {
	files := make([]previousFileChange, 0, 8)
	for _, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		parts := strings.Split(line, "\t")
		if len(parts) < 2 {
			continue
		}
		change := previousFileChange{Status: strings.TrimSpace(parts[0]), Path: parts[len(parts)-1]}
		if (strings.HasPrefix(change.Status, "R") || strings.HasPrefix(change.Status, "C")) && len(parts) >= 3 {
			change.OldPath = parts[1]
		}
		files = append(files, change)
	}
	return files
}

func previousFileHandler(ref *PreviousEpochReference) runtime.ToolHandler {
	return func(ctx context.Context, call runtime.ToolInvocation) (runtime.ToolOutput, error) {
		if !ref.Valid() {
			return previousEpochRejection("previous epoch reference is not available")
		}
		rel, err := decodePreviousPathArgument(call.ArgumentsJSON, true)
		if err != nil {
			return previousEpochRejection(err.Error())
		}
		out, err := runPreviousGit(ctx, ref.WorkspaceDir, "show", ref.SourceFinalSHA+":"+rel)
		if err != nil {
			return previousEpochRejection(err.Error())
		}
		if len(out) > previousEpochToolOutputLimit {
			out = out[:previousEpochToolOutputLimit]
		}
		return runtime.ToolOutput{ResultType: runtime.HostToolResultSuccess, TextResultForLLM: out}, nil
	}
}

func previousDiffHandler(ref *PreviousEpochReference) runtime.ToolHandler {
	return func(ctx context.Context, call runtime.ToolInvocation) (runtime.ToolOutput, error) {
		if !ref.Valid() {
			return previousEpochRejection("previous epoch reference is not available")
		}
		rel, err := decodePreviousPathArgument(call.ArgumentsJSON, false)
		if err != nil {
			return previousEpochRejection(err.Error())
		}
		args := []string{"diff", "--no-color", ref.SourceBaseSHA, ref.SourceFinalSHA}
		if rel != "" {
			args = append(args, "--", rel)
		}
		out, err := runPreviousGit(ctx, ref.WorkspaceDir, args...)
		if err != nil {
			return previousEpochRejection(err.Error())
		}
		if len(out) > previousEpochToolOutputLimit {
			out = out[:previousEpochToolOutputLimit] + "\n[diff truncated]\n"
		}
		return runtime.ToolOutput{ResultType: runtime.HostToolResultSuccess, TextResultForLLM: out}, nil
	}
}

func previousArtifactHandler(ref *PreviousEpochReference) runtime.ToolHandler {
	return func(_ context.Context, call runtime.ToolInvocation) (runtime.ToolOutput, error) {
		if !ref.Valid() {
			return previousEpochRejection("previous epoch reference is not available")
		}
		if !ref.HasArtifacts {
			return nibsession.ModelAcceptedJSON(map[string]any{"entries": []any{}, "has_artifacts": false}), nil
		}
		rel, err := decodePreviousPathArgument(call.ArgumentsJSON, false)
		if err != nil {
			return previousEpochRejection(err.Error())
		}
		if strings.TrimSpace(ref.ArtifactsDir) == "" {
			return previousEpochRejection("previous artifacts directory is not available")
		}
		if rel == "" {
			entries, err := listPreviousArtifacts(ref.ArtifactsDir)
			if err != nil {
				return previousEpochRejection(err.Error())
			}
			return nibsession.ModelAcceptedJSON(map[string]any{"entries": entries, "has_artifacts": true}), nil
		}
		content, err := readPreviousArtifactFile(ref.ArtifactsDir, rel)
		if err != nil {
			return previousEpochRejection(err.Error())
		}
		return runtime.ToolOutput{ResultType: runtime.HostToolResultSuccess, TextResultForLLM: content}, nil
	}
}

type previousArtifactEntry struct {
	Path      string `json:"path"`
	Directory bool   `json:"directory,omitempty"`
	SizeBytes int64  `json:"size_bytes,omitempty"`
}

func listPreviousArtifacts(rootDir string) ([]previousArtifactEntry, error) {
	root, err := os.OpenRoot(rootDir)
	if err != nil {
		return nil, fmt.Errorf("open previous artifacts: %w", err)
	}
	defer func() { _ = root.Close() }()
	var out []previousArtifactEntry
	var walk func(rel string) error
	walk = func(rel string) error {
		dir, err := root.Open(rel)
		if err != nil {
			return err
		}
		entries, readErr := dir.ReadDir(-1)
		_ = dir.Close()
		if readErr != nil {
			return readErr
		}
		sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
		for _, entry := range entries {
			if len(out) >= previousEpochArtifactMaxFiles {
				return nil
			}
			child := path.Join(rel, entry.Name())
			info, statErr := root.Lstat(child)
			if statErr != nil {
				return statErr
			}
			if info.Mode()&fs.ModeSymlink != 0 {
				continue
			}
			item := previousArtifactEntry{Path: child, Directory: info.IsDir()}
			if !info.IsDir() {
				item.SizeBytes = info.Size()
			}
			out = append(out, item)
			if info.IsDir() {
				if err := walk(child); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err := walk("."); err != nil {
		return nil, fmt.Errorf("list previous artifacts: %w", err)
	}
	return out, nil
}

func readPreviousArtifactFile(rootDir, rel string) (string, error) {
	clean, err := cleanPreviousRelativePath(rel)
	if err != nil {
		return "", err
	}
	root, err := os.OpenRoot(rootDir)
	if err != nil {
		return "", fmt.Errorf("open previous artifacts: %w", err)
	}
	defer func() { _ = root.Close() }()
	info, err := root.Lstat(clean)
	if err != nil {
		return "", err
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		return "", fmt.Errorf("previous artifact %q is a symlink, which is forbidden", clean)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("previous artifact %q is not a regular file", clean)
	}
	f, err := root.Open(clean)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, previousEpochArtifactReadLimit+1))
	if err != nil {
		return "", err
	}
	if len(data) > previousEpochArtifactReadLimit {
		return "", fmt.Errorf("previous artifact %q exceeds the %d byte read limit", clean, previousEpochArtifactReadLimit)
	}
	return string(data), nil
}

func runPreviousGit(ctx context.Context, workspaceDir string, args ...string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	cmd := exec.CommandContext(ctx, "git", args...) //nolint:gosec // G204: vetted git subprocess with internal arguments
	cmd.Dir = workspaceDir
	cmd.Env = append(os.Environ(), "GIT_OPTIONAL_LOCKS=0", "GIT_TERMINAL_PROMPT=0")
	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		detail := strings.TrimSpace(stderr.String())
		if detail == "" {
			detail = err.Error()
		}
		return "", fmt.Errorf("read previous epoch with git %s: %s", strings.Join(args, " "), detail)
	}
	return stdout.String(), nil
}

func decodePreviousPathArgument(raw []byte, required bool) (string, error) {
	var args struct {
		Path string `json:"path"`
	}
	if len(strings.TrimSpace(string(raw))) > 0 {
		dec := json.NewDecoder(strings.NewReader(string(raw)))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&args); err != nil {
			return "", fmt.Errorf("invalid previous-epoch arguments: %w", err)
		}
	}
	if strings.TrimSpace(args.Path) == "" {
		if required {
			return "", errors.New("previous-epoch tool requires a workspace-relative path")
		}
		return "", nil
	}
	return cleanPreviousRelativePath(args.Path)
}

func cleanPreviousRelativePath(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	if strings.ContainsAny(trimmed, "\x00\\:") {
		return "", fmt.Errorf("previous-epoch path %q contains a forbidden character", trimmed)
	}
	if strings.HasPrefix(trimmed, "/") {
		return "", fmt.Errorf("previous-epoch path %q must be relative", trimmed)
	}
	clean := path.Clean(trimmed)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("previous-epoch path %q escapes its root", trimmed)
	}
	if filepath.IsAbs(clean) {
		return "", fmt.Errorf("previous-epoch path %q must be relative", trimmed)
	}
	return clean, nil
}

func previousEpochRejection(message string) (runtime.ToolOutput, error) {
	return runtime.ToolOutput{
		ResultType:       runtime.HostToolResultFailure,
		TextResultForLLM: message,
		HandlerError:     message,
	}, nil
}

func previousEpochEmptySchemaJSON() []byte {
	return nibsession.MustMarshalSchema(map[string]any{
		"type":                 "object",
		"properties":           map[string]any{},
		"additionalProperties": false,
	})
}

func previousEpochPathSchemaJSON() []byte {
	return nibsession.MustMarshalSchema(map[string]any{
		"type": "object",
		"properties": map[string]any{
			"path": map[string]any{"type": "string", "description": "Optional relative path"},
		},
		"additionalProperties": false,
	})
}
