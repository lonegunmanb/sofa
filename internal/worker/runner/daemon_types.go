package runner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	daprclient "github.com/dapr/go-sdk/client"
	gitpkg "github.com/lonegunmanb/sofa/internal/git"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	nibspec "github.com/lonegunmanb/sofa/internal/spec"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
)

// EventsTopic is the Dapr PubSub topic carrying structured worker node log events.
const EventsTopic = "sofa-events"

// RegistryClient abstracts ProcessRegistryActor calls made by WorkerDaemon.
type RegistryClient interface {
	RegisterProcess(ctx context.Context, req *registry.RegisterProcessReq) (*registry.RegisterProcessResp, error)
	Heartbeat(ctx context.Context, req *registry.HeartbeatReq) (*registry.HeartbeatResp, error)
	ReleaseSlot(ctx context.Context, req *registry.ReleaseSlotReq) (*registry.ReleaseSlotResp, error)
}

// PubSubPublisher abstracts Dapr PubSub event publishing.
type PubSubPublisher interface {
	PublishEvent(ctx context.Context, pubsubName, topicName string, data any) error
}

// NodeOutcomeReport delivers completed or failed node execution outcomes back to NodeActor.
type NodeOutcomeReport struct {
	RunID      string      `json:"run_id"`
	NodeAddr   string      `json:"node_addr"`
	Epoch      uint64      `json:"epoch"`
	LeaseID    string      `json:"lease_id"`
	LeaseKey   string      `json:"lease_key,omitempty"`
	ProcessID  string      `json:"process_id"`
	Aborted    bool        `json:"aborted,omitempty"`
	Outcome    NodeOutcome `json:"outcome"`
	ErrMessage string      `json:"err_message,omitempty"`
}

// NodeResultReporter reports node completion back to the control plane.
type NodeResultReporter interface {
	ReportNodeOutcome(ctx context.Context, report NodeOutcomeReport) error
}

// MergeOutcomeReport delivers completed or failed merge candidate outcomes back to MergeActor.
type MergeOutcomeReport struct {
	MergeActorID    string               `json:"merge_actor_id,omitempty"`
	RequestID       string               `json:"request_id"`
	RunID           string               `json:"run_id"`
	MergeNodeAddr   string               `json:"merge_node_addr"`
	Epoch           uint64               `json:"epoch"`
	CandidateBranch string               `json:"candidate_branch"`
	LeaseID         string               `json:"lease_id"`
	LeaseKey        string               `json:"lease_key,omitempty"`
	ProcessID       string               `json:"process_id"`
	Aborted         bool                 `json:"aborted,omitempty"`
	Result          MergeCandidateResult `json:"result"`
	ErrMessage      string               `json:"err_message,omitempty"`
}

// MergeResultReporter reports merge candidate completion back to the control plane.
type MergeResultReporter interface {
	ReportCandidateResult(ctx context.Context, report MergeOutcomeReport) error
}

// StartNodeResponse acknowledges asynchronous acceptance of a node task.
type StartNodeResponse struct {
	Accepted       bool   `json:"accepted"`
	AlreadyRunning bool   `json:"already_running,omitempty"`
	ProcessID      string `json:"process_id"`
}

// AbortNodeRequest cancels an in-flight node execution identified by (RunID, NodeAddr, Epoch).
type AbortNodeRequest struct {
	RunID    string `json:"run_id"`
	NodeAddr string `json:"node_addr"`
	Epoch    uint64 `json:"epoch"`
}

// AbortNodeResponse reports whether an active task was found and cancelled.
type AbortNodeResponse struct {
	Aborted bool `json:"aborted"`
}

// PauseNodeRequest asks a running node task to hand in its work cooperatively.
type PauseNodeRequest struct {
	RunID    string `json:"run_id"`
	NodeAddr string `json:"node_addr"`
	Epoch    uint64 `json:"epoch"`
}

// PauseNodeResponse reports whether a live task for the exact epoch was found.
type PauseNodeResponse struct {
	Accepted bool `json:"accepted"`
}

// AbortMergeRequest cancels an in-flight merge candidate execution identified by RequestID.
type AbortMergeRequest struct {
	RequestID string `json:"request_id"`
}

// AbortMergeResponse reports whether an active merge task was found and cancelled.
type AbortMergeResponse struct {
	Aborted bool `json:"aborted"`
}

// RunMergeCandidateRequest is the control-plane dispatch payload for worker "run_merge_candidate".
type RunMergeCandidateRequest struct {
	ProcessID     string `json:"process_id,omitempty"`
	MergeActorID  string `json:"merge_actor_id,omitempty"`
	RequestID     string `json:"request_id"`
	LeaseID       string `json:"lease_id"`
	LeaseKey      string `json:"lease_key,omitempty"`
	RunID         string `json:"run_id"`
	MergeNodeAddr string `json:"merge_node_addr"`
	Epoch         uint64 `json:"epoch"`
	RepoURL       string `json:"repo_url"`
	// BasedSource carries the resolved upstream ref (ResolvedUpstream.Ref); the legacy HCL attribute was removed in 045.
	BasedSource     string `json:"based_source,omitempty"`
	BaseSHA         string `json:"base_sha,omitempty"`
	CandidateBranch string `json:"candidate_branch"`
	// CandidateCommitSHA is the exact published commit Merge must integrate.
	CandidateCommitSHA string `json:"candidate_commit_sha,omitempty"`
	// Strategy selects the integration strategy (rebase, merge, squash); empty normalizes to rebase.
	Strategy    string            `json:"strategy,omitempty"`
	Auth        gitpkg.AuthConfig `json:"auth,omitempty"`
	ResolvedEnv map[string]string `json:"resolved_env,omitempty"`
	// SecretKeys marks which ResolvedEnv entries are credentials (slice 068 redaction).
	SecretKeys  []string                   `json:"secret_keys,omitempty"`
	Sandbox     sandboxspec.SandboxConfig  `json:"sandbox"`
	Gatekeepers []nibspec.GatekeeperConfig `json:"gatekeepers,omitempty"`
	// AllocatedDevices carries the accelerator devices leased for this merge execution so merge
	// gatekeeper containers emit the same per-device CDI flags as the node container (slice 065).
	AllocatedDevices []sandboxspec.AllocatedDevice `json:"allocated_devices,omitempty"`
	PlanBlobKey      string                        `json:"plan_blob_key,omitempty"`
	PlanSHA256       string                        `json:"plan_sha256,omitempty"`
	BundlePath       string                        `json:"bundle_path,omitempty"`
	ImportsDir       string                        `json:"imports_dir,omitempty"`
	// PresignedGetURLs maps blob keys to short-lived read URLs minted by the merge actor
	// when its blob store supports presigning; workers consume them in slice 070.
	PresignedGetURLs map[string]string `json:"presigned_get_urls,omitempty"`
}

// RunMergeCandidateResponse acknowledges asynchronous acceptance of a merge candidate execution.
type RunMergeCandidateResponse struct {
	Accepted       bool   `json:"accepted"`
	AlreadyRunning bool   `json:"already_running,omitempty"`
	ProcessID      string `json:"process_id"`
}

// CleanupRunRequest requests removal of a run's worker-local extracted bundle directory.
type CleanupRunRequest struct {
	RunID string `json:"run_id"`
}

// CleanupRunResponse reports whether the run's extracted bundle directory was removed or busy.
type CleanupRunResponse struct {
	Removed bool `json:"removed"`
	Busy    bool `json:"busy,omitempty"`
}

// LogEvent is the structured JSONL schema published to Dapr PubSub and archived to BlobStore.
type LogEvent struct {
	Timestamp  time.Time                  `json:"timestamp"`
	RunID      string                     `json:"run_id"`
	NodeAddr   string                     `json:"node_addr"`
	Epoch      uint64                     `json:"epoch"`
	ProcessID  string                     `json:"process_id"`
	EventID    string                     `json:"event_id,omitempty"`
	Kind       string                     `json:"kind"`
	ToolCallID string                     `json:"tool_call_id,omitempty"`
	ToolName   string                     `json:"tool_name,omitempty"`
	Text       string                     `json:"text,omitempty"`
	Error      string                     `json:"error,omitempty"`
	Usage      *harnessruntime.TokenUsage `json:"usage,omitempty"`
	// Host-only session attribution copied into both the sofa-events payload and the JSONL archive.
	SessionRole string `json:"session_role,omitempty"`
	Round       int    `json:"round,omitempty"`
	SessionID   string `json:"session_id,omitempty"`
	Model       string `json:"model,omitempty"`
}

// ExecuteActionResponse is the `execute_action` reply. It is a Dapr wire contract consumed by
// the actor run side, so the field names and JSON tags are frozen.
type ExecuteActionResponse struct {
	ProcessID    string `json:"process_id"`
	RunID        string `json:"run_id"`
	HostNodeAddr string `json:"host_node_addr,omitempty"`
	Epoch        uint64 `json:"epoch,omitempty"`
	StepIndex    int    `json:"step_index"`

	Accepted      bool            `json:"accepted"`
	Output        ActionWireValue `json:"output"`
	Attempts      int             `json:"attempts"`
	DurationNanos int64           `json:"duration_nanoseconds"`

	UpdatedURL    string `json:"updated_url,omitempty"`
	UpdatedBranch string `json:"updated_branch,omitempty"`
	UpdatedSHA    string `json:"updated_sha,omitempty"`
}

// PollTrapResponse carries one mapped poll outcome plus the fencing tokens echoed from the
// request, so the RunActor can drop stale replies without a second round trip.
type PollTrapResponse struct {
	ProcessID    string `json:"process_id"`
	RunID        string `json:"run_id"`
	HostNodeAddr string `json:"host_node_addr,omitempty"`
	Epoch        uint64 `json:"epoch,omitempty"`
	StepIndex    int    `json:"step_index"`

	Accepted bool            `json:"accepted"`
	State    string          `json:"state"`
	Output   ActionWireValue `json:"output"`

	Summary      string            `json:"summary,omitempty"`
	ReworkName   string            `json:"rework_name,omitempty"`
	ReworkOn     string            `json:"rework_on,omitempty"`
	LastObserved string            `json:"last_observed,omitempty"`
	Details      map[string]string `json:"details,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract

	UpdatedURL    string `json:"updated_url,omitempty"`
	UpdatedBranch string `json:"updated_branch,omitempty"`
	UpdatedSHA    string `json:"updated_sha,omitempty"`

	ExpectedHeadSHA  string `json:"expected_head_sha,omitempty"`
	ArmedAtUnixNano  int64  `json:"armed_at_unix_nano,omitempty"`
	PolledAtUnixNano int64  `json:"polled_at_unix_nano,omitempty"`
}

// LeaseLister is the optional capability ProcessRegistryActor exposes for reading the live slot
// leases. It is probed by type assertion so existing registry clients stay source-compatible.
type LeaseLister interface {
	ListProcesses(ctx context.Context, req *registry.ListProcessesReq) (*registry.ListProcessesResp, error)
}

// ListSlotLeases reads the live slot leases through client. It is the single implementation shared
// by every production registry adapter so the fail-closed check cannot drift between them.
func ListSlotLeases(ctx context.Context, client daprclient.Client, req *registry.ListProcessesReq) (*registry.ListProcessesResp, error) {
	if client == nil {
		return nil, errors.New("daemon: dapr client unavailable for ListProcesses")
	}
	stub := registry.NewClientStub(client)
	if stub.ListProcesses == nil {
		return nil, errors.New("daemon: registry actor stub has no ListProcesses implementation")
	}
	return stub.ListProcesses(ctx, req)
}

// NodeLogBlobKey builds a BlobStore-safe object key: runs/<run_id>/logs/<node_key>/e<epoch>.jsonl.
func NodeLogBlobKey(runID, nodeAddr string, epoch uint64) string {
	return fmt.Sprintf("runs/%s/logs/%s/e%d.jsonl",
		sanitizeLogSegment(runID, "run"),
		sanitizeLogNodeKey(nodeAddr),
		epoch,
	)
}

func sanitizeLogSegment(raw, fallback string) string {
	var b strings.Builder
	prevSep := false
	for _, r := range raw {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
			prevSep = false
			continue
		}
		if !prevSep && b.Len() > 0 {
			b.WriteByte('-')
			prevSep = true
		}
	}
	out := strings.Trim(b.String(), "-_")
	if out == "" {
		return fallback
	}
	return out
}

func sanitizeLogNodeKey(nodeAddr string) string {
	sum := sha256.Sum256([]byte(nodeAddr))
	shortHash := hex.EncodeToString(sum[:4])

	var b strings.Builder
	prevUnderscore := false
	for _, r := range nodeAddr {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' {
			b.WriteRune(r)
			prevUnderscore = false
			continue
		}
		if !prevUnderscore && b.Len() > 0 {
			b.WriteByte('_')
			prevUnderscore = true
		}
	}
	prefix := strings.Trim(b.String(), "_-")
	if prefix == "" {
		prefix = "node"
	}
	if len(prefix) > 64 {
		prefix = strings.TrimRight(prefix[:64], "_-")
		if prefix == "" {
			prefix = "node"
		}
	}
	return prefix + "_" + shortHash
}
