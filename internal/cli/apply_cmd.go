package cli

import (
	"context"
	"crypto/sha256"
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

	"github.com/coder/websocket"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/config"
	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/lonegunmanb/sofa/internal/planner"
	"github.com/lonegunmanb/sofa/internal/project"
	"github.com/lonegunmanb/sofa/internal/server"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/harness"
	"github.com/spf13/cobra"
)

type applyFlags struct {
	cf         clientFlags
	namespace  string
	envPairs   []string
	secretEnvs []string
	secretKVs  []string
	bindings   []varBinding
	detach     bool
}

func newApplyCommand(opts Options) *cobra.Command {
	flags := &applyFlags{}
	cmd := &cobra.Command{
		Use:   "apply [path]",
		Short: "Compile a local configuration or upload a .sofaplan archive and execute it on sofa server",
		Args:  usageArgs(cobra.MaximumNArgs(1)),
		RunE: func(command *cobra.Command, args []string) error {
			return runApply(command, args, opts, flags)
		},
	}

	bindClientFlags(cmd, &flags.cf)
	cmd.Flags().StringVar(&flags.namespace, "namespace", "default", "target configuration namespace")
	cmd.Flags().StringArrayVar(&flags.envPairs, "env", nil, "set run-scoped env variable (KEY=VALUE)")
	cmd.Flags().StringArrayVar(&flags.secretEnvs, "secret-env", nil, "import run-scoped secret from client environment variable (KEY)")
	cmd.Flags().StringArrayVar(&flags.secretKVs, "secret", nil, "set run-scoped secret directly (KEY=VALUE)")
	cmd.Flags().Var(&orderedVarFlag{kind: varBindingLiteral, bindings: &flags.bindings}, "var", "set a sofa input variable (name=value)")
	cmd.Flags().Var(&orderedVarFlag{kind: varBindingFile, bindings: &flags.bindings}, "var-file", "load sofa input variables from a file")
	cmd.Flags().BoolVarP(&flags.detach, "detach", "d", false, "submit run and exit immediately without streaming logs")
	return cmd
}

func runApply(command *cobra.Command, args []string, opts Options, flags *applyFlags) error {
	ctx := command.Context()
	client, err := newAPIClient(flags.cf, opts)
	if err != nil {
		return err
	}

	envs, secrets, err := resolveApplySecrets(opts, flags.envPairs, flags.secretKVs, flags.secretEnvs)
	if err != nil {
		return err
	}
	planBytes, err := loadApplyPlan(ctx, args, opts, flags.bindings, command.ErrOrStderr())
	if err != nil {
		return err
	}

	runID, effNS, status, err := client.postMultipartRun(ctx, flags.namespace, envs, secrets, planBytes)
	if err != nil {
		var apiErr *APIError
		if errors.As(err, &apiErr) && apiErr.StatusCode == 422 && len(apiErr.MissingKeys) > 0 {
			return formatMissingKeysError(apiErr.MissingKeys, flags.namespace)
		}
		return err
	}

	_, _ = fmt.Fprintf(command.OutOrStdout(), "Run created: %s (namespace=%s, status=%s)\n", runID, effNS, status)
	if flags.detach {
		return nil
	}
	return followRunInForeground(ctx, client, runID, command.OutOrStdout(), command.ErrOrStderr())
}

func resolveApplySecrets(opts Options, envPairs, secretKVs, secretEnvs []string) (map[string]string, map[string]string, error) {
	envs, err := parseKeyValuePairs(envPairs, "--env")
	if err != nil {
		return nil, nil, err
	}
	secrets, err := parseKeyValuePairs(secretKVs, "--secret")
	if err != nil {
		return nil, nil, err
	}
	if len(secretEnvs) == 0 {
		return envs, secrets, nil
	}
	if secrets == nil {
		secrets = make(map[string]string, len(secretEnvs))
	}
	lookup := lookupEnvFunc(opts)
	for _, key := range secretEnvs {
		trimmed := strings.TrimSpace(key)
		if trimmed == "" {
			return nil, nil, &usageError{err: errors.New("--secret-env key must not be empty")}
		}
		val, ok := lookup(trimmed)
		if !ok {
			return nil, nil, fmt.Errorf("environment variable %q for --secret-env is not set", trimmed)
		}
		secrets[trimmed] = val
	}
	return envs, secrets, nil
}

func loadApplyPlan(ctx context.Context, args []string, opts Options, bindings []varBinding, stderr io.Writer) ([]byte, error) {
	target := "."
	if len(args) == 1 {
		target = args[0]
	}
	resolvedTarget, err := resolvePathFromWorkingDir(target, opts.WorkingDir)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(resolvedTarget)
	if err != nil {
		return nil, fmt.Errorf("inspect apply target %q: %w", resolvedTarget, err)
	}
	if info.IsDir() {
		return compileDirToSofaplanBytes(ctx, resolvedTarget, bindings, opts, stderr)
	}
	if len(bindings) > 0 {
		return nil, &usageError{err: errors.New("-var and -var-file cannot be used when applying a prebuilt .sofaplan file")}
	}
	//nolint:gosec // G304: resolvedTarget is the operator-selected apply target path
	planBytes, err := os.ReadFile(resolvedTarget)
	if err != nil {
		return nil, fmt.Errorf("read plan file %q: %w", resolvedTarget, err)
	}
	return planBytes, nil
}

// compiledSofaplanArchive is a packaged `.sofaplan` produced from a configuration directory. Close
// removes the temporary directory that backs Path, so callers must keep the archive alive only as
// long as they still need to read or upload it.
type compiledSofaplanArchive struct {
	Path      string
	SHA256    string
	NodeCount int

	cleanup func()
}

// Close releases the temporary archive. It is safe to call more than once.
func (a *compiledSofaplanArchive) Close() {
	if a == nil || a.cleanup == nil {
		return
	}
	cleanup := a.cleanup
	a.cleanup = nil
	cleanup()
}

func compileDirToSofaplanBytes(
	ctx context.Context,
	configDir string,
	bindings []varBinding,
	opts Options,
	stderr io.Writer,
) ([]byte, error) {
	archive, err := compileDirToSofaplanArchive(ctx, configDir, bindings, opts, stderr)
	if err != nil {
		return nil, err
	}
	defer archive.Close()
	return os.ReadFile(archive.Path)
}

// compileDirToSofaplanArchive runs the exact `sofa apply` compile pipeline and keeps the packaged
// archive on disk, so the stdio local-authoring tools can hash it, expose it, or stream it to an
// upload ticket without ever holding the whole archive in memory.
func compileDirToSofaplanArchive(
	ctx context.Context,
	configDir string,
	bindings []varBinding,
	opts Options,
	stderr io.Writer,
) (*compiledSofaplanArchive, error) {
	tmpStateDir, err := os.MkdirTemp("", "sofa-apply-state-*")
	if err != nil {
		return nil, fmt.Errorf("create temporary state directory: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmpStateDir) }()

	// Preserve existing plugins.lock.json when present in <dir>/.sofa or <workingDir>/.sofa.
	seedExistingPluginLock(tmpStateDir, configDir, opts.WorkingDir)

	proj, lockFile, err := initCompileProject(ctx, configDir, tmpStateDir, opts)
	if err != nil {
		return nil, err
	}
	planned, err := planConfigDirectory(ctx, proj, configDir, bindings, opts, lockFile)
	if err != nil {
		return nil, err
	}
	return writeCompiledArchive(planned, proj, configDir, lockFile, stderr)
}

func initCompileProject(ctx context.Context, configDir, tmpStateDir string, opts Options) (project.Project, harness.PluginLockFile, error) {
	if err := project.Init(ctx, configDir, tmpStateDir, project.InitOptions{
		Fetch:               opts.Fetch,
		ReleaseFetcher:      opts.ReleaseFetcher,
		AttestationVerifier: opts.AttestationVerifier,
		LookupEnv:           opts.LookupEnv,
	}); err != nil {
		return project.Project{}, harness.PluginLockFile{}, fmt.Errorf("initialize configuration %q: %w", configDir, err)
	}

	proj, err := project.OpenProject(tmpStateDir)
	if err != nil {
		return project.Project{}, harness.PluginLockFile{}, err
	}

	lockFile, lockErr := harness.ReadLockFile(proj.StateDirectory)
	if lockErr != nil {
		if !errors.Is(lockErr, os.ErrNotExist) {
			return project.Project{}, harness.PluginLockFile{}, lockErr
		}
		lockFile = harness.PluginLockFile{FormatVersion: harness.LockFormatVersion}
	}
	return proj, lockFile, nil
}

func planConfigDirectory(
	ctx context.Context,
	proj project.Project,
	configDir string,
	bindings []varBinding,
	opts Options,
	lockFile harness.PluginLockFile,
) (*plan.Plan, error) {
	cliVars, err := buildCliFlagVariables(bindings, opts.WorkingDir, configDir)
	if err != nil {
		return nil, err
	}

	loaded, diags, err := config.LoadDirectoryContext(ctx, proj.ConfigDirectory)
	if err != nil {
		return nil, fmt.Errorf("load configuration %q: %w", configDir, err)
	}
	if diags.HasErrors() {
		return nil, diags
	}

	cfg := planner.NewSofaConfig(planner.ConfigArgs{
		Context:                  ctx,
		Directory:                proj.ConfigDirectory,
		ModulesDirectory:         proj.ModulesDirectory,
		BundlePath:               "config",
		CliFlagAssignedVariables: cliVars,
	})
	if err := cfg.Init(loaded.Blocks); err != nil {
		return nil, err
	}
	if err := cfg.RunPlan(); err != nil {
		return nil, err
	}
	planned, err := cfg.ExportPlan(planner.ExportOptions{
		PluginLock:        &lockFile,
		RequirePluginLock: true,
	})
	if err != nil {
		return nil, err
	}
	return planned, nil
}

func writeCompiledArchive(
	planned *plan.Plan,
	proj project.Project,
	configDir string,
	lockFile harness.PluginLockFile,
	stderr io.Writer,
) (*compiledSofaplanArchive, error) {
	tmpArchiveDir, err := os.MkdirTemp("", "sofa-apply-plan-*")
	if err != nil {
		return nil, fmt.Errorf("create temporary plan directory: %w", err)
	}
	cleanup := func() { _ = os.RemoveAll(tmpArchiveDir) }

	archivePath := filepath.Join(tmpArchiveDir, "apply.sofaplan")
	if err := plan.SaveArchive(archivePath, planned, plan.ArchiveSource{
		ConfigDir:     proj.ConfigDirectory,
		ModulesDir:    proj.ModulesDirectory,
		RootSourceDir: configDir,
		PluginLock:    &lockFile,
	}); err != nil {
		cleanup()
		return nil, fmt.Errorf("package .sofaplan archive: %w", err)
	}
	if plan.ContainsSensitiveValues(planned) && stderr != nil {
		_, _ = fmt.Fprintf(stderr, "warning: compiled plan contains sensitive values\n")
	}
	sum, err := hashFileSHA256(archivePath)
	if err != nil {
		cleanup()
		return nil, err
	}
	return &compiledSofaplanArchive{
		Path:      archivePath,
		SHA256:    sum,
		NodeCount: len(planned.Nodes()),
		cleanup:   cleanup,
	}, nil
}

// hashFileSHA256 renders the lowercase hex digest of a file without reading it all into memory.
func hashFileSHA256(path string) (string, error) {
	//nolint:gosec // G304: path is the internal temporary archive path created by the apply command
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("open %q for hashing: %w", path, err)
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", fmt.Errorf("hash %q: %w", path, err)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func seedExistingPluginLock(dstStateDir, configDir, workingDir string) {
	candidates := []string{filepath.Join(configDir, ".sofa", harness.LockFileName)}
	if strings.TrimSpace(workingDir) != "" {
		candidates = append(candidates, filepath.Join(workingDir, ".sofa", harness.LockFileName))
	}
	for _, cand := range candidates {
		//nolint:gosec // G304: candidate lock files are resolved under the project configuration/working directories
		if data, err := os.ReadFile(cand); err == nil && len(data) > 0 {
			//nolint:gosec // G703: dstStateDir is an internally managed project state directory
			_ = os.WriteFile(filepath.Join(dstStateDir, harness.LockFileName), data, 0o600)
			return
		}
	}
}

func formatMissingKeysError(missingKeys []string, namespace string) error {
	keysArg := strings.Join(missingKeys, " ")
	nsSuffix := ""
	if ns := strings.TrimSpace(namespace); ns != "" && ns != "default" {
		nsSuffix = fmt.Sprintf(" --namespace %s", ns)
	}
	return fmt.Errorf(
		"preflight check failed: missing required managed environment variables or secrets: %s\n"+
			"Set them before running sofa apply:\n"+
			"  sofa secret set --from-env %s%s\n"+
			"  (or for non-secret config: sofa env set%s KEY=VALUE)",
		strings.Join(missingKeys, ", "),
		keysArg, nsSuffix,
		nsSuffix,
	)
}

type wsReadResult struct {
	ev  server.WSEvent
	err error
}

type foregroundRunState struct {
	client            *apiClient
	runID             string
	stdout            io.Writer
	stderr            io.Writer
	printedNodeStatus map[string]run.NodeStatus
	printedDecisions  map[string]struct{}
	lastRunStatus     run.RunStatus
}

func followRunInForeground(ctx context.Context, client *apiClient, runID string, stdout, stderr io.Writer) error {
	wsCtx, wsCancel := context.WithCancel(ctx)
	defer wsCancel()

	wsCh := make(chan wsReadResult, 32)
	conn, wsErr := client.dialWS(wsCtx, "/api/v1/ws?run_id="+url.QueryEscape(runID))
	if wsErr == nil {
		defer func() { _ = conn.Close(websocket.StatusNormalClosure, "") }()
		go func() {
			defer close(wsCh)
			for {
				_, data, err := conn.Read(wsCtx)
				if err != nil {
					wsCh <- wsReadResult{err: err}
					return
				}
				var ev server.WSEvent
				if json.Unmarshal(data, &ev) == nil {
					wsCh <- wsReadResult{ev: ev}
				}
			}
		}()
	} else {
		close(wsCh)
	}

	state := &foregroundRunState{
		client:            client,
		runID:             runID,
		stdout:            stdout,
		stderr:            stderr,
		printedNodeStatus: make(map[string]run.NodeStatus),
		printedDecisions:  make(map[string]struct{}),
	}

	if finished, err := state.checkState(ctx); finished {
		return err
	}

	ticker := time.NewTicker(400 * time.Millisecond)
	defer ticker.Stop()
	return state.monitor(ctx, wsCh, ticker)
}

func (s *foregroundRunState) monitor(ctx context.Context, wsCh <-chan wsReadResult, ticker *time.Ticker) error {
	for {
		select {
		case <-ctx.Done():
			return s.pauseOnInterrupt()

		case res, ok := <-wsCh:
			if !ok {
				wsCh = nil
				continue
			}
			if res.err != nil {
				wsCh = nil
				continue
			}
			printWSEvent(s.stdout, res.ev)
			if res.ev.Topic == run.DefaultRunEventsTopic || strings.HasPrefix(res.ev.Type, "run_status:") {
				if finished, err := s.checkState(ctx); finished {
					return err
				}
			}

		case <-ticker.C:
			if finished, err := s.checkState(ctx); finished {
				return err
			}
		}
	}
}

func (s *foregroundRunState) pauseOnInterrupt() error {
	pauseCtx, pauseCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer pauseCancel()
	var pauseResp run.PauseRunResp
	pErr := s.client.doJSON(
		pauseCtx,
		http.MethodPost,
		"/api/v1/runs/"+url.PathEscape(s.runID)+"/pause",
		map[string]any{},
		&pauseResp,
	)
	if pErr != nil {
		if s.stderr != nil {
			_, _ = fmt.Fprintf(s.stderr, "warning: failed to pause run %s on interrupt: %v\n", s.runID, pErr)
		}
	} else {
		_, _ = fmt.Fprintf(
			s.stdout,
			"\nInterrupted: pause requested for run %s (status=%s); it settles once active sessions hand in their work\n",
			s.runID, pauseResp.Status,
		)
	}
	return fmt.Errorf("interrupted run %s: %w", s.runID, context.Canceled)
}

func (s *foregroundRunState) checkState(ctx context.Context) (done bool, err error) {
	var detail server.RunDetailResponse
	if err := s.client.doJSON(ctx, http.MethodGet, "/api/v1/runs/"+url.PathEscape(s.runID), nil, &detail); err != nil {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		return false, nil
	}

	s.printNodeTransitions(detail.Nodes)
	s.printRunTransition(&detail)
	if detail.Status == run.RunStatusWaitingHuman {
		s.printPendingDecisions(ctx)
	}
	return s.completion(&detail)
}

func (s *foregroundRunState) printNodeTransitions(nodes []run.NodeRunSummary) {
	for _, n := range nodes {
		prev, seen := s.printedNodeStatus[n.CanonicalAddress]
		if seen && prev == n.Status {
			continue
		}
		s.printedNodeStatus[n.CanonicalAddress] = n.Status
		_, _ = fmt.Fprintf(s.stdout, "[node] %s -> %s (epoch %d)\n", n.CanonicalAddress, n.Status, n.CurrentEpoch)
	}
}

func (s *foregroundRunState) printRunTransition(detail *server.RunDetailResponse) {
	if detail.Status == s.lastRunStatus {
		return
	}
	s.lastRunStatus = detail.Status
	_, _ = fmt.Fprintf(s.stdout, "[run] %s -> %s\n", detail.RunID, detail.Status)
}

func (s *foregroundRunState) printPendingDecisions(ctx context.Context) {
	var decResp struct {
		Decisions []run.DecisionCard `json:"decisions"`
	}
	if err := s.client.doJSON(
		ctx,
		http.MethodGet,
		"/api/v1/decisions?status=PENDING&run_id="+url.QueryEscape(s.runID),
		nil,
		&decResp,
	); err != nil {
		return
	}
	for _, card := range decResp.Decisions {
		if _, seen := s.printedDecisions[card.CardID]; seen {
			continue
		}
		s.printedDecisions[card.CardID] = struct{}{}
		printDecisionHint(s.stdout, card)
	}
}

func (s *foregroundRunState) completion(detail *server.RunDetailResponse) (bool, error) {
	switch detail.Status {
	case run.RunStatusSucceeded:
		printRunOutputsSummary(s.stdout, detail.Outputs)
		return true, nil
	case run.RunStatusFailed:
		msg := detail.ErrorMessage
		if msg == "" {
			msg = "run failed"
		}
		return true, fmt.Errorf("run %s failed: %s", s.runID, msg)
	case run.RunStatusDeleted:
		return true, fmt.Errorf("run %s was deleted", s.runID)
	default:
		return false, nil
	}
}

func printWSEvent(w io.Writer, ev server.WSEvent) {
	if ev.Topic == runner.EventsTopic {
		var le runner.LogEvent
		if json.Unmarshal(ev.Payload, &le) == nil {
			switch {
			case le.Text != "":
				_, _ = fmt.Fprintf(w, "[%s] %s\n", le.NodeAddr, strings.TrimRight(le.Text, "\r\n"))
			case le.Error != "":
				_, _ = fmt.Fprintf(w, "[%s] error: %s\n", le.NodeAddr, le.Error)
			case le.ToolName != "":
				_, _ = fmt.Fprintf(w, "[%s] tool %s (%s)\n", le.NodeAddr, le.ToolName, le.Kind)
			}
		}
	}
}

func printDecisionHint(w io.Writer, card run.DecisionCard) {
	_, _ = fmt.Fprintf(w, "[decision] pending %s on %s (kind=%s)\n", card.CardID, card.NodeAddr, card.Kind)
	switch card.Kind {
	case run.DecisionKindTrapHuman:
		if card.Question != "" {
			_, _ = fmt.Fprintf(w, "  question: %s\n", card.Question)
		}
		if card.Context != "" {
			_, _ = fmt.Fprintf(w, "  context: %s\n", card.Context)
		}
		if card.TrapType != "" || card.TrapName != "" {
			_, _ = fmt.Fprintf(w, "  trap: %s.%s\n", nonEmptyOr(card.TrapType, "human"), card.TrapName)
		}
		if card.CommitSHA != "" {
			_, _ = fmt.Fprintf(w, "  bound commit: %s\n", card.CommitSHA)
		}
		if len(card.ArtifactIDs) > 0 {
			_, _ = fmt.Fprintf(w, "  bound artifacts (%d): %s\n", len(card.ArtifactIDs), strings.Join(card.ArtifactIDs, ", "))
		}
		for _, opt := range card.TrapOptions {
			label := opt.Label
			if opt.RequireFeedback {
				label += " [feedback required]"
			}
			_, _ = fmt.Fprintf(w, "  - %s: %s\n", opt.ID, label)
		}
		_, _ = fmt.Fprintf(w, "  respond: sofa decisions respond %s --choice <option-id> [--comment \"...\"]\n", card.CardID)
	case run.DecisionKindTrapPRClosed:
		if card.Context != "" {
			_, _ = fmt.Fprintf(w, "  context: %s\n", card.Context)
		}
		_, _ = fmt.Fprintf(w, "  - continue_rework: rework the node and open a new PR\n")
		_, _ = fmt.Fprintf(w, "  - abort_run: abort the run\n")
		_, _ = fmt.Fprintf(w, "  respond: sofa decisions respond %s --choice <continue_rework|abort_run> [--comment \"...\"]\n", card.CardID)
	default:
		if card.Question != "" {
			_, _ = fmt.Fprintf(w, "  question: %s\n", card.Question)
		}
		_, _ = fmt.Fprintf(w, "  respond: sofa decisions respond %s --choice <value> (or --comment \"...\")\n", card.CardID)
	}
}

func nonEmptyOr(value, fallback string) string {
	if strings.TrimSpace(value) == "" {
		return fallback
	}
	return value
}

func printRunOutputsSummary(w io.Writer, outputs map[string]server.RunOutputView) {
	if len(outputs) == 0 {
		return
	}
	names := make([]string, 0, len(outputs))
	for k := range outputs {
		names = append(names, k)
	}
	sort.Strings(names)
	_, _ = fmt.Fprintln(w, "Outputs:")
	for _, name := range names {
		out := outputs[name]
		val := out.Value
		if out.Unknown {
			val = "<unknown>"
		}
		encoded, err := json.Marshal(val)
		if err != nil {
			_, _ = fmt.Fprintf(w, "  %s = %v\n", name, val)
			continue
		}
		_, _ = fmt.Fprintf(w, "  %s = %s\n", name, string(encoded))
	}
}
