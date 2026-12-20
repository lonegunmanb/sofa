package cli

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/hashicorp/hcl/v2"
	"github.com/lonegunmanb/sofa/internal/mcpserver"
	"github.com/lonegunmanb/sofa/internal/project"
	"github.com/spf13/cobra"
)

// Local authoring tool names. They are namespaced so the workspace filesystem surface can never be
// confused with a control-plane tool.
const (
	localToolInit     = "sofa_local_init"
	localToolValidate = "sofa_local_validate"
	localToolPlan     = "sofa_local_plan"
	localToolApply    = "sofa_local_apply"

	// defaultLocalPlanFile is the archive name `sofa_local_plan` writes when no out_path is given.
	defaultLocalPlanFile = "plan.sofaplan"
)

func newMCPCommand(opts Options) *cobra.Command {
	command := &cobra.Command{
		Use:   "mcp",
		Short: "Expose the sofa control plane to MCP clients",
	}
	command.AddCommand(newMCPStdioCommand(opts))
	return command
}

func newMCPStdioCommand(opts Options) *cobra.Command {
	var (
		cf             clientFlags
		localAuthoring bool
		workspaceRoot  string
	)
	command := &cobra.Command{
		Use:   "stdio",
		Short: "Bridge the local MCP stdio transport to a remote sofa server /mcp endpoint",
		Long: "Bridge newline-delimited JSON-RPC frames read from stdin to the remote Streamable HTTP\n" +
			"MCP endpoint, and relay its JSON and Server-Sent Event frames back to stdout.\n" +
			"With --local-authoring, four sofa_local_* tools compile the local workspace with the same\n" +
			"planner as `sofa plan` and stream the result through a single-use upload ticket.",
		Args: usageArgs(cobra.NoArgs),
		RunE: func(command *cobra.Command, _ []string) error {
			client, err := newAPIClient(cf, opts)
			if err != nil {
				return err
			}
			root := strings.TrimSpace(workspaceRoot)
			if root == "" {
				root = strings.TrimSpace(opts.WorkingDir)
			}
			if root == "" {
				if root, err = os.Getwd(); err != nil {
					return fmt.Errorf("resolve working directory: %w", err)
				}
			}

			cfg := mcpserver.StdioBridgeConfig{
				Endpoint:       client.baseURL + mcpserver.MCPEndpointPath,
				Token:          client.token,
				HTTPClient:     &http.Client{Transport: http.DefaultTransport},
				In:             command.InOrStdin(),
				Out:            command.OutOrStdout(),
				Err:            command.ErrOrStderr(),
				LocalAuthoring: localAuthoring,
			}
			if localAuthoring {
				tools, toolErr := newLocalAuthoringTools(root, client.baseURL, opts, command.ErrOrStderr())
				if toolErr != nil {
					return toolErr
				}
				cfg.Provider = tools
			}

			bridge, err := mcpserver.NewStdioBridge(cfg)
			if err != nil {
				return err
			}
			return bridge.Run(command.Context())
		},
	}
	bindClientFlags(command, &cf)
	command.Flags().BoolVar(&localAuthoring, "local-authoring", false,
		"register the local sofa_local_* authoring tools and tolerate an unreachable remote endpoint")
	command.Flags().StringVar(&workspaceRoot, "workspace-root", "",
		"root directory every local tool path argument must stay inside (default: working directory)")
	return command
}

// localAuthoringTools implements mcpserver.LocalToolProvider. Every caller-supplied path is fenced
// against the resolved workspace root, and every compile goes through the existing `sofa apply`
// pipeline instead of re-implementing golden evaluation.
type localAuthoringTools struct {
	root       string
	baseURL    string
	opts       Options
	stderr     io.Writer
	httpClient *http.Client
}

func newLocalAuthoringTools(root, baseURL string, opts Options, stderr io.Writer) (*localAuthoringTools, error) {
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("resolve workspace root %q: %w", root, err)
	}
	resolved, err := realPath(abs)
	if err != nil {
		return nil, fmt.Errorf("resolve workspace root %q: %w", root, err)
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return nil, fmt.Errorf("inspect workspace root %q: %w", resolved, err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("workspace root %q is not a directory", resolved)
	}
	if stderr == nil {
		stderr = io.Discard
	}
	opts.WorkingDir = resolved
	return &localAuthoringTools{
		root:       resolved,
		baseURL:    strings.TrimRight(baseURL, "/"),
		opts:       opts,
		stderr:     stderr,
		httpClient: &http.Client{Transport: http.DefaultTransport},
	}, nil
}

// LocalTools returns the four descriptors merged into the remote catalogue.
func (l *localAuthoringTools) LocalTools() []mcpserver.LocalTool {
	objectSchema := func(properties map[string]any) map[string]any {
		return map[string]any{
			"type":                 "object",
			"properties":           properties,
			"additionalProperties": false,
		}
	}
	dirProp := map[string]any{
		"type":        "string",
		"description": "configuration directory inside the workspace root; defaults to the root",
	}
	varFilesProp := map[string]any{
		"type":        "array",
		"items":       map[string]any{"type": "string"},
		"description": "variable files inside the workspace root, applied in order",
	}
	varsProp := map[string]any{
		"type":        "object",
		"description": "input variable overrides keyed by variable name; they win over var_files",
	}
	return []mcpserver.LocalTool{
		{
			Name:        localToolInit,
			Title:       "Initialize local sofa workspace",
			Description: "Fetch modules and write <dir>/.sofa/plugins.lock.json for a local configuration directory.",
			InputSchema: objectSchema(map[string]any{"dir": dirProp}),
		},
		{
			Name:  localToolValidate,
			Title: "Validate local sofa configuration",
			Description: "Run golden syntax, type, variable validation and DAG cycle checks on a local " +
				"configuration directory, creating a throwaway state directory when .sofa is absent.",
			InputSchema: objectSchema(map[string]any{
				"dir":       dirProp,
				"var_files": varFilesProp,
				"vars":      varsProp,
			}),
			ReadOnly: true,
		},
		{
			Name:  localToolPlan,
			Title: "Compile local sofa configuration",
			Description: "Compile a local configuration directory into a self-contained .sofaplan archive " +
				"and return its path, SHA-256 and node count.",
			InputSchema: objectSchema(map[string]any{
				"dir":       dirProp,
				"out_path":  map[string]any{"type": "string", "description": "archive destination inside the workspace root"},
				"var_files": varFilesProp,
				"vars":      varsProp,
			}),
			ReadOnly: true,
		},
		{
			Name:  localToolApply,
			Title: "Apply a local configuration through an upload ticket",
			Description: "Compile a local configuration directory when needed, mint a single-use upload " +
				"ticket over the remote MCP session and stream the archive to it. Returns the pre-allocated run id.",
			InputSchema: objectSchema(map[string]any{
				"target_path": map[string]any{"type": "string", "description": "directory or .sofaplan file inside the workspace root"},
				"namespace":   map[string]any{"type": "string", "description": "target namespace; defaults to the server default"},
				"var_files":   varFilesProp,
				"vars":        varsProp,
			}),
		},
	}
}

// localAuthoringArgs is the union of the four tool argument objects.
type localAuthoringArgs struct {
	Dir        string         `json:"dir"`
	TargetPath string         `json:"target_path"`
	OutPath    string         `json:"out_path"`
	Namespace  string         `json:"namespace"`
	VarFiles   []string       `json:"var_files"`
	Vars       map[string]any `json:"vars"`
}

// CallLocalTool dispatches one local tool call.
func (l *localAuthoringTools) CallLocalTool(ctx context.Context, name string, raw json.RawMessage, remote mcpserver.RemoteCaller) (mcpserver.LocalToolResult, error) {
	var args localAuthoringArgs
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &args); err != nil {
			return mcpserver.LocalToolResult{}, mcpserver.NewInvalidParamsError("malformed arguments: %v", err)
		}
	}
	switch name {
	case localToolInit:
		return l.init(ctx, args)
	case localToolValidate:
		return l.validate(ctx, args)
	case localToolPlan:
		return l.plan(ctx, args)
	case localToolApply:
		return l.apply(ctx, args, remote)
	default:
		return mcpserver.LocalToolResult{}, mcpserver.NewInvalidParamsError("unknown local tool %q", name)
	}
}

func (l *localAuthoringTools) init(ctx context.Context, args localAuthoringArgs) (mcpserver.LocalToolResult, error) {
	dir, err := l.fenceDir(args.Dir)
	if err != nil {
		return mcpserver.LocalToolResult{}, err
	}
	stateDir := filepath.Join(dir, ".sofa")
	if err := project.Init(ctx, dir, stateDir, project.InitOptions{
		Fetch:               l.opts.Fetch,
		ReleaseFetcher:      l.opts.ReleaseFetcher,
		AttestationVerifier: l.opts.AttestationVerifier,
		LookupEnv:           l.opts.LookupEnv,
	}); err != nil {
		//nolint:nilerr // the tool reports failures in-band via the IsError payload.
		return mcpserver.LocalToolResult{
			Payload: map[string]any{"ok": false, "dir": dir, "error": err.Error()},
			IsError: true,
		}, nil
	}
	return mcpserver.LocalToolResult{Payload: map[string]any{
		"ok":          true,
		"dir":         dir,
		"state_dir":   stateDir,
		"lock_file":   filepath.Join(stateDir, "plugins.lock.json"),
		"initialized": true,
	}}, nil
}

func (l *localAuthoringTools) validate(ctx context.Context, args localAuthoringArgs) (mcpserver.LocalToolResult, error) {
	dir, bindings, err := l.prepare(args)
	if err != nil {
		return mcpserver.LocalToolResult{}, err
	}
	archive, compileErr := compileDirToSofaplanArchive(ctx, dir, bindings, l.opts, l.stderr)
	if compileErr != nil {
		return mcpserver.LocalToolResult{
			Payload: map[string]any{
				"ok":          false,
				"dir":         dir,
				"diagnostics": diagnosticsFromError(compileErr),
			},
			IsError: true,
		}, nil
	}
	nodes := archive.NodeCount
	archive.Close()
	return mcpserver.LocalToolResult{Payload: map[string]any{
		"ok":          true,
		"dir":         dir,
		"node_count":  nodes,
		"diagnostics": []localDiagnostic{},
	}}, nil
}

func (l *localAuthoringTools) plan(ctx context.Context, args localAuthoringArgs) (mcpserver.LocalToolResult, error) {
	dir, bindings, err := l.prepare(args)
	if err != nil {
		return mcpserver.LocalToolResult{}, err
	}
	outPath, err := l.fenceOutPath(args.OutPath, dir)
	if err != nil {
		return mcpserver.LocalToolResult{}, err
	}
	archive, compileErr := compileDirToSofaplanArchive(ctx, dir, bindings, l.opts, l.stderr)
	if compileErr != nil {
		return mcpserver.LocalToolResult{
			Payload: map[string]any{
				"ok":          false,
				"dir":         dir,
				"diagnostics": diagnosticsFromError(compileErr),
			},
			IsError: true,
		}, nil
	}
	defer archive.Close()
	if err := l.publishArchive(archive.Path, outPath); err != nil {
		return mcpserver.LocalToolResult{}, err
	}
	return mcpserver.LocalToolResult{Payload: map[string]any{
		"ok":          true,
		"plan_path":   outPath,
		"plan_sha256": archive.SHA256,
		"node_count":  archive.NodeCount,
	}}, nil
}

func (l *localAuthoringTools) apply(ctx context.Context, args localAuthoringArgs, remote mcpserver.RemoteCaller) (mcpserver.LocalToolResult, error) {
	if remote == nil {
		return mcpserver.LocalToolResult{}, fmt.Errorf("%s requires an authenticated remote MCP session", localToolApply)
	}
	target, err := l.fenceDir(args.TargetPath)
	if err != nil {
		return mcpserver.LocalToolResult{}, err
	}
	planPath := target
	info, err := os.Stat(target)
	if err != nil {
		return mcpserver.LocalToolResult{}, fmt.Errorf("inspect apply target %q: %w", target, err)
	}
	if info.IsDir() {
		bindings, bindErr := l.bindings(args, target)
		if bindErr != nil {
			return mcpserver.LocalToolResult{}, bindErr
		}
		archive, compileErr := compileDirToSofaplanArchive(ctx, target, bindings, l.opts, l.stderr)
		if compileErr != nil {
			return mcpserver.LocalToolResult{
				Payload: map[string]any{
					"ok":          false,
					"dir":         target,
					"diagnostics": diagnosticsFromError(compileErr),
				},
				IsError: true,
			}, nil
		}
		defer archive.Close()
		planPath = archive.Path
	} else if len(args.VarFiles) > 0 || len(args.Vars) > 0 {
		return mcpserver.LocalToolResult{}, mcpserver.NewInvalidParamsError(
			"var_files and vars cannot be used when applying a prebuilt .sofaplan file")
	}

	namespace := strings.TrimSpace(args.Namespace)
	mintArgs := map[string]any{}
	if namespace != "" {
		mintArgs["namespace"] = namespace
	}
	minted, err := remote.CallTool(ctx, mcpserver.ToolMintPlanUpload, mintArgs)
	if err != nil {
		return mcpserver.LocalToolResult{}, err
	}
	var envelope struct {
		UploadURL string    `json:"upload_url"`
		RunID     string    `json:"run_id"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	if err := json.Unmarshal(minted, &envelope); err != nil {
		return mcpserver.LocalToolResult{}, fmt.Errorf("decode %s result: %w", mcpserver.ToolMintPlanUpload, err)
	}
	uploadURL, err := l.resolveUploadURL(envelope.UploadURL)
	if err != nil {
		return mcpserver.LocalToolResult{}, err
	}
	created, err := l.uploadPlan(ctx, uploadURL, planPath)
	if err != nil {
		return mcpserver.LocalToolResult{}, err
	}
	if created.RunID == "" {
		created.RunID = envelope.RunID
	}
	if created.Namespace == "" {
		created.Namespace = namespace
	}
	return mcpserver.LocalToolResult{Payload: map[string]any{
		"ok":        true,
		"run_id":    created.RunID,
		"namespace": created.Namespace,
		"status":    created.Status,
	}}, nil
}

type localApplyResult struct {
	RunID     string `json:"run_id"`
	Namespace string `json:"namespace"`
	Status    string `json:"status"`
}

// uploadPlan streams the archive from disk to the single-use ticket. The body is never buffered, and
// no Authorization header is sent: the ticket alone is the authority.
func (l *localAuthoringTools) uploadPlan(ctx context.Context, uploadURL, planPath string) (localApplyResult, error) {
	var result localApplyResult
	//nolint:gosec // G304: planPath is either a prebuilt workspace-fenced archive or the private temporary archive from compileDirToSofaplanArchive
	f, err := os.Open(planPath)
	if err != nil {
		return result, fmt.Errorf("open plan archive %q: %w", planPath, err)
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return result, fmt.Errorf("inspect plan archive %q: %w", planPath, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, uploadURL, f)
	if err != nil {
		return result, fmt.Errorf("build upload request: %w", err)
	}
	req.ContentLength = info.Size()
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := l.httpClient.Do(req)
	if err != nil {
		return result, fmt.Errorf("upload plan archive to %s: %w", uploadURL, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 400 {
		return result, fmt.Errorf("upload plan archive rejected (%s): %s", resp.Status, strings.TrimSpace(string(body)))
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return result, fmt.Errorf("decode upload response: %w", err)
	}
	if result.Status == "" {
		result.Status = "accepted"
	}
	return result, nil
}

// resolveUploadURL makes the ticket URL absolute against the configured server address. A control
// plane started from `sofa server` publishes a bare `host:port` prefix, so an upload_url may arrive
// with no scheme, as a bare path, or fully absolute; all three must resolve.
func (l *localAuthoringTools) resolveUploadURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("remote MCP server returned an empty upload_url")
	}
	if strings.HasPrefix(trimmed, "http://") || strings.HasPrefix(trimmed, "https://") {
		return trimmed, nil
	}
	base, err := url.Parse(l.baseURL)
	if err != nil {
		return "", fmt.Errorf("parse server address %q: %w", l.baseURL, err)
	}
	if strings.HasPrefix(trimmed, "/") {
		return base.ResolveReference(&url.URL{Path: trimmed}).String(), nil
	}
	authority, _ := url.Parse("//" + trimmed)
	if authority == nil || authority.Host == "" {
		return base.ResolveReference(&url.URL{Path: trimmed}).String(), nil
	}
	resolved := *base
	resolved.Host = authority.Host
	resolved.Path = authority.Path
	resolved.RawPath = ""
	resolved.RawQuery = authority.RawQuery
	resolved.Fragment = ""
	return resolved.String(), nil
}

// prepare fences the configuration directory and builds its variable bindings.
func (l *localAuthoringTools) prepare(args localAuthoringArgs) (string, []varBinding, error) {
	dir, err := l.fenceDir(args.Dir)
	if err != nil {
		return "", nil, err
	}
	bindings, err := l.bindings(args, dir)
	if err != nil {
		return "", nil, err
	}
	return dir, bindings, nil
}

// bindings converts the JSON arguments into the same bindings `sofa plan -var/-var-file` uses.
// Variable files come first so an explicit literal always wins.
func (l *localAuthoringTools) bindings(args localAuthoringArgs, configDir string) ([]varBinding, error) {
	bindings := make([]varBinding, 0, len(args.VarFiles)+len(args.Vars))
	for _, raw := range args.VarFiles {
		fenced, err := l.fencePath(raw)
		if err != nil {
			return nil, err
		}
		info, err := os.Stat(fenced)
		if err != nil || info.IsDir() {
			return nil, mcpserver.NewInvalidParamsError("var_files entry %q does not exist or is a directory", raw)
		}
		bindings = append(bindings, varBinding{kind: varBindingFile, name: raw, val: fenced})
	}
	names := make([]string, 0, len(args.Vars))
	for name := range args.Vars {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		bindings = append(bindings, varBinding{
			kind: varBindingLiteral,
			name: name,
			val:  literalVariableValue(args.Vars[name]),
		})
	}
	return bindings, nil
}

// literalVariableValue renders a JSON variable value as the HCL expression golden expects. A string
// is passed through unquoted, exactly like `-var name=value` on the command line.
func literalVariableValue(value any) string {
	if s, ok := value.(string); ok {
		return s
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return fmt.Sprint(value)
	}
	return string(encoded)
}

// fenceDir normalizes and fences a directory argument, defaulting to the workspace root.
func (l *localAuthoringTools) fenceDir(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return l.root, nil
	}
	return l.fencePath(trimmed)
}

// fenceOutPath resolves the archive destination, defaulting to <dir>/plan.sofaplan.
func (l *localAuthoringTools) fenceOutPath(raw, dir string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return l.fencePath(filepath.Join(dir, defaultLocalPlanFile))
	}
	return l.fencePath(trimmed)
}

// fencePath is the workspace boundary. The nearest existing ancestor is resolved through
// filepath.EvalSymlinks before containment is checked, so both `..` traversal and a symlinked
// directory pointing outside the root are refused, including for a not-yet-created file.
func (l *localAuthoringTools) fencePath(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return l.root, nil
	}
	candidate := trimmed
	if !filepath.IsAbs(candidate) {
		candidate = filepath.Join(l.root, candidate)
	}
	resolved, err := realPath(candidate)
	if err != nil {
		return "", mcpserver.NewInvalidParamsError("path %q cannot be resolved within the workspace root %q: %v", raw, l.root, err)
	}
	rel, err := filepath.Rel(l.root, resolved)
	if err != nil {
		return "", mcpserver.NewInvalidParamsError("path %q is outside the workspace root %q", raw, l.root)
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", mcpserver.NewInvalidParamsError("path %q escapes the workspace root %q", raw, l.root)
	}
	return resolved, nil
}

// realPath resolves symlinks on the deepest existing ancestor and re-appends the missing remainder.
// A dangling symlink is rejected instead of being mistaken for a missing path, so a later write can
// never follow it outside the workspace.
func realPath(path string) (string, error) {
	clean := filepath.Clean(path)
	resolved, err := filepath.EvalSymlinks(clean)
	if err == nil {
		return resolved, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	parent := filepath.Dir(clean)
	if parent == clean {
		return clean, nil
	}
	resolvedParent, parentErr := realPath(parent)
	if parentErr != nil {
		return "", parentErr
	}
	target := filepath.Join(resolvedParent, filepath.Base(clean))
	info, lstatErr := os.Lstat(target)
	switch {
	case lstatErr == nil:
		if info.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("dangling symlink at %q", target)
		}
		return "", err
	case errors.Is(lstatErr, os.ErrNotExist):
		return target, nil
	default:
		return "", lstatErr
	}
}

// publishArchive copies the private temporary archive into the workspace through a fresh owner-only
// temporary file and atomically renames it into place. All filesystem operations are root-relative
// so an escaping parent symlink is rejected, and an existing final symlink (including a dangling
// link) is refused instead of being followed or silently replaced.
func (l *localAuthoringTools) publishArchive(src, dst string) error {
	rel, err := filepath.Rel(l.root, dst)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return mcpserver.NewInvalidParamsError("out_path %q escapes the workspace root %q", dst, l.root)
	}
	root, err := os.OpenRoot(l.root)
	if err != nil {
		return fmt.Errorf("open workspace root %q: %w", l.root, err)
	}
	defer func() { _ = root.Close() }()

	if info, lstatErr := root.Lstat(rel); lstatErr == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return mcpserver.NewInvalidParamsError("out_path %q is a symlink, which is not allowed inside the workspace root %q", dst, l.root)
		}
	} else if !errors.Is(lstatErr, os.ErrNotExist) {
		return fmt.Errorf("inspect plan destination %q: %w", dst, lstatErr)
	}

	dirRel := filepath.Dir(rel)
	if err := root.MkdirAll(dirRel, 0o750); err != nil {
		return fmt.Errorf("create %q: %w", filepath.Dir(dst), err)
	}
	//nolint:gosec // G304: src is the private temporary archive produced by writeCompiledArchive
	in, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("open %q: %w", src, err)
	}
	defer func() { _ = in.Close() }()

	tmpRel, out, err := createOwnerOnlyTemp(root, dirRel, filepath.Base(rel))
	if err != nil {
		return fmt.Errorf("create temporary archive beside %q: %w", dst, err)
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = root.Remove(tmpRel)
		}
	}()
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return fmt.Errorf("write %q: %w", dst, err)
	}
	if err := out.Close(); err != nil {
		return fmt.Errorf("close temporary archive beside %q: %w", dst, err)
	}
	if err := root.Rename(tmpRel, rel); err != nil {
		return fmt.Errorf("publish %q: %w", dst, err)
	}
	cleanup = false
	return nil
}

func createOwnerOnlyTemp(root *os.Root, dirRel, base string) (string, *os.File, error) {
	for range 100 {
		var suffix [8]byte
		if _, err := rand.Read(suffix[:]); err != nil {
			return "", nil, err
		}
		tmpRel := filepath.Join(dirRel, "."+base+".tmp-"+hex.EncodeToString(suffix[:]))
		file, err := root.OpenFile(tmpRel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err == nil {
			if chmodErr := file.Chmod(0o600); chmodErr != nil {
				_ = file.Close()
				_ = root.Remove(tmpRel)
				return "", nil, chmodErr
			}
			return tmpRel, file, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return "", nil, err
		}
	}
	return "", nil, fmt.Errorf("unable to allocate a unique temporary file name")
}

// localDiagnostic mirrors an hcl.Diagnostic so an IDE can render positions.
type localDiagnostic struct {
	Severity string `json:"severity"`
	Summary  string `json:"summary"`
	Detail   string `json:"detail,omitempty"`
	Filename string `json:"filename,omitempty"`
	Line     int    `json:"line,omitempty"`
	Column   int    `json:"column,omitempty"`
}

// diagnosticsFromError preserves the positional HCL diagnostics a compile returned.
func diagnosticsFromError(err error) []localDiagnostic {
	var diags hcl.Diagnostics
	if errors.As(err, &diags) && len(diags) > 0 {
		out := make([]localDiagnostic, 0, len(diags))
		for _, d := range diags {
			item := localDiagnostic{Severity: "error", Summary: d.Summary, Detail: d.Detail}
			if d.Severity == hcl.DiagWarning {
				item.Severity = "warning"
			}
			if d.Subject != nil {
				item.Filename = d.Subject.Filename
				item.Line = d.Subject.Start.Line
				item.Column = d.Subject.Start.Column
			}
			out = append(out, item)
		}
		return out
	}
	return []localDiagnostic{{Severity: "error", Summary: err.Error()}}
}
