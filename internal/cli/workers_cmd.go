package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"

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
	Constraint      int `json:"constraint"`
	CPUMemory       int `json:"cpu_memory"`
	Device          int `json:"device"`
	ActiveDrain     int `json:"active_drain"`
}

// Summary mirrors registry.PlacementRejections.Summary so CLI output and control-plane logs
// share one vocabulary across all six funnel dimensions.
func (r placementRejectionsEntry) Summary() string {
	return fmt.Sprintf("unhealthy_or_dead=%d host_disabled=%d constraint=%d cpu_memory=%d device=%d active_drain=%d",
		r.UnhealthyOrDead, r.HostDisabled, r.Constraint, r.CPUMemory, r.Device, r.ActiveDrain)
}

func newWorkersCommand(opts Options) *cobra.Command {
	workersCmd := &cobra.Command{
		Use:   "workers",
		Short: "Inspect the read-only worker fleet",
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

	workersCmd.AddCommand(listCmd)
	return workersCmd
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

func writeWorkersTable(w io.Writer, resp workersListResponse) error {
	tw := tabwriter.NewWriter(w, 0, 8, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "PROCESS_ID\tHOST/OS\tIP\tSTATUS\tRUNTIMES\tNESTED_VIRT\tCPU (USED/ALLOC)\tMEMORY (USED/ALLOC)\tGPUS (USED/HEALTHY/TOTAL)\tNOTES")
	for _, worker := range resp.Workers {
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s / %s\t%s / %s\t%s\t%s\n",
			worker.ProcessID,
			workerHostOS(worker),
			workerIP(worker),
			worker.Status,
			workerRuntimes(worker),
			workerNestedVirt(worker),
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
