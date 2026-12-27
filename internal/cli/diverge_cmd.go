package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/diverge"
	"github.com/spf13/cobra"
)

// DivergeHTTPTimeout is the HTTP client timeout for `sofa diverge`. Remote Git branch anchoring
// and self-contained cloning can exceed the 30s default when running through a proxy.
const DivergeHTTPTimeout = 5 * time.Minute

// newDivergeAPIClient is a test seam so the command's configured timeout can be asserted without
// waiting out the real five-minute budget.
var newDivergeAPIClient = newAPIClient

type divergeFlags struct {
	printHCL     bool
	inlineHCL    string
	overrideFile string
	fromHead     bool
	replace      bool
	namespace    string
	envs         []string
	secretEnvs   []string
}

func newDivergeCommand(opts Options) *cobra.Command {
	cf := clientFlags{Timeout: DivergeHTTPTimeout}
	var fl divergeFlags
	cmd := &cobra.Command{
		Use:   "diverge <run_id> <node_addr>",
		Short: "Edit one node's HCL and re-run it as a self-contained new Run",
		Long: `Diverges a Run from a single node.

Every node upstream of the target must have succeeded. The new Run reuses those
succeeded nodes verbatim (artifacts, logs and pinned branch anchors are copied so
the clone keeps working even after the source Run is deleted) and re-runs the
target plus its downstream from the effective HCL you supply.`,
		Args: usageArgs(cobra.ExactArgs(2)),
		RunE: func(command *cobra.Command, args []string) error {
			client, err := newDivergeAPIClient(cf, opts)
			if err != nil {
				return err
			}
			runID, nodeAddr := args[0], args[1]
			if fl.printHCL {
				return runDivergePrintHCL(command, client, runID, nodeAddr)
			}
			req, err := buildDivergeRequest(command, fl, opts)
			if err != nil {
				return err
			}
			resp, err := client.divergeRun(command.Context(), runID, nodeAddr, req)
			if err != nil {
				return renderDivergeError(err)
			}
			if resp == nil {
				return errors.New("server returned an empty diverge response")
			}
			_, _ = fmt.Fprintf(command.OutOrStdout(), "%s\tnamespace=%s\tstatus=%s\n", resp.RunID, resp.Namespace, resp.Status)
			return nil
		},
	}
	bindClientFlags(cmd, &cf)
	cmd.Flags().BoolVar(&fl.printHCL, "print-hcl", false, "print the node's effective HCL and exit without creating a Run")
	cmd.Flags().StringVar(&fl.inlineHCL, "hcl", "", "inline HCL override body (experimental: merged over the original node)")
	cmd.Flags().StringVarP(&fl.overrideFile, "override-file", "f", "", "path to a file holding the HCL override body")
	cmd.Flags().BoolVar(&fl.fromHead, "from-head", false, "branch the new Run from the node's work head instead of its base commit")
	cmd.Flags().BoolVar(&fl.replace, "replace", false, "replace the node body instead of merging into it")
	cmd.Flags().StringVarP(&fl.namespace, "namespace", "n", "", "namespace the new Run belongs to (default: the source Run namespace)")
	cmd.Flags().StringArrayVarP(&fl.envs, "env", "e", nil, "plain environment variable for the new Run as KEY=VALUE (repeatable)")
	cmd.Flags().StringArrayVar(&fl.secretEnvs, "secret-env", nil, "secret environment variable for the new Run, resolved from the process environment (repeatable)")
	return cmd
}

func runDivergePrintHCL(command *cobra.Command, client *apiClient, runID, nodeAddr string) error {
	resp, err := client.getNodeHCL(command.Context(), runID, nodeAddr)
	if err != nil {
		return renderDivergeError(err)
	}
	if resp == nil {
		return errors.New("server returned an empty node HCL response")
	}
	body := resp.HCL
	if !strings.HasSuffix(body, "\n") {
		body += "\n"
	}
	_, _ = io.WriteString(command.OutOrStdout(), body)
	return nil
}

func buildDivergeRequest(command *cobra.Command, fl divergeFlags, opts Options) (*run.DivergeRunRequest, error) {
	if fl.inlineHCL != "" && fl.overrideFile != "" {
		return nil, &usageError{err: errors.New("--hcl and --override-file are mutually exclusive")}
	}
	overrideBody := ""
	if path := strings.TrimSpace(fl.overrideFile); path != "" {
		//nolint:gosec // G304: path is the operator-selected --override-file input
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, &usageError{err: fmt.Errorf("read override file %q: %w", path, err)}
		}
		overrideBody = string(raw)
	}
	envs, err := parseKeyValuePairs(fl.envs, "-e/--env")
	if err != nil {
		return nil, err
	}
	secrets, err := resolveSecretEnvs(fl.secretEnvs, lookupEnvFunc(opts))
	if err != nil {
		return nil, err
	}
	if fl.inlineHCL == "" && strings.TrimSpace(overrideBody) == "" && len(envs) == 0 && len(secrets) == 0 {
		return nil, &usageError{err: errors.New("nothing to diverge: supply --hcl, -f/--override-file, -e/--env or --secret-env")}
	}
	baseMode := run.DivergeBaseModeBase
	if fl.fromHead {
		baseMode = run.DivergeBaseModeWorkHead
	}
	overrideMode := diverge.OverrideModeMerge
	if fl.replace {
		overrideMode = diverge.OverrideModeReplace
	}
	return &run.DivergeRunRequest{
		Namespace:    strings.TrimSpace(fl.namespace),
		BaseMode:     baseMode,
		OverrideMode: string(overrideMode),
		InlineHCL:    fl.inlineHCL,
		OverrideFile: overrideBody,
		Envs:         envs,
		Secrets:      secrets,
	}, nil
}

// resolveSecretEnvs reads each requested secret from the operator's environment so the value never
// appears on the command line. Each item is `KEY` (read the variable of the same name) or
// `KEY=ENV_VAR` (read ENV_VAR, send it as KEY). An unset variable is a hard failure rather than an
// empty secret.
func resolveSecretEnvs(items []string, lookup func(string) (string, bool)) (map[string]string, error) {
	if len(items) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(items))
	for _, raw := range items {
		key, source, hasSource := strings.Cut(raw, "=")
		key = strings.TrimSpace(key)
		if key == "" {
			return nil, &usageError{err: fmt.Errorf("--secret-env %q: secret key must not be empty (expected KEY or KEY=ENV_VAR)", raw)}
		}
		if hasSource {
			source = strings.TrimSpace(source)
			if source == "" {
				return nil, &usageError{err: fmt.Errorf("--secret-env %q: environment variable name after \"=\" must not be empty (expected KEY or KEY=ENV_VAR)", raw)}
			}
		} else {
			source = key
		}
		var (
			value string
			ok    bool
		)
		if lookup != nil {
			value, ok = lookup(source)
		}
		if !ok {
			return nil, fmt.Errorf("--secret-env %s: environment variable %s is not set", key, source)
		}
		out[key] = value
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// renderDivergeError turns a 422 override rejection into a readable positional report. The API error
// only carries the diagnostics payload, so the position must be rendered here.
func renderDivergeError(err error) error {
	var apiErr *APIError
	if !errors.As(err, &apiErr) || len(apiErr.Diagnostics) == 0 {
		return err
	}
	message := apiErr.Message
	if message == "" {
		message = "request rejected"
	}
	var b strings.Builder
	b.WriteString(message)
	for _, diagnostic := range apiErr.Diagnostics {
		b.WriteString("\n  ")
		if diagnostic.NodeAddr != "" {
			b.WriteString(diagnostic.NodeAddr)
			b.WriteString(": ")
		}
		if diagnostic.Line > 0 && diagnostic.Column > 0 {
			fmt.Fprintf(&b, "%d:%d ", diagnostic.Line, diagnostic.Column)
		}
		b.WriteString(diagnostic.Summary)
		if diagnostic.Detail != "" {
			b.WriteString(": ")
			b.WriteString(diagnostic.Detail)
		}
	}
	return &divergeDiagnosticsError{message: b.String()}
}

type divergeDiagnosticsError struct {
	message string
}

func (e *divergeDiagnosticsError) Error() string { return e.message }
