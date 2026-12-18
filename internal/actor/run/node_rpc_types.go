package run

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	gitcore "github.com/lonegunmanb/sofa/internal/git"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	spec "github.com/lonegunmanb/sofa/internal/spec"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
)

// EventsTopic is the Dapr PubSub topic carrying structured worker node log events.
const EventsTopic = "sofa-events"

// NodeOutcomeReport delivers completed or failed node execution outcomes back to NodeActor.
type NodeOutcomeReport struct {
	RunID      string             `json:"run_id"`
	NodeAddr   string             `json:"node_addr"`
	Epoch      uint64             `json:"epoch"`
	LeaseID    string             `json:"lease_id"`
	LeaseKey   string             `json:"lease_key,omitempty"`
	ProcessID  string             `json:"process_id"`
	Aborted    bool               `json:"aborted,omitempty"`
	Outcome    runner.NodeOutcome `json:"outcome"`
	ErrMessage string             `json:"err_message,omitempty"`
}

// NodeResultReporter reports node completion back to the control plane.
type NodeResultReporter interface {
	ReportNodeOutcome(ctx context.Context, report NodeOutcomeReport) error
}

// MergeOutcomeReport delivers completed or failed merge candidate outcomes back to MergeActor.
type MergeOutcomeReport struct {
	MergeActorID    string                      `json:"merge_actor_id,omitempty"`
	RequestID       string                      `json:"request_id"`
	RunID           string                      `json:"run_id"`
	MergeNodeAddr   string                      `json:"merge_node_addr"`
	Epoch           uint64                      `json:"epoch"`
	CandidateBranch string                      `json:"candidate_branch"`
	LeaseID         string                      `json:"lease_id"`
	LeaseKey        string                      `json:"lease_key,omitempty"`
	ProcessID       string                      `json:"process_id"`
	Aborted         bool                        `json:"aborted,omitempty"`
	Result          runner.MergeCandidateResult `json:"result"`
	ErrMessage      string                      `json:"err_message,omitempty"`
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

// RunMergeCandidateRequest is the control-plane dispatch payload for worker run_merge_candidate.
type RunMergeCandidateRequest struct {
	ProcessID          string                        `json:"process_id,omitempty"`
	MergeActorID       string                        `json:"merge_actor_id,omitempty"`
	RequestID          string                        `json:"request_id"`
	LeaseID            string                        `json:"lease_id"`
	LeaseKey           string                        `json:"lease_key,omitempty"`
	RunID              string                        `json:"run_id"`
	MergeNodeAddr      string                        `json:"merge_node_addr"`
	Epoch              uint64                        `json:"epoch"`
	RepoURL            string                        `json:"repo_url"`
	BasedSource        string                        `json:"based_source,omitempty"`
	BaseSHA            string                        `json:"base_sha,omitempty"`
	CandidateBranch    string                        `json:"candidate_branch"`
	CandidateCommitSHA string                        `json:"candidate_commit_sha,omitempty"`
	Strategy           string                        `json:"strategy,omitempty"`
	Auth               gitcore.AuthConfig            `json:"auth,omitempty"`
	ResolvedEnv        map[string]string             `json:"resolved_env,omitempty"`
	SecretKeys         []string                      `json:"secret_keys,omitempty"`
	Sandbox            sandboxspec.SandboxConfig     `json:"sandbox"`
	Gatekeepers        []spec.GatekeeperConfig       `json:"gatekeepers,omitempty"`
	AllocatedDevices   []sandboxspec.AllocatedDevice `json:"allocated_devices,omitempty"`
	PlanBlobKey        string                        `json:"plan_blob_key,omitempty"`
	PlanSHA256         string                        `json:"plan_sha256,omitempty"`
	BundlePath         string                        `json:"bundle_path,omitempty"`
	ImportsDir         string                        `json:"imports_dir,omitempty"`
	PresignedGetURLs   map[string]string             `json:"presigned_get_urls,omitempty"`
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

// ExecuteActionRequest is the worker action RPC payload.
type ExecuteActionRequest = runner.ExecuteActionRequest

// ExecuteActionResponse returns the scrubbed result of a worker action execution.
type ExecuteActionResponse struct {
	ProcessID     string                 `json:"process_id"`
	RunID         string                 `json:"run_id"`
	HostNodeAddr  string                 `json:"host_node_addr,omitempty"`
	Epoch         uint64                 `json:"epoch,omitempty"`
	StepIndex     int                    `json:"step_index"`
	Accepted      bool                   `json:"accepted"`
	Output        runner.ActionWireValue `json:"output"`
	Attempts      int                    `json:"attempts"`
	DurationNanos int64                  `json:"duration_nanoseconds"`
	UpdatedURL    string                 `json:"updated_url,omitempty"`
	UpdatedBranch string                 `json:"updated_branch,omitempty"`
	UpdatedSHA    string                 `json:"updated_sha,omitempty"`
}

// PollTrapRequest is the worker polling-trap RPC payload.
type PollTrapRequest = runner.PollTrapRequest

// PollTrapResponse carries one mapped poll outcome plus fencing tokens echoed from the request.
type PollTrapResponse struct {
	ProcessID        string                 `json:"process_id"`
	RunID            string                 `json:"run_id"`
	HostNodeAddr     string                 `json:"host_node_addr,omitempty"`
	Epoch            uint64                 `json:"epoch,omitempty"`
	StepIndex        int                    `json:"step_index"`
	Accepted         bool                   `json:"accepted"`
	State            string                 `json:"state"`
	Output           runner.ActionWireValue `json:"output"`
	Summary          string                 `json:"summary,omitempty"`
	ReworkName       string                 `json:"rework_name,omitempty"`
	ReworkOn         string                 `json:"rework_on,omitempty"`
	LastObserved     string                 `json:"last_observed,omitempty"`
	Details          map[string]string      `json:"details,omitempty"`
	UpdatedURL       string                 `json:"updated_url,omitempty"`
	UpdatedBranch    string                 `json:"updated_branch,omitempty"`
	UpdatedSHA       string                 `json:"updated_sha,omitempty"`
	ExpectedHeadSHA  string                 `json:"expected_head_sha,omitempty"`
	ArmedAtUnixNano  int64                  `json:"armed_at_unix_nano,omitempty"`
	PolledAtUnixNano int64                  `json:"polled_at_unix_nano,omitempty"`
}

// LogEvent is the structured JSONL schema published to Dapr PubSub and archived to BlobStore.
type LogEvent struct {
	Timestamp   time.Time                  `json:"timestamp"`
	RunID       string                     `json:"run_id"`
	NodeAddr    string                     `json:"node_addr"`
	Epoch       uint64                     `json:"epoch"`
	ProcessID   string                     `json:"process_id"`
	EventID     string                     `json:"event_id,omitempty"`
	Kind        string                     `json:"kind"`
	ToolCallID  string                     `json:"tool_call_id,omitempty"`
	ToolName    string                     `json:"tool_name,omitempty"`
	Text        string                     `json:"text,omitempty"`
	Error       string                     `json:"error,omitempty"`
	Usage       *harnessruntime.TokenUsage `json:"usage,omitempty"`
	SessionRole string                     `json:"session_role,omitempty"`
	Round       int                        `json:"round,omitempty"`
	SessionID   string                     `json:"session_id,omitempty"`
	Model       string                     `json:"model,omitempty"`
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
