package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/server"
	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/spf13/cobra"
)

func newRunsCommand(opts Options) *cobra.Command {
	var (
		cf        clientFlags
		namespace string
		status    string
	)
	runsCmd := &cobra.Command{
		Use:   "runs",
		Short: "List or inspect workflow runs",
		Args:  usageArgs(cobra.NoArgs),
		RunE: func(command *cobra.Command, _ []string) error {
			return listRuns(command, opts, cf, namespace, status)
		},
	}
	bindClientFlags(runsCmd, &cf)
	runsCmd.Flags().StringVar(&namespace, "namespace", "", "filter by namespace")
	runsCmd.Flags().StringVar(&status, "status", "", "filter by run status")
	runsCmd.AddCommand(
		newRunsListCommand(opts),
		newRunsGetCommand(opts),
		newRunsWaitCommand(opts),
		newRunsAskCommand(opts),
		newRunsNodesCommand(opts),
	)
	return runsCmd
}

func newRunsNodesCommand(opts Options) *cobra.Command {
	nodesCmd := &cobra.Command{
		Use:   "nodes",
		Short: "Control individual workflow nodes",
		Args:  usageArgs(cobra.NoArgs),
	}
	nodesCmd.AddCommand(newNodesGrantWritablePathsCommand(opts))
	return nodesCmd
}

func newRunsListCommand(opts Options) *cobra.Command {
	var listCF clientFlags
	var listNS, listStatus string
	listCmd := &cobra.Command{
		Use:   "list",
		Short: "List workflow runs",
		Args:  usageArgs(cobra.NoArgs),
		RunE: func(command *cobra.Command, _ []string) error {
			return listRuns(command, opts, listCF, listNS, listStatus)
		},
	}
	bindClientFlags(listCmd, &listCF)
	listCmd.Flags().StringVar(&listNS, "namespace", "", "filter by namespace")
	listCmd.Flags().StringVar(&listStatus, "status", "", "filter by run status")
	return listCmd
}

func newRunsGetCommand(opts Options) *cobra.Command {
	var getCF clientFlags
	var reveal bool
	getCmd := &cobra.Command{
		Use:   "get <run_id>",
		Short: "Inspect a run's status, nodes, and outputs",
		Args:  usageArgs(cobra.ExactArgs(1)),
		RunE: func(command *cobra.Command, args []string) error {
			return runRunsGet(command, opts, getCF, reveal, args[0])
		},
	}
	bindClientFlags(getCmd, &getCF)
	getCmd.Flags().BoolVar(&reveal, "reveal-sensitive", false, "reveal sensitive output values")
	return getCmd
}

func runRunsGet(command *cobra.Command, opts Options, cf clientFlags, reveal bool, runID string) error {
	client, err := newAPIClient(cf, opts)
	if err != nil {
		return err
	}
	path := "/api/v1/runs/" + url.PathEscape(runID)
	if reveal {
		path += "?reveal_sensitive=true"
	}
	var detail server.RunDetailResponse
	if err := client.doJSON(command.Context(), http.MethodGet, path, nil, &detail); err != nil {
		return err
	}
	w := command.OutOrStdout()
	_, _ = fmt.Fprintf(w, "Run: %s\nNamespace: %s\nStatus: %s\n", detail.RunID, detail.Namespace, detail.Status)
	if detail.ErrorMessage != "" {
		_, _ = fmt.Fprintf(w, "Error: %s\n", detail.ErrorMessage)
	}
	for _, n := range detail.Nodes {
		_, _ = fmt.Fprintf(w, "  node %s\tstatus=%s\tepoch=%d\tbranch=%s\tsha=%s\n",
			n.CanonicalAddress, n.Status, n.CurrentEpoch, n.WorkBranch, n.CommitSHA)
	}
	printRunOutputsSummary(w, detail.Outputs)
	return nil
}

func newRunsWaitCommand(opts Options) *cobra.Command {
	var waitCF clientFlags
	var waitOutput string
	var waitReveal bool
	var waitTimeout time.Duration
	var waitIgnoreWaitingHuman bool
	waitCmd := &cobra.Command{
		Use:   "wait [run_id]",
		Short: "Block until a run reaches a terminal state and print its result",
		Long: "Block until one run settles, using a cursor-anchored SEP-3415 stream and " +
			"`Cache-Control: no-cache` snapshots. Reads run_id from stdin when omitted or `-`. " +
			"A run that parks on a human decision prints its snapshot and exits with code 3 " +
			"unless --ignore-waiting-human is set.",
		Args: usageArgs(cobra.MaximumNArgs(1)),
		RunE: func(command *cobra.Command, _ []string) error {
			return runRunsWait(command, opts, waitCF, waitOutput, waitReveal, waitTimeout, waitIgnoreWaitingHuman)
		},
	}
	bindClientFlags(waitCmd, &waitCF)
	waitCmd.Flags().StringVar(&waitOutput, "output", "json", "output format: json or outputs")
	waitCmd.Flags().BoolVar(&waitReveal, "reveal-sensitive", false, "reveal sensitive output values in the snapshot")
	waitCmd.Flags().DurationVar(&waitTimeout, "timeout", 0, "maximum time to wait for a terminal state (0 = no limit)")
	waitCmd.Flags().BoolVar(&waitIgnoreWaitingHuman, "ignore-waiting-human", false,
		"keep waiting past WAITING_HUMAN until a terminal state")
	return waitCmd
}

func listRuns(command *cobra.Command, opts Options, cf clientFlags, namespace, status string) error {
	client, err := newAPIClient(cf, opts)
	if err != nil {
		return err
	}
	q := url.Values{}
	if strings.TrimSpace(namespace) != "" {
		q.Set("namespace", strings.TrimSpace(namespace))
	}
	if strings.TrimSpace(status) != "" {
		q.Set("status", strings.TrimSpace(status))
	}
	path := "/api/v1/runs"
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	var resp run.ListRunsResp
	if err := client.doJSON(command.Context(), http.MethodGet, path, nil, &resp); err != nil {
		return err
	}
	for _, r := range resp.Runs {
		_, _ = fmt.Fprintf(command.OutOrStdout(), "%s\tnamespace=%s\tstatus=%s\tupdated_at=%s\n",
			r.RunID, r.Namespace, r.Status, r.UpdatedAt.Format("2006-01-02T15:04:05Z"))
	}
	return nil
}

func newLogsCommand(opts Options) *cobra.Command {
	var (
		cf    clientFlags
		epoch uint64
	)
	cmd := &cobra.Command{
		Use:   "logs <run_id> <node_id>",
		Short: "Fetch archived JSONL logs for a node",
		Args:  usageArgs(cobra.ExactArgs(2)),
		RunE: func(command *cobra.Command, args []string) error {
			client, err := newAPIClient(cf, opts)
			if err != nil {
				return err
			}
			path := fmt.Sprintf("/api/v1/runs/%s/nodes/%s/logs", url.PathEscape(args[0]), url.PathEscape(args[1]))
			if epoch > 0 {
				path += fmt.Sprintf("?epoch=%d", epoch)
			}
			raw, err := client.getBytes(command.Context(), path)
			if err != nil {
				return err
			}
			_, err = command.OutOrStdout().Write(raw)
			return err
		},
	}
	bindClientFlags(cmd, &cf)
	cmd.Flags().Uint64Var(&epoch, "epoch", 0, "specific execution epoch (defaults to latest)")
	return cmd
}

func newPauseCommand(opts Options) *cobra.Command {
	var (
		cf        clientFlags
		grace     time.Duration
		immediate bool
		all       bool
		status    bool
		reason    string
	)
	cmd := &cobra.Command{
		Use:   "pause [run_id]",
		Short: "Pause an active run, or globally pause the whole system with --all",
		Args:  usageArgs(cobra.MaximumNArgs(1)),
		RunE: func(command *cobra.Command, args []string) error {
			graceSet := command.Flags().Changed("grace")
			if immediate && graceSet {
				return &usageError{err: fmt.Errorf("--immediate and --grace are mutually exclusive")}
			}
			if graceSet && (grace <= 0 || int64(grace.Seconds()) <= 0) {
				return &usageError{err: fmt.Errorf("invalid --grace %s (must be > 0)", grace)}
			}
			client, err := newAPIClient(cf, opts)
			if err != nil {
				return err
			}
			if status {
				if all || len(args) != 0 || graceSet || immediate {
					return &usageError{err: fmt.Errorf("--status cannot be combined with a run id, --all, --grace or --immediate")}
				}
				return runSystemPauseStatus(command, client)
			}
			if all {
				if len(args) != 0 {
					return &usageError{err: fmt.Errorf("--all does not accept a run id")}
				}
				return runSystemPause(command, client, reason, grace, graceSet, immediate)
			}
			if len(args) != 1 {
				return &usageError{err: fmt.Errorf("requires exactly 1 arg(s), only received %d", len(args))}
			}
			body := map[string]any{}
			if reason != "" {
				body["reason"] = reason
			}
			if graceSet {
				body["grace_seconds"] = int(grace.Seconds())
			} else if immediate {
				body["immediate"] = true
			}
			var resp run.PauseRunResp
			if err := client.doJSON(
				command.Context(),
				http.MethodPost,
				fmt.Sprintf("/api/v1/runs/%s/pause", url.PathEscape(args[0])),
				body,
				&resp,
			); err != nil {
				return err
			}
			_, _ = fmt.Fprintf(command.OutOrStdout(), "Run %s status=%s (paused=%v)\n", resp.RunID, resp.Status, resp.Paused)
			return nil
		},
	}
	bindClientFlags(cmd, &cf)
	cmd.Flags().DurationVar(&grace, "grace", 0, "force-terminate sessions that have not handed in after this duration (must be > 0); omit for no timeout")
	cmd.Flags().BoolVar(&immediate, "immediate", false, "do not wait for sessions to hand in; force-terminate right away")
	cmd.Flags().BoolVar(&all, "all", false, "globally pause the system; new runs are refused and non-manually-paused runs are parked")
	cmd.Flags().BoolVar(&status, "status", false, "show the durable global pause status and run counts")
	cmd.Flags().StringVar(&reason, "reason", "", "optional human-readable reason for the pause")
	return cmd
}

func runSystemPause(command *cobra.Command, client *apiClient, reason string, grace time.Duration, graceSet, immediate bool) error {
	body := map[string]any{}
	if strings.TrimSpace(reason) != "" {
		body["reason"] = strings.TrimSpace(reason)
	}
	if graceSet {
		body["grace_seconds"] = int(grace.Seconds())
	} else if immediate {
		body["immediate"] = true
	}
	var resp run.SystemPauseResp
	if err := client.doJSON(command.Context(), http.MethodPost, "/api/v1/system/pause", body, &resp); err != nil {
		return err
	}
	printSystemPauseSummary(command.OutOrStdout(), &resp)
	return nil
}

func runSystemPauseStatus(command *cobra.Command, client *apiClient) error {
	var resp run.SystemPauseResp
	if err := client.doJSON(command.Context(), http.MethodGet, "/api/v1/system/pause", nil, &resp); err != nil {
		return err
	}
	printSystemPauseSummary(command.OutOrStdout(), &resp)
	return nil
}

func runSystemResume(command *cobra.Command, client *apiClient) error {
	var resp run.SystemPauseResp
	if err := client.doJSON(command.Context(), http.MethodPost, "/api/v1/system/resume", nil, &resp); err != nil {
		return err
	}
	printSystemPauseSummary(command.OutOrStdout(), &resp)
	return nil
}

func printSystemPauseSummary(w io.Writer, resp *run.SystemPauseResp) {
	_, _ = fmt.Fprintf(w, "System paused=%v global_paused_count=%d manual_paused_count=%d\n",
		resp.Paused, resp.GlobalPausedCount, resp.ManualPausedCount)
	if strings.TrimSpace(resp.Reason) != "" {
		_, _ = fmt.Fprintf(w, "Reason: %s\n", resp.Reason)
	}
	if len(resp.AffectedRunIDs) > 0 {
		_, _ = fmt.Fprintf(w, "Affected runs: %s\n", strings.Join(resp.AffectedRunIDs, ", "))
	}
	if len(resp.PendingRunIDs) > 0 || resp.PendingCount > 0 {
		if len(resp.PendingRunIDs) > 0 {
			_, _ = fmt.Fprintf(w, "Pending runs (%d): %s\n",
				resp.PendingCount, strings.Join(resp.PendingRunIDs, ", "))
		} else {
			_, _ = fmt.Fprintf(w, "Pending runs: %d\n", resp.PendingCount)
		}
	}
	if len(resp.QueuedRunIDs) > 0 {
		_, _ = fmt.Fprintf(w, "Queued runs: %s\n", strings.Join(resp.QueuedRunIDs, ", "))
	}
	if len(resp.ResumedRunIDs) > 0 {
		_, _ = fmt.Fprintf(w, "Resumed runs: %s\n", strings.Join(resp.ResumedRunIDs, ", "))
	}
	if len(resp.FailedRuns) > 0 {
		ids := make([]string, 0, len(resp.FailedRuns))
		for runID := range resp.FailedRuns {
			ids = append(ids, runID)
		}
		sort.Strings(ids)
		for _, runID := range ids {
			_, _ = fmt.Fprintf(w, "Failed run %s: %s\n", runID, resp.FailedRuns[runID])
		}
	}
}

func newEstopCommand(opts Options) *cobra.Command {
	var (
		cf     clientFlags
		reason string
	)
	cmd := &cobra.Command{
		Use:   "estop",
		Short: "Emergency stop: immediately hard-kill all worker workloads without checkpointing",
		Args:  usageArgs(cobra.NoArgs),
		RunE: func(command *cobra.Command, _ []string) error {
			client, err := newAPIClient(cf, opts)
			if err != nil {
				return err
			}
			return runSystemEmergencyStop(command, client, reason)
		},
	}
	bindClientFlags(cmd, &cf)
	cmd.Flags().StringVar(&reason, "reason", "", "optional human-readable reason for the emergency stop")
	return cmd
}

func runSystemEmergencyStop(command *cobra.Command, client *apiClient, reason string) error {
	body := map[string]any{}
	if strings.TrimSpace(reason) != "" {
		body["reason"] = strings.TrimSpace(reason)
	}
	var resp run.SystemPauseResp
	if err := client.doJSON(command.Context(), http.MethodPost, "/api/v1/system/emergency-stop", body, &resp); err != nil {
		return err
	}
	printEmergencyStopSummary(command.OutOrStdout(), &resp)
	return nil
}

func printEmergencyStopSummary(w io.Writer, resp *run.SystemPauseResp) {
	_, _ = fmt.Fprintf(w, "System E-Stop estop=%v paused=%v killed_leases=%d\n",
		resp.EStop, resp.Paused, resp.KilledLeases)
	if strings.TrimSpace(resp.Reason) != "" {
		_, _ = fmt.Fprintf(w, "Reason: %s\n", resp.Reason)
	}
	if len(resp.AffectedRunIDs) > 0 {
		_, _ = fmt.Fprintf(w, "Affected runs: %s\n", strings.Join(resp.AffectedRunIDs, ", "))
	}
	if len(resp.WorkerAcks) > 0 {
		_, _ = fmt.Fprintln(w, "Worker acks:")
		for _, ack := range resp.WorkerAcks {
			_, _ = fmt.Fprintf(w, "  %s: killed_leases=%d\n", ack.WorkerAppID, ack.KilledLeases)
		}
	}
	if strings.TrimSpace(resp.RegistryLatchError) != "" {
		_, _ = fmt.Fprintf(w, "Registry reconnect latch pending: %s\n", resp.RegistryLatchError)
	}
	if resp.WorkerEstopStatus == run.WorkerEstopStatusDiscoveryFailed {
		detail := strings.TrimSpace(resp.WorkerDiscoveryError)
		if detail == "" {
			detail = "worker discovery unavailable"
		}
		_, _ = fmt.Fprintf(w, "Worker slots UNCONFIRMED (discovery failed): %s\n", detail)
		return
	}
	if len(resp.UnreachableWorkers) > 0 {
		_, _ = fmt.Fprintf(w, "Unreachable workers (%d): %s\n",
			len(resp.UnreachableWorkers), strings.Join(resp.UnreachableWorkers, ", "))
		_, _ = fmt.Fprintln(w, "Slot-zero not confirmed for unreachable workers; they will self-clean on reconnect")
		return
	}
	if resp.WorkerEstopStatus == run.WorkerEstopStatusConfirmed {
		_, _ = fmt.Fprintln(w, "All worker slots confirmed zero")
		return
	}
	_, _ = fmt.Fprintln(w, "Worker slot state unconfirmed (worker outcomes pending)")
}

func newResumeCommand(opts Options) *cobra.Command {
	var (
		cf  clientFlags
		all bool
	)
	cmd := &cobra.Command{
		Use:   "resume [run_id]",
		Short: "Resume a paused or failed run, or globally resume globally paused runs with --all",
		Args:  usageArgs(cobra.MaximumNArgs(1)),
		RunE: func(command *cobra.Command, args []string) error {
			if all && len(args) != 0 {
				return &usageError{err: fmt.Errorf("--all does not accept a run id")}
			}
			if !all && len(args) != 1 {
				return &usageError{err: fmt.Errorf("requires exactly 1 arg(s), only received %d", len(args))}
			}
			client, err := newAPIClient(cf, opts)
			if err != nil {
				return err
			}
			if all {
				return runSystemResume(command, client)
			}
			var resp run.ResumeRunResp
			if err := client.doJSON(command.Context(), http.MethodPost, "/api/v1/runs/"+url.PathEscape(args[0])+"/resume", nil, &resp); err != nil {
				return err
			}
			_, _ = fmt.Fprintf(command.OutOrStdout(), "Run %s status=%s (resumed=%v)\n", resp.RunID, resp.Status, resp.Resumed)
			if resp.Queued {
				_, _ = fmt.Fprintf(command.OutOrStdout(), "Resume queued: run %s is still pausing and will resume automatically once paused\n", resp.RunID)
			}
			return nil
		},
	}
	bindClientFlags(cmd, &cf)
	cmd.Flags().BoolVar(&all, "all", false, "globally resume only runs with pause_source=global; manually paused runs stay paused")
	return cmd
}

func newRerunCommand(opts Options) *cobra.Command {
	var (
		cf        clientFlags
		reason    string
		clearChat bool
	)
	cmd := &cobra.Command{
		Use:   "rerun <run_id> <node_id>",
		Short: "Reset and rerun a node and its transitive downstream nodes",
		Args:  usageArgs(cobra.ExactArgs(2)),
		RunE: func(command *cobra.Command, args []string) error {
			client, err := newAPIClient(cf, opts)
			if err != nil {
				return err
			}
			var body any
			if strings.TrimSpace(reason) != "" || clearChat {
				body = map[string]any{
					"reason":             reason,
					"clear_conversation": clearChat,
				}
			}
			var resp run.RerunNodeResp
			if err := client.doJSON(
				command.Context(),
				http.MethodPost,
				fmt.Sprintf("/api/v1/runs/%s/nodes/%s/rerun", url.PathEscape(args[0]), url.PathEscape(args[1])),
				body,
				&resp,
			); err != nil {
				return err
			}
			_, _ = fmt.Fprintf(command.OutOrStdout(), "Rerun accepted for %s (run_status=%s)\n", args[1], resp.RunStatus)
			return nil
		},
	}
	bindClientFlags(cmd, &cf)
	cmd.Flags().StringVar(&reason, "reason", "", "optional rerun reason")
	cmd.Flags().BoolVar(&clearChat, "clear-chat", false, "archive the node's board conversation before rerunning")
	return cmd
}

func newNodesCommand(opts Options) *cobra.Command {
	nodesCmd := &cobra.Command{
		Use:   "nodes",
		Short: "Inspect and control individual workflow nodes",
		Args:  usageArgs(cobra.NoArgs),
	}
	nodesCmd.AddCommand(newNodesResumeCommand(opts))
	nodesCmd.AddCommand(newNodesForceSucceedCommand(opts))
	nodesCmd.AddCommand(newNodesGrantWritablePathsCommand(opts))
	return nodesCmd
}

func newNodesGrantWritablePathsCommand(opts Options) *cobra.Command {
	var (
		cf     clientFlags
		paths  []string
		reason string
	)
	cmd := &cobra.Command{
		Use:   "grant-writable-paths <run_id> <node_addr>",
		Short: "Temporarily widen a node's mounted writable_paths scope (Issue #167)",
		Args:  usageArgs(cobra.ExactArgs(2)),
		RunE: func(command *cobra.Command, args []string) error {
			if len(paths) == 0 {
				return &usageError{err: errors.New("--path is required")}
			}
			for _, p := range paths {
				if strings.TrimSpace(p) == "" {
					return &usageError{err: errors.New("--path must not be blank")}
				}
			}
			client, err := newAPIClient(cf, opts)
			if err != nil {
				return err
			}
			body := map[string]any{"paths": paths}
			if trimmed := strings.TrimSpace(reason); trimmed != "" {
				body["reason"] = trimmed
			}
			var resp struct {
				InitialWritablePaths   []string `json:"initial_writable_paths"`
				GrantedWritablePaths   []string `json:"granted_writable_paths"`
				EffectiveWritablePaths []string `json:"effective_writable_paths"`
			}
			if err := client.doJSON(
				command.Context(),
				http.MethodPost,
				fmt.Sprintf("/api/v1/runs/%s/nodes/%s/writable-paths", url.PathEscape(args[0]), url.PathEscape(args[1])),
				body,
				&resp,
			); err != nil {
				return err
			}
			_, _ = fmt.Fprintf(
				command.OutOrStdout(),
				"Writable paths granted for %s (effective=%s)\n",
				args[1], strings.Join(resp.EffectiveWritablePaths, ","),
			)
			return nil
		},
	}
	bindClientFlags(cmd, &cf)
	cmd.Flags().StringArrayVar(&paths, "path", nil, "writable path glob to grant (repeatable, relative to the workspace)")
	cmd.Flags().StringVar(&reason, "reason", "", "optional audit reason for the grant")
	return cmd
}

func newNodesForceSucceedCommand(opts Options) *cobra.Command {
	var (
		cf                        clientFlags
		reason                    string
		allowUnverifiedGatekeeper bool
	)
	cmd := &cobra.Command{
		Use:   "force-succeed <run_id> <node_addr>",
		Short: "Force-accept a FAILED worker node's latest checkpoint as SUCCEEDED and hand off downstream",
		Args:  usageArgs(cobra.ExactArgs(2)),
		RunE: func(command *cobra.Command, args []string) error {
			reason = strings.TrimSpace(reason)
			if reason == "" {
				return &usageError{err: errors.New("--reason is required to audit the force-succeed")}
			}
			client, err := newAPIClient(cf, opts)
			if err != nil {
				return err
			}
			body := map[string]any{
				"reason":                      reason,
				"allow_unverified_gatekeeper": allowUnverifiedGatekeeper,
			}
			var resp struct {
				Succeeded          bool     `json:"succeeded"`
				Pending            bool     `json:"pending"`
				ForceAccepted      bool     `json:"force_accepted"`
				AlreadySucceeded   bool     `json:"already_succeeded"`
				RunID              string   `json:"run_id"`
				NodeAddr           string   `json:"node_addr"`
				Status             string   `json:"status"`
				WorkBranch         string   `json:"work_branch"`
				CommitSHA          string   `json:"commit_sha"`
				AwakenedDownstream []string `json:"awakened_downstream"`
				RunStatus          string   `json:"run_status"`
				CheckpointSeq      uint64   `json:"checkpoint_seq"`
				CheckpointSHA      string   `json:"checkpoint_sha"`
				GatekeeperVerified bool     `json:"gatekeeper_verified"`
			}
			if err := client.doJSON(
				command.Context(),
				http.MethodPost,
				fmt.Sprintf("/api/v1/runs/%s/nodes/%s/force-succeed", url.PathEscape(args[0]), url.PathEscape(args[1])),
				body,
				&resp,
			); err != nil {
				return err
			}
			if resp.Pending {
				_, _ = fmt.Fprintf(
					command.OutOrStdout(),
					"Force-succeed pending work-ref promotion confirmation for %s (status=%s run_status=%s work_branch=%s commit_sha=%s gatekeeper_verified=%t checkpoint_sha=%s); retry or wait for the promotion to confirm\n",
					resp.NodeAddr, resp.Status, resp.RunStatus, resp.WorkBranch, resp.CommitSHA,
					resp.GatekeeperVerified, resp.CheckpointSHA,
				)
				return nil
			}
			_, _ = fmt.Fprintf(
				command.OutOrStdout(),
				"Force-succeed accepted for %s (status=%s run_status=%s work_branch=%s commit_sha=%s gatekeeper_verified=%t checkpoint_sha=%s awakened_downstream=%s)\n",
				resp.NodeAddr, resp.Status, resp.RunStatus, resp.WorkBranch, resp.CommitSHA,
				resp.GatekeeperVerified, resp.CheckpointSHA, strings.Join(resp.AwakenedDownstream, ","),
			)
			return nil
		},
	}
	bindClientFlags(cmd, &cf)
	cmd.Flags().StringVar(&reason, "reason", "", "required audit reason for force-accepting the checkpoint")
	cmd.Flags().BoolVar(&allowUnverifiedGatekeeper, "allow-unverified-gatekeeper", false,
		"allow promotion when the gatekeeper did not verify the checkpoint")
	return cmd
}

func newNodesResumeCommand(opts Options) *cobra.Command {
	var (
		cf            clientFlags
		extraQCRounds int
		message       string
		noResetQC     bool
	)
	cmd := &cobra.Command{
		Use:   "resume <run_id> <node_addr>",
		Short: "Resume a FAILED worker node from its latest checkpoint with a reset QC round budget",
		Args:  usageArgs(cobra.ExactArgs(2)),
		RunE: func(command *cobra.Command, args []string) error {
			if extraQCRounds < 0 {
				return &usageError{err: errors.New("--extra-qc-rounds must be >= 0")}
			}
			client, err := newAPIClient(cf, opts)
			if err != nil {
				return err
			}
			body := map[string]any{
				"reset_qc_rounds": !noResetQC,
			}
			if extraQCRounds > 0 {
				body["extra_qc_rounds"] = extraQCRounds
			}
			if strings.TrimSpace(message) != "" {
				body["message"] = message
			}
			var resp struct {
				Resumed       bool   `json:"resumed"`
				RunID         string `json:"run_id"`
				NodeAddr      string `json:"node_addr"`
				Status        string `json:"status"`
				Generation    uint64 `json:"generation"`
				QCRoundBudget int    `json:"qc_round_budget"`
				CheckpointRef string `json:"checkpoint_ref"`
			}
			if err := client.doJSON(
				command.Context(),
				http.MethodPost,
				fmt.Sprintf("/api/v1/runs/%s/nodes/%s/resume", url.PathEscape(args[0]), url.PathEscape(args[1])),
				body,
				&resp,
			); err != nil {
				return err
			}
			_, _ = fmt.Fprintf(
				command.OutOrStdout(),
				"Resume accepted for %s (status=%s generation=%d qc_round_budget=%d checkpoint=%s)\n",
				resp.NodeAddr, resp.Status, resp.Generation, resp.QCRoundBudget, resp.CheckpointRef,
			)
			return nil
		},
	}
	bindClientFlags(cmd, &cf)
	cmd.Flags().IntVar(&extraQCRounds, "extra-qc-rounds", 0, "additional QC rounds to grant on top of the configured budget")
	cmd.Flags().StringVar(&message, "message", "", "optional operator guidance message queued on the node board")
	cmd.Flags().BoolVar(&noResetQC, "no-reset-qc-rounds", false, "keep the consumed QC round count instead of resetting it")
	return cmd
}

func newDeleteCommand(opts Options) *cobra.Command {
	var (
		cf     clientFlags
		noWait bool
	)
	cmd := &cobra.Command{
		Use:   "delete <run_id>",
		Short: "Stop and delete a run, cleaning up intermediate Git branches and blobs",
		Args:  usageArgs(cobra.ExactArgs(1)),
		RunE: func(command *cobra.Command, args []string) error {
			client, err := newAPIClient(cf, opts)
			if err != nil {
				return err
			}
			runID := args[0]
			path := "/api/v1/runs/" + url.PathEscape(runID) + "?no_wait=true"
			var resp run.DeleteRunResp
			if err := client.doJSON(command.Context(), http.MethodDelete, path, nil, &resp); err != nil {
				return err
			}
			if resp.Warning != "" {
				// A degraded acknowledgement is not a failure: the cleanup is running, only the
				// durable retry could not be armed. Surface it without masking the deletion.
				_, _ = fmt.Fprintf(command.ErrOrStderr(), "warning: %s\n", resp.Warning)
			}
			if noWait || resp.Deleted || resp.Status != run.RunStatusDeleting {
				return printDeleteResult(command.OutOrStdout(), runID, resp.Deleted, resp.Status)
			}
			status, err := waitForRunDeleted(command.Context(), client, runID)
			if err != nil {
				return err
			}
			return printDeleteResult(command.OutOrStdout(), runID, true, status)
		},
	}
	bindClientFlags(cmd, &cf)
	cmd.Flags().BoolVar(&noWait, "no-wait", false, "request async deletion and return immediately without polling for completion")
	cmd.Flags().DurationVar(&cf.Timeout, "timeout", defaultHTTPTimeout, "HTTP request timeout (for example 90s)")
	return cmd
}

const deletePollInterval = 100 * time.Millisecond

func printDeleteResult(w io.Writer, runID string, deleted bool, status run.RunStatus) error {
	_, err := fmt.Fprintf(w, "Deleted run %s (deleted=%v, status=%s)\n", runID, deleted, status)
	return err
}

func waitForRunDeleted(ctx context.Context, client *apiClient, runID string) (run.RunStatus, error) {
	path := "/api/v1/runs/" + url.PathEscape(runID)
	ticker := time.NewTicker(deletePollInterval)
	defer ticker.Stop()
	for {
		var detail server.RunDetailResponse
		if err := client.doJSON(ctx, http.MethodGet, path, nil, &detail); err != nil {
			return "", err
		}
		if detail.Status == run.RunStatusDeleted {
			return detail.Status, nil
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-ticker.C:
		}
	}
}

func newInterjectCommand(opts Options) *cobra.Command {
	var (
		cf      clientFlags
		message string
		wait    bool
		target  string
	)
	cmd := &cobra.Command{
		Use:     "interject <run_id> <node_id>",
		Aliases: []string{"comment", "msg"},
		Short:   "Send a live human diary interjection to a running node",
		Args:    usageArgs(cobra.ExactArgs(2)),
		RunE: func(command *cobra.Command, args []string) error {
			return runInterject(command, args, opts, cf, message, wait, target)
		},
	}
	bindClientFlags(cmd, &cf)
	cmd.Flags().StringVarP(&message, "message", "m", "", "interjection message")
	cmd.Flags().BoolVar(&wait, "wait", false, "wait for human confirmation after agent responds")
	cmd.Flags().StringVar(
		&target,
		"target",
		"",
		"consuming session role: worker (default), qc, or both",
	)
	return cmd
}

type interjectNodeProjection struct {
	Status       run.NodeStatus `json:"status"`
	CurrentEpoch uint64         `json:"current_epoch"`
	ManualPaused bool           `json:"manual_paused"`
}

func runInterject(command *cobra.Command, args []string, opts Options, cf clientFlags, message string, wait bool, target string) error {
	if strings.TrimSpace(message) == "" {
		return &usageError{err: errors.New("-m / --message is required")}
	}
	// An unknown role is a usage error, so it exits 2 before any request is sent.
	normalizedTarget, err := session.NormalizeInterjectionTarget(target)
	if err != nil {
		return &usageError{err: err}
	}
	client, err := newAPIClient(cf, opts)
	if err != nil {
		return err
	}
	runID, nodeAddr := args[0], args[1]
	resp, err := enqueueInterjection(command.Context(), client, runID, nodeAddr, message, normalizedTarget, wait)
	if err != nil {
		return err
	}
	epoch, projected, status := interjectProjection(command.Context(), client, runID, nodeAddr, resp.Epoch)
	if projected {
		_, _ = fmt.Fprintf(
			command.OutOrStdout(),
			"Enqueued interjection %s (status=%s, epoch=%d, auto_resumed=%v)\n",
			resp.ID, status, epoch, resp.AutoResumed,
		)
		return nil
	}
	_, _ = fmt.Fprintf(
		command.OutOrStdout(),
		"Enqueued interjection %s (queue_status=%s, epoch=%d)\n",
		resp.ID, resp.Status, epoch,
	)
	return nil
}

func enqueueInterjection(
	ctx context.Context,
	client *apiClient,
	runID, nodeAddr, message, target string,
	wait bool,
) (*run.EnqueueInterjectionResp, error) {
	var resp run.EnqueueInterjectionResp
	err := client.doJSON(
		ctx,
		http.MethodPost,
		fmt.Sprintf("/api/v1/runs/%s/nodes/%s/diary-messages", url.PathEscape(runID), url.PathEscape(nodeAddr)),
		run.EnqueueInterjectionReq{
			Message:             message,
			Target:              target,
			WaitForConfirmation: wait,
		},
		&resp,
	)
	if err != nil {
		return nil, err
	}
	return &resp, nil
}

// interjectProjection reads the node projection so the CLI reports the actor's own wake-up result.
func interjectProjection(ctx context.Context, client *apiClient, runID, nodeAddr string, fallbackEpoch uint64) (uint64, bool, run.NodeStatus) {
	var detail interjectNodeProjection
	err := client.doJSON(
		ctx,
		http.MethodGet,
		fmt.Sprintf("/api/v1/runs/%s/nodes/%s", url.PathEscape(runID), url.PathEscape(nodeAddr)),
		nil,
		&detail,
	)
	if err != nil {
		return fallbackEpoch, false, run.NodeStatus("")
	}
	epoch := fallbackEpoch
	if detail.CurrentEpoch > 0 {
		epoch = detail.CurrentEpoch
	}
	return epoch, true, detail.Status
}

func newDecisionsCommand(opts Options) *cobra.Command {
	var (
		cf     clientFlags
		runID  string
		status string
	)
	decisionsCmd := &cobra.Command{
		Use:   "decisions",
		Short: "List or respond to human decision cards",
		Args:  usageArgs(cobra.NoArgs),
		RunE: func(command *cobra.Command, _ []string) error {
			return listDecisions(command, opts, cf, runID, status)
		},
	}
	bindClientFlags(decisionsCmd, &cf)
	decisionsCmd.Flags().StringVar(&runID, "run", "", "filter decisions by run_id")
	decisionsCmd.Flags().StringVar(&status, "status", "", "filter decisions by status (PENDING, ANSWERED, INVALIDATED)")

	var listCF clientFlags
	var listRunID, listStatus string
	listCmd := &cobra.Command{
		Use:   "list",
		Short: "List human decision cards",
		Args:  usageArgs(cobra.NoArgs),
		RunE: func(command *cobra.Command, _ []string) error {
			return listDecisions(command, opts, listCF, listRunID, listStatus)
		},
	}
	bindClientFlags(listCmd, &listCF)
	listCmd.Flags().StringVar(&listRunID, "run", "", "filter decisions by run_id")
	listCmd.Flags().StringVar(&listStatus, "status", "", "filter decisions by status (PENDING, ANSWERED, INVALIDATED)")

	var (
		respCF       clientFlags
		respRunID    string
		respNodeAddr string
		choice       string
		comment      string
		respGrants   []string
	)
	respondCmd := &cobra.Command{
		Use:   "respond <decision_id>",
		Short: "Respond to a pending decision or trap card",
		Args:  usageArgs(cobra.ExactArgs(1)),
		RunE: func(command *cobra.Command, args []string) error {
			return runDecisionRespond(command, args[0], opts, respCF, respRunID, respNodeAddr, choice, comment, respGrants)
		},
	}
	bindClientFlags(respondCmd, &respCF)
	respondCmd.Flags().StringVar(&respRunID, "run", "", "owning run_id (auto-detected if omitted)")
	respondCmd.Flags().StringVar(&respNodeAddr, "node", "", "owning node_addr (auto-detected if omitted)")
	respondCmd.Flags().StringVar(&choice, "choice", "", "selected option id (required for trap cards)")
	respondCmd.Flags().StringVar(&comment, "comment", "", "free-text answer or trap feedback")
	respondCmd.Flags().StringArrayVar(&respGrants, "grant-writable-path", nil,
		"temporary writable path glob to grant before answering (repeatable)")

	decisionsCmd.AddCommand(listCmd, respondCmd)
	return decisionsCmd
}

func runDecisionRespond(
	command *cobra.Command,
	cardID string,
	opts Options,
	cf clientFlags,
	runID, nodeAddr, choice, comment string,
	grantWritablePaths []string,
) error {
	ctx := command.Context()
	client, err := newAPIClient(cf, opts)
	if err != nil {
		return err
	}
	// Look up card metadata when run/node are omitted, so trap cards can be validated client-side
	// before the request is sent.
	matchedCard := lookupDecisionCard(ctx, client, runID, nodeAddr, cardID)
	if matchedCard != nil {
		if strings.TrimSpace(runID) == "" {
			runID = matchedCard.RunID
		}
		if strings.TrimSpace(nodeAddr) == "" {
			nodeAddr = matchedCard.NodeAddr
		}
		if err := validateDecisionResponse(*matchedCard, choice, comment); err != nil {
			return err
		}
	}

	var resp run.SubmitDecisionResp
	body := decisionResponseBody(runID, nodeAddr, choice, comment)
	if len(grantWritablePaths) > 0 {
		body["grant_writable_paths"] = grantWritablePaths
	}
	if err := client.doJSON(
		ctx,
		http.MethodPost,
		fmt.Sprintf("/api/v1/decisions/%s/respond", url.PathEscape(cardID)),
		body,
		&resp,
	); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(command.OutOrStdout(), "Decision %s accepted (status=%s, auto_resumed=%v)\n", cardID, resp.Status, resp.AutoResumed)
	return nil
}

func lookupDecisionCard(ctx context.Context, client *apiClient, runID, nodeAddr, cardID string) *run.DecisionCard {
	if strings.TrimSpace(runID) != "" && strings.TrimSpace(nodeAddr) != "" {
		return nil
	}
	q := url.Values{}
	if strings.TrimSpace(runID) != "" {
		q.Set("run_id", strings.TrimSpace(runID))
	}
	path := "/api/v1/decisions"
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	var decResp struct {
		Decisions []run.DecisionCard `json:"decisions"`
	}
	if err := client.doJSON(ctx, http.MethodGet, path, nil, &decResp); err != nil {
		return nil
	}
	var matched *run.DecisionCard
	for i := range decResp.Decisions {
		c := decResp.Decisions[i]
		if c.CardID != cardID {
			continue
		}
		if matched == nil || c.Status == run.DecisionStatusPending {
			cp := c
			matched = &cp
		}
	}
	return matched
}

func decisionResponseBody(runID, nodeAddr, choice, comment string) map[string]any {
	body := map[string]any{}
	if strings.TrimSpace(runID) != "" {
		body["run_id"] = strings.TrimSpace(runID)
	}
	if strings.TrimSpace(nodeAddr) != "" {
		body["node_addr"] = strings.TrimSpace(nodeAddr)
	}
	if strings.TrimSpace(choice) != "" {
		body["selected_option"] = strings.TrimSpace(choice)
	}
	if strings.TrimSpace(comment) != "" {
		body["answer_text"] = comment
	}
	return body
}

func listDecisions(command *cobra.Command, opts Options, cf clientFlags, runID, status string) error {
	client, err := newAPIClient(cf, opts)
	if err != nil {
		return err
	}
	q := url.Values{}
	if strings.TrimSpace(runID) != "" {
		q.Set("run_id", strings.TrimSpace(runID))
	}
	if strings.TrimSpace(status) != "" {
		q.Set("status", strings.TrimSpace(status))
	}
	path := "/api/v1/decisions"
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	var resp struct {
		Decisions []run.DecisionCard `json:"decisions"`
	}
	if err := client.doJSON(command.Context(), http.MethodGet, path, nil, &resp); err != nil {
		return err
	}
	printDecisions(command.OutOrStdout(), resp.Decisions)
	return nil
}

func printDecisions(w io.Writer, cards []run.DecisionCard) {
	for _, c := range cards {
		encodedOpts, _ := json.Marshal(trapOptionIDs(c))
		_, _ = fmt.Fprintf(w, "%s\trun=%s\tnode=%s\tkind=%s\tstatus=%s\ttrap=%s\tcommit=%s\tartifacts=%d\toptions=%s\n",
			c.CardID, c.RunID, c.NodeAddr, c.Kind, c.Status,
			trapLabel(c), c.CommitSHA, len(c.ArtifactIDs), string(encodedOpts))
	}
}

func trapLabel(card run.DecisionCard) string {
	if strings.TrimSpace(card.TrapType) == "" && strings.TrimSpace(card.TrapName) == "" {
		return "-"
	}
	trapType := card.TrapType
	if strings.TrimSpace(trapType) == "" {
		trapType = "human"
	}
	if strings.TrimSpace(card.TrapName) == "" {
		return trapType
	}
	return trapType + "." + card.TrapName
}

// trapOptionIDs renders the option IDs a trap card accepts, falling back to the plain
// options list for non-trap cards so `decisions list` stays useful for every card kind.
func trapOptionIDs(card run.DecisionCard) []string {
	if len(card.TrapOptions) > 0 {
		ids := make([]string, 0, len(card.TrapOptions))
		for _, opt := range card.TrapOptions {
			ids = append(ids, opt.ID)
		}
		return ids
	}
	return card.Options
}

// validateDecisionResponse rejects client-side usage errors for trap cards before the server
// becomes authoritative. Cards whose kind is not a trap keep permissive passthrough behavior.
func validateDecisionResponse(card run.DecisionCard, choice, comment string) error {
	selected := strings.TrimSpace(choice)
	switch card.Kind {
	case run.DecisionKindTrapHuman:
		if selected == "" {
			return &usageError{err: fmt.Errorf("trap human card %s requires --choice (valid: %s)", card.CardID, strings.Join(trapOptionIDs(card), ", "))}
		}
		option, ok := lookupTrapOption(card.TrapOptions, selected)
		if !ok {
			return &usageError{err: fmt.Errorf("--choice %q is not a declared option of trap human card %s (valid: %s)", selected, card.CardID, strings.Join(trapOptionIDs(card), ", "))}
		}
		if option.RequireFeedback && strings.TrimSpace(comment) == "" {
			return &usageError{err: fmt.Errorf("--choice %q requires feedback: pass --comment \"...\"", selected)}
		}
	case run.DecisionKindTrapPRClosed:
		switch selected {
		case "continue_rework", "abort_run":
		case "":
			return &usageError{err: fmt.Errorf("trap_pr_closed card %s requires --choice (valid: continue_rework, abort_run)", card.CardID)}
		default:
			return &usageError{err: fmt.Errorf("--choice %q is invalid for trap_pr_closed card %s (valid: continue_rework, abort_run)", selected, card.CardID)}
		}
	}
	return nil
}

func lookupTrapOption(options []run.TrapOption, id string) (run.TrapOption, bool) {
	for _, opt := range options {
		if opt.ID == id {
			return opt, true
		}
	}
	return run.TrapOption{}, false
}
