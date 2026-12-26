package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	corespec "github.com/lonegunmanb/sofa/internal/spec"
	"github.com/spf13/cobra"
)

// workersListResponse mirrors the read-only GET /api/v1/workers envelope. The CLI keeps its
// own copy so the transport stays a JSON contract rather than a Go type dependency.
type workersListResponse struct {
	Workers           []workerListEntry   `json:"workers"`
	PendingQueueDepth int                 `json:"pending_queue_depth"`
	PendingClaims     []pendingClaimEntry `json:"pending_claims"`
	ActiveDrain       *activeDrainEntry   `json:"active_drain,omitempty"`
}

type workerListEntry struct {
	ProcessID         string               `json:"process_id"`
	AppID             string               `json:"app_id"`
	Status            string               `json:"status"`
	AllowHostSandbox  bool                 `json:"allow_host_sandbox"`
	SupportedRuntimes []string             `json:"supported_runtimes"`
	NestedVirt        bool                 `json:"nested_virt"`
	Attributes        map[string]string    `json:"attributes"`
	Resources         workerResourcesEntry `json:"resources"`
	ActiveLeases      []workerLeaseEntry   `json:"active_leases"`
	Devices           []workerDeviceEntry  `json:"devices"`
	Taints            []string             `json:"taints"`
	ReservedForDrain  *reservedDrainEntry  `json:"reserved_for_drain,omitempty"`
}

type workerResourcesEntry struct {
	TotalMilliCPU          int64  `json:"total_milli_cpu"`
	AllocatableMilliCPU    int64  `json:"allocatable_milli_cpu"`
	UsedMilliCPU           int64  `json:"used_milli_cpu"`
	TotalMemoryBytes       uint64 `json:"total_memory_bytes"`
	AllocatableMemoryBytes uint64 `json:"allocatable_memory_bytes"`
	UsedMemoryBytes        uint64 `json:"used_memory_bytes"`
	ActiveSlots            int    `json:"active_slots"`
	MaxConcurrency         int    `json:"max_concurrency"`
}

type workerLeaseEntry struct {
	LeaseKey    string   `json:"lease_key"`
	RunID       string   `json:"run_id"`
	NodeAddr    string   `json:"node_addr"`
	MilliCPU    int64    `json:"milli_cpu"`
	MemoryBytes uint64   `json:"memory_bytes"`
	DeviceIDs   []string `json:"device_ids"`
}

type workerDeviceEntry struct {
	Vendor      string `json:"vendor"`
	Type        string `json:"type"`
	ID          string `json:"id"`
	Healthy     bool   `json:"healthy"`
	HealthDesc  string `json:"health_desc"`
	LeasedByKey string `json:"leased_by_key"`
}

type reservedDrainEntry struct {
	LeaseKey          string `json:"lease_key"`
	RunID             string `json:"run_id"`
	NodeAddr          string `json:"node_addr"`
	MilliCPU          int64  `json:"milli_cpu"`
	MemoryBytes       uint64 `json:"memory_bytes"`
	RequestedGPUCount int    `json:"requested_gpu_count"`
}

type pendingClaimEntry struct {
	LeaseKey          string                   `json:"lease_key"`
	RunID             string                   `json:"run_id"`
	NodeAddr          string                   `json:"node_addr"`
	MilliCPU          int64                    `json:"milli_cpu"`
	MemoryBytes       uint64                   `json:"memory_bytes"`
	RequestedGPUCount int                      `json:"requested_gpu_count"`
	Attempts          int                      `json:"attempts"`
	LastRejections    placementRejectionsEntry `json:"last_rejections"`
}

type activeDrainEntry struct {
	LeaseKey          string `json:"lease_key"`
	RunID             string `json:"run_id"`
	NodeAddr          string `json:"node_addr"`
	TargetProcessID   string `json:"target_process_id"`
	RequestedGPUCount int    `json:"requested_gpu_count"`
}

type placementRejectionsEntry struct {
	UnhealthyOrDead int `json:"unhealthy_or_dead"`
	HostDisabled    int `json:"host_disabled"`
	Tainted         int `json:"tainted"`
	Constraint      int `json:"constraint"`
	CPUMemory       int `json:"cpu_memory"`
	Device          int `json:"device"`
	ActiveDrain     int `json:"active_drain"`
}

// Summary mirrors registry.PlacementRejections.Summary so CLI output and control-plane logs
// share one vocabulary across all seven funnel dimensions.
func (r placementRejectionsEntry) Summary() string {
	return fmt.Sprintf("unhealthy_or_dead=%d host_disabled=%d tainted=%d constraint=%d cpu_memory=%d device=%d active_drain=%d",
		r.UnhealthyOrDead, r.HostDisabled, r.Tainted, r.Constraint, r.CPUMemory, r.Device, r.ActiveDrain)
}

func newWorkersCommand(opts Options) *cobra.Command {
	workersCmd := &cobra.Command{
		Use:   "workers",
		Short: "Inspect and manage the worker fleet",
		Args:  usageArgs(cobra.NoArgs),
	}

	var (
		cf     clientFlags
		all    bool
		asJSON bool
	)
	listCmd := &cobra.Command{
		Use:   "list",
		Short: "List worker processes, capacity, leases and pending placement claims",
		Args:  usageArgs(cobra.NoArgs),
		RunE: func(command *cobra.Command, _ []string) error {
			return listWorkers(command, opts, cf, all, asJSON)
		},
	}
	bindClientFlags(listCmd, &cf)
	listCmd.Flags().BoolVar(&all, "all", false, "include DEAD worker records")
	listCmd.Flags().BoolVar(&asJSON, "json", false, "print the raw JSON snapshot")

	workersCmd.AddCommand(listCmd, newWorkersTaintCommand(opts), newWorkersUntaintCommand(opts),
		newWorkersWaitIdleCommand(opts))
	return workersCmd
}

func newWorkersTaintCommand(opts Options) *cobra.Command {
	var (
		cf        clientFlags
		taintOpts workerTaintOptions
	)
	cmd := &cobra.Command{
		Use:   "taint <process_id> <taint>...",
		Short: "Add taints to a worker, optionally waiting for it to drain",
		Args:  usageArgs(cobra.MinimumNArgs(1)),
		RunE: func(command *cobra.Command, _ []string) error {
			return runWorkerTaint(command, opts, cf, taintOpts)
		},
	}
	bindClientFlags(cmd, &cf)
	cmd.Flags().BoolVar(&taintOpts.replace, "replace", false,
		"replace the whole taint set instead of adding to it")
	cmd.Flags().BoolVar(&taintOpts.wait, "wait", false,
		"wait until the tainted worker drains every active slot")
	cmd.Flags().DurationVar(&taintOpts.timeout, "timeout", 0,
		"maximum time to wait for the drain with --wait (0 = no limit)")
	cmd.Flags().BoolVar(&taintOpts.asJSON, "json", false, "print the taint projection as compact JSON")
	return cmd
}

func newWorkersUntaintCommand(opts Options) *cobra.Command {
	var (
		cf clientFlags
		wo workerUntaintOptions
	)
	cmd := &cobra.Command{
		Use:   "untaint <process_id> [<taint>...]",
		Short: "Remove named taints from a worker, or clear the whole set",
		Args:  usageArgs(cobra.MinimumNArgs(1)),
		RunE: func(command *cobra.Command, _ []string) error {
			return runWorkerUntaint(command, opts, cf, wo)
		},
	}
	bindClientFlags(cmd, &cf)
	cmd.Flags().BoolVar(&wo.all, "all", false, "clear every taint on the worker")
	cmd.Flags().BoolVar(&wo.asJSON, "json", false, "print the taint projection as compact JSON")
	return cmd
}

func newWorkersWaitIdleCommand(opts Options) *cobra.Command {
	var (
		cf clientFlags
		wo workerWaitOptions
	)
	cmd := &cobra.Command{
		Use:   "wait-idle [<process_id>]",
		Short: "Block until a tainted worker has no active slot left",
		Args:  usageArgs(cobra.MaximumNArgs(1)),
		RunE: func(command *cobra.Command, args []string) error {
			processID, err := resolveWaitWorkerID(command, args)
			if err != nil {
				return err
			}
			return runWorkerWaitIdle(command, opts, cf, wo, processID)
		},
	}
	bindClientFlags(cmd, &cf)
	cmd.Flags().BoolVar(&wo.allowUntainted, "allow-untainted", false,
		"wait for the drain even when the worker currently carries no taint")
	cmd.Flags().DurationVar(&wo.timeout, "timeout", 0,
		"maximum time to wait for the drain (0 = no limit)")
	return cmd
}

func listWorkers(command *cobra.Command, opts Options, cf clientFlags, includeDead, asJSON bool) error {
	client, err := newAPIClient(cf, opts)
	if err != nil {
		return err
	}

	var raw json.RawMessage
	if err := client.listWorkers(includeDead, &raw); err != nil {
		return err
	}
	writer := command.OutOrStdout()

	if asJSON {
		var pretty bytes.Buffer
		if err := json.Indent(&pretty, raw, "", "  "); err != nil {
			return fmt.Errorf("format workers JSON: %w", err)
		}
		_, _ = fmt.Fprintln(writer, pretty.String())
		return nil
	}

	var resp workersListResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return fmt.Errorf("decode workers response: %w", err)
	}
	return writeWorkersTable(writer, resp)
}

const shutdown272Taint = "nib.system/shutting-down"

func workerDisplayStatus(worker workerListEntry) string {
	if strings.EqualFold(strings.TrimSpace(worker.Status), "DEAD") {
		return worker.Status
	}
	for _, taint := range worker.Taints {
		if taint == shutdown272Taint {
			return "SHUTTING_DOWN"
		}
	}
	return worker.Status
}

func writeWorkersTable(w io.Writer, resp workersListResponse) error {
	tw := tabwriter.NewWriter(w, 0, 8, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "PROCESS_ID\tHOST/OS\tIP\tSTATUS\tRUNTIMES\tNESTED_VIRT\tTAINTS\tCPU (USED/ALLOC)\tMEMORY (USED/ALLOC)\tGPUS (USED/HEALTHY/TOTAL)\tNOTES")
	for _, worker := range resp.Workers {
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s / %s\t%s / %s\t%s\t%s\n",
			worker.ProcessID,
			workerHostOS(worker),
			workerIP(worker),
			workerDisplayStatus(worker),
			workerRuntimes(worker),
			workerNestedVirt(worker),
			formatWorkerTaints(worker.Taints),
			formatWorkerCPU(worker.Resources.UsedMilliCPU),
			formatWorkerCPU(worker.Resources.AllocatableMilliCPU),
			formatWorkerMemory(worker.Resources.UsedMemoryBytes),
			formatWorkerMemory(worker.Resources.AllocatableMemoryBytes),
			formatWorkerGPUs(worker),
			workerNotes(worker),
		)
	}
	if err := tw.Flush(); err != nil {
		return err
	}

	if resp.PendingQueueDepth > 0 {
		_, _ = fmt.Fprintln(w)
		printPendingQueue(w, resp)
	}
	return nil
}

func printPendingQueue(w io.Writer, resp workersListResponse) {
	_, _ = fmt.Fprintln(w, "Pending Queue")
	tw := tabwriter.NewWriter(w, 0, 8, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "LEASE_KEY\tRUN\tNODE\tCPU\tMEMORY\tGPUS\tATTEMPTS\tREJECTIONS")
	for _, claim := range resp.PendingClaims {
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s cores\t%s GiB\t%d\t%d\t%s\n",
			claim.LeaseKey,
			orDash(claim.RunID),
			orDash(claim.NodeAddr),
			formatWorkerCPU(claim.MilliCPU),
			formatWorkerMemory(claim.MemoryBytes),
			claim.RequestedGPUCount,
			claim.Attempts,
			claim.LastRejections.Summary(),
		)
	}
	_ = tw.Flush()
}

func workerHostOS(worker workerListEntry) string {
	host := strings.TrimSpace(worker.Attributes["hostname"])
	if host == "" {
		host = worker.ProcessID
	}
	osName := strings.TrimSpace(worker.Attributes["os"])
	if osName == "" {
		osName = "-"
	}
	return host + "/" + osName
}

// workerIP renders the advertised host IP, or a dash when the worker has none.
func workerIP(worker workerListEntry) string {
	if ip := strings.TrimSpace(worker.Attributes["ip"]); ip != "" {
		return ip
	}
	return "-"
}

// workerRuntimes renders the supported sandbox runtimes, falling back to the legacy `runtime`
// attribute for control planes that predate the typed field.
func workerRuntimes(worker workerListEntry) string {
	if len(worker.SupportedRuntimes) > 0 {
		return strings.Join(worker.SupportedRuntimes, ",")
	}
	seen := make(map[string]bool)
	var list []string
	for _, part := range strings.Split(worker.Attributes["runtime"], ",") {
		if tok := strings.TrimSpace(part); tok != "" && !seen[tok] {
			seen[tok] = true
			list = append(list, tok)
		}
	}
	if worker.AllowHostSandbox && !seen["host"] {
		list = append(list, "host")
	}
	if len(list) == 0 {
		return "-"
	}
	return strings.Join(list, ",")
}

// workerNestedVirt renders the advertised nested-virtualization capability, accepting either the
// typed field or the legacy string attribute.
func workerNestedVirt(worker workerListEntry) string {
	if worker.NestedVirt || strings.EqualFold(strings.TrimSpace(worker.Attributes["cpu.nested_virt"]), "true") {
		return "yes"
	}
	return "no"
}

func formatWorkerCPU(milliCPU int64) string {
	return fmt.Sprintf("%.1f", float64(milliCPU)/1000)
}

func formatWorkerMemory(bytes uint64) string {
	return fmt.Sprintf("%.1f", float64(bytes)/(1<<30))
}

func formatWorkerGPUs(worker workerListEntry) string {
	leased := 0
	healthy := 0
	for _, device := range worker.Devices {
		if device.Healthy {
			healthy++
		}
		if strings.TrimSpace(device.LeasedByKey) != "" {
			leased++
		}
	}
	return fmt.Sprintf("%d/%d/%d", leased, healthy, len(worker.Devices))
}

func workerNotes(worker workerListEntry) string {
	notes := make([]string, 0, 2)
	if worker.ReservedForDrain != nil {
		notes = append(notes, "reserved-queue-#1")
	}
	if worker.AllowHostSandbox {
		notes = append(notes, "host-enabled")
	}
	if len(notes) == 0 {
		return "-"
	}
	return strings.Join(notes, ",")
}

func orDash(value string) string {
	if strings.TrimSpace(value) == "" {
		return "-"
	}
	return value
}

// formatWorkerTaints renders the taint set as the ascending comma-joined list the control plane
// publishes, or a dash when the worker is schedulable by every task.
func formatWorkerTaints(taints []string) string {
	if len(taints) == 0 {
		return "-"
	}
	sorted := append([]string{}, taints...)
	sort.Strings(sorted)
	return strings.Join(sorted, ",")
}

type workerTaintOptions struct {
	replace bool
	wait    bool
	timeout time.Duration
	asJSON  bool
}

type workerUntaintOptions struct {
	all    bool
	asJSON bool
}

type workerWaitOptions struct {
	processID      string
	allowUntainted bool
	timeout        time.Duration
}

func runWorkerTaint(command *cobra.Command, opts Options, cf clientFlags, to workerTaintOptions) error {
	args := command.Flags().Args()
	if len(args) < 2 {
		return &usageError{err: errors.New("process_id and at least one taint token are required")}
	}
	processID := strings.TrimSpace(args[0])
	if processID == "" {
		return &usageError{err: errors.New("process_id must not be empty")}
	}
	taints, err := normalizeTaintArgs(args[1:])
	if err != nil {
		return err
	}
	if len(taints) == 0 {
		return &usageError{err: errors.New("at least one taint token is required")}
	}

	client, err := newAPIClient(cf, opts)
	if err != nil {
		return err
	}
	ctx := command.Context()

	var result *workerTaintsResult
	if to.replace {
		result, err = client.putWorkerTaints(ctx, processID, taints)
	} else {
		result, err = client.patchWorkerTaints(ctx, processID, taints, nil)
	}
	if err != nil {
		return err
	}
	if to.wait {
		return waitWorkerIdleWithClient(command, client, workerWaitOptions{
			processID: processID,
			timeout:   to.timeout,
		})
	}
	return writeWorkerTaintResult(command.OutOrStdout(), result, to.asJSON)
}

func runWorkerUntaint(command *cobra.Command, opts Options, cf clientFlags, uo workerUntaintOptions) error {
	args := command.Flags().Args()
	if len(args) < 1 {
		return &usageError{err: errors.New("process_id is required")}
	}
	processID := strings.TrimSpace(args[0])
	if processID == "" {
		return &usageError{err: errors.New("process_id must not be empty")}
	}
	taints, err := normalizeTaintArgs(args[1:])
	if err != nil {
		return err
	}
	// --all and named tokens are mutually exclusive in both directions: an empty selection would be
	// a silent no-op, and a mixed one would be ambiguous about what the operator meant to clear.
	switch {
	case uo.all && len(taints) > 0:
		return &usageError{err: errors.New("--all cannot be combined with named taint tokens")}
	case !uo.all && len(taints) == 0:
		return &usageError{err: errors.New("pass at least one taint token, or --all to clear every taint")}
	}

	client, err := newAPIClient(cf, opts)
	if err != nil {
		return err
	}
	ctx := command.Context()

	var result *workerTaintsResult
	if uo.all {
		result, err = client.putWorkerTaints(ctx, processID, []string{})
	} else {
		result, err = client.patchWorkerTaints(ctx, processID, nil, taints)
	}
	if err != nil {
		return err
	}
	return writeWorkerTaintResult(command.OutOrStdout(), result, uo.asJSON)
}

// normalizeTaintArgs flattens repeatable/comma-separated positional taint tokens and applies the
// frozen token grammar. Validation happens before the first request so a typo exits 2 instead of
// hitting the server.
func normalizeTaintArgs(raw []string) ([]string, error) {
	tokens := make([]string, 0, len(raw))
	for _, item := range raw {
		for _, part := range strings.Split(item, ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				return nil, &usageError{err: fmt.Errorf("invalid taint token %q", item)}
			}
			tokens = append(tokens, part)
		}
	}
	normalized, err := corespec.NormalizeTaintSet(tokens)
	if err != nil {
		return nil, &usageError{err: err}
	}
	return normalized, nil
}

func writeWorkerTaintResult(w io.Writer, result *workerTaintsResult, asJSON bool) error {
	if result == nil {
		return errors.New("taints update returned no result")
	}
	if asJSON {
		encoded, err := json.Marshal(result)
		if err != nil {
			return fmt.Errorf("encode taint result: %w", err)
		}
		if _, err := fmt.Fprintf(w, "%s\n", encoded); err != nil {
			return fmt.Errorf("write taint result: %w", err)
		}
		return nil
	}
	_, err := fmt.Fprintf(w, "worker %s taints=%s active_slots=%d drained=%t\n",
		result.ProcessID, formatWorkerTaints(result.Taints), result.ActiveSlots, result.Drained)
	if err != nil {
		return fmt.Errorf("write taint result: %w", err)
	}
	return nil
}

func runWorkerWaitIdle(
	command *cobra.Command,
	opts Options,
	cf clientFlags,
	wo workerWaitOptions,
	processID string,
) error {
	client, err := newAPIClient(cf, opts)
	if err != nil {
		return err
	}
	return waitWorkerIdleWithClient(command, client, workerWaitOptions{
		processID:      processID,
		allowUntainted: wo.allowUntainted,
		timeout:        wo.timeout,
	})
}

// resolveWaitWorkerID accepts the process id positionally or from the first non-empty stdin line,
// either as a bare id or as the `{"process_id": ...}` document `taint --json` emits.
func resolveWaitWorkerID(command *cobra.Command, args []string) (string, error) {
	raw := ""
	if len(args) > 0 {
		raw = strings.TrimSpace(args[0])
	}
	if raw == "" || raw == "-" {
		raw = firstNonEmptyLine(command.InOrStdin())
	}
	if raw == "" {
		return "", &usageError{err: errors.New(
			"process_id is required: pass <process_id> or pipe it on stdin")}
	}
	if strings.HasPrefix(raw, "{") {
		var payload struct {
			ProcessID string `json:"process_id"`
		}
		if err := json.Unmarshal([]byte(raw), &payload); err != nil {
			return "", &usageError{err: fmt.Errorf("invalid process_id JSON on stdin: %w", err)}
		}
		raw = strings.TrimSpace(payload.ProcessID)
	}
	if raw == "" {
		return "", &usageError{err: errors.New("process_id on stdin is empty")}
	}
	return raw, nil
}

// workerWaitResult is the single-line settlement document every terminating path writes to stdout.
// The optional projections are pointers so `active_slots: 0`, `drained: false` and `taints: []` are
// still printed while the two-field not_found/timeout documents stay two fields wide.
type workerWaitResult struct {
	ProcessID     string    `json:"process_id"`
	Status        string    `json:"status,omitempty"`
	Taints        *[]string `json:"taints,omitempty"`
	ActiveSlots   *int      `json:"active_slots,omitempty"`
	Drained       *bool     `json:"drained,omitempty"`
	Settled       bool      `json:"settled"`
	AbortedReason string    `json:"aborted_reason,omitempty"`
}

type workerWaitDecision int

const (
	workerWaitContinue workerWaitDecision = iota
	workerWaitSettled
	workerWaitAbortNotFound
	workerWaitAbortDead
	workerWaitAbortTaintsCleared
)

// fetchWorkersSnapshot reads the authoritative fleet snapshot for the drain wait. `Cache-Control:
// no-cache` makes the server invalidate its projection so the review sees the post-event state.
func fetchWorkersSnapshot(
	ctx context.Context,
	client *apiClient,
	includeDead bool,
) (*workersListResponse, error) {
	path := "/api/v1/workers"
	if includeDead {
		path += "?include_dead=true"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, client.baseURL+path, nil)
	if err != nil {
		return nil, fmt.Errorf("build workers snapshot request: %w", err)
	}
	req.Header.Set("Cache-Control", "no-cache")
	client.applyAuth(req.Header)

	resp, err := client.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 400 {
		return nil, decodeHTTPError(resp)
	}
	var snapshot workersListResponse
	if err := json.NewDecoder(resp.Body).Decode(&snapshot); err != nil {
		return nil, fmt.Errorf("decode workers snapshot: %w", err)
	}
	return &snapshot, nil
}

// classifyWorkerSnapshot applies the four-branch review of the frozen drain protocol: a vanished
// worker and a DEAD worker fail, a cleared taint set aborts with the dedicated exit code, an idle
// worker settles, and a still-busy worker keeps waiting.
func classifyWorkerSnapshot(
	processID string,
	snapshot *workersListResponse,
	allowUntainted bool,
) (workerWaitDecision, *workerWaitResult) {
	var worker *workerListEntry
	if snapshot != nil {
		for i := range snapshot.Workers {
			if snapshot.Workers[i].ProcessID == processID {
				worker = &snapshot.Workers[i]
				break
			}
		}
	}
	if worker == nil {
		return workerWaitAbortNotFound, &workerWaitResult{
			ProcessID:     processID,
			AbortedReason: "not_found",
		}
	}

	status := worker.Status
	taints := append([]string{}, worker.Taints...)
	slots := worker.Resources.ActiveSlots

	if strings.EqualFold(strings.TrimSpace(status), "DEAD") {
		return workerWaitAbortDead, &workerWaitResult{
			ProcessID:     processID,
			Status:        status,
			AbortedReason: "worker_dead",
		}
	}
	if !allowUntainted && len(taints) == 0 {
		return workerWaitAbortTaintsCleared, &workerWaitResult{
			ProcessID:     processID,
			Status:        status,
			Taints:        &taints,
			ActiveSlots:   &slots,
			AbortedReason: "taints_cleared",
		}
	}
	if slots == 0 {
		drained := len(taints) > 0
		return workerWaitSettled, &workerWaitResult{
			ProcessID:   processID,
			Status:      status,
			Taints:      &taints,
			ActiveSlots: &slots,
			Drained:     &drained,
			Settled:     true,
		}
	}
	return workerWaitContinue, nil
}

// waitWorkerIdleWithClient implements the linearizable Subscribe-Before-Snapshot drain wait: the
// journal tail is anchored first, the authoritative snapshot is reviewed second, and only then does
// the command block on the event stream. Any event that could have settled the wait strictly after
// the anchor is therefore still delivered, so no settle/clear edge can slip between the two steps.
func waitWorkerIdleWithClient(
	command *cobra.Command,
	client *apiClient,
	wo workerWaitOptions,
) error {
	ctx := command.Context()
	if wo.timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, wo.timeout)
		defer cancel()
	}
	emit := workerWaitResultEmitter(command.OutOrStdout(), wo.timeout)
	timeoutErr := workerWaitTimeoutError(ctx, wo, emit)

	// Step 1: anchor the journal tail. tainted_only is deliberately absent: it would filter
	// sofa.worker.taints_cleared out of the subscription and hide the abort edge.
	subscription := map[string]any{
		"process_id":  wo.processID,
		"event_names": workerLifecycleEventNames(),
	}
	events := newEventStreamClient(client)
	tail, err := events.tail(ctx, eventControlAggregate, subscription)
	if err != nil {
		return timeoutErr(err)
	}

	snapshot, err := fetchWorkersSnapshot(ctx, client, true)
	if err != nil {
		return timeoutErr(err)
	}
	if decision, result := classifyWorkerSnapshot(wo.processID, snapshot, wo.allowUntainted); decision != workerWaitContinue {
		return emit(result)
	}

	// Step 3: block on the stream, reconciling against the snapshot on every settle/clear edge and
	// on every heartbeat or truncation notice so a lost event becomes a bounded delay.
	session := &workerWaitSession{ctx: ctx, client: client, wo: wo}
	err = events.consume(ctx, eventControlAggregate, subscription, tail, eventHandlers{
		onEvent:    session.onEvent,
		onProgress: session.onProgress,
	})
	if err != nil {
		return timeoutErr(err)
	}
	if session.terminal == nil {
		return timeoutErr(context.DeadlineExceeded)
	}
	return emit(session.terminal)
}

func workerWaitResultEmitter(writer io.Writer, timeout time.Duration) func(*workerWaitResult) error {
	return func(result *workerWaitResult) error {
		encoded, err := json.Marshal(result)
		if err != nil {
			return fmt.Errorf("encode worker wait result: %w", err)
		}
		if _, err := fmt.Fprintf(writer, "%s\n", encoded); err != nil {
			return fmt.Errorf("write worker wait result: %w", err)
		}
		switch result.AbortedReason {
		case "not_found":
			return fmt.Errorf("worker %s not found", result.ProcessID)
		case "worker_dead":
			return fmt.Errorf("worker %s is DEAD", result.ProcessID)
		case "taints_cleared":
			return &taintsClearedError{processID: result.ProcessID}
		case "timeout":
			return &timeoutError{err: fmt.Errorf(
				"timed out after %s waiting for worker %s to drain", timeout, result.ProcessID)}
		}
		return nil
	}
}

func workerWaitTimeoutError(
	ctx context.Context,
	wo workerWaitOptions,
	emit func(*workerWaitResult) error,
) func(error) error {
	return func(err error) error {
		if wo.timeout > 0 &&
			(errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded)) {
			return emit(&workerWaitResult{ProcessID: wo.processID, AbortedReason: "timeout"})
		}
		if err != nil {
			return err
		}
		return emit(&workerWaitResult{ProcessID: wo.processID, AbortedReason: "timeout"})
	}
}

type workerWaitSession struct {
	ctx      context.Context
	client   *apiClient
	wo       workerWaitOptions
	terminal *workerWaitResult
}

func (s *workerWaitSession) review() (*workerWaitResult, bool, error) {
	snapshot, err := fetchWorkersSnapshot(s.ctx, s.client, true)
	if err != nil {
		return nil, false, err
	}
	decision, result := classifyWorkerSnapshot(s.wo.processID, snapshot, s.wo.allowUntainted)
	if decision == workerWaitContinue {
		return nil, false, nil
	}
	return result, true, nil
}

func (s *workerWaitSession) onEvent(occurrence eventOccurrence) (bool, error) {
	switch occurrence.Name {
	case eventWorkerDrained, eventWorkerTaintsCleared:
		result, done, reviewErr := s.review()
		if reviewErr != nil {
			return false, reviewErr
		}
		if done {
			s.terminal = result
			return true, nil
		}
		// A drained machine that a new tolerating task immediately re-occupied keeps the wait alive;
		// only the snapshot decides.
		return false, nil
	case eventWorkerLivenessChanged:
		var data struct {
			Status string `json:"status"`
		}
		if json.Unmarshal(occurrence.Data, &data) != nil {
			//nolint:nilerr // a malformed worker event payload cannot settle the wait and is ignored.
			return false, nil
		}
		if !strings.EqualFold(strings.TrimSpace(data.Status), "DEAD") {
			// SUSPECT (and any other transient liveness state) waits for self-healing.
			return false, nil
		}
		s.terminal = &workerWaitResult{
			ProcessID:     s.wo.processID,
			Status:        "DEAD",
			AbortedReason: "worker_dead",
		}
		return true, nil
	}
	return false, nil
}

func (s *workerWaitSession) onProgress(string, bool) (bool, error) {
	result, done, err := s.review()
	if err != nil {
		return false, err
	}
	if done {
		s.terminal = result
		return true, nil
	}
	return false, nil
}
