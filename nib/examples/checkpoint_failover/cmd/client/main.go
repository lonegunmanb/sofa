// Command client is the standalone Go example client for the nib checkpoint
// failover milestone. It submits a nib.demo.v1 task and exits immediately, and
// can later query the terminal receipt, verify every artifact through presigned
// capability URLs, and acknowledge the terminal receipt.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/client"
	checkpointfailover "github.com/lonegunmanb/sofa/nib/examples/checkpoint_failover"
	"github.com/lonegunmanb/sofa/nib/model"
)

const (
	defaultServer       = "http://127.0.0.1:8080"
	defaultOwnerID      = "checkpoint-failover-demo"
	defaultTotalSteps   = 8
	defaultStepDelayMS  = 250
	maxArtifactReadSize = 8 << 20
	commandTimeout      = 30 * time.Second
)

type submitFlags struct {
	server      string
	token       string
	ownerID     string
	generation  uint64
	totalSteps  int
	stepDelayMS int
}

type queryFlags struct {
	server          string
	token           string
	taskID          string
	generation      uint64
	ack             bool
	verifyArtifacts bool
}

type submitOutput struct {
	Accepted   bool             `json:"accepted"`
	TaskID     string           `json:"task_id"`
	Generation uint64           `json:"generation"`
	Status     model.TaskStatus `json:"status"`
	Reason     string           `json:"reason,omitempty"`
}

type verifiedArtifact struct {
	Name      string          `json:"name"`
	BlobKey   string          `json:"blob_key"`
	Digest    string          `json:"digest"`
	SizeBytes int64           `json:"size_bytes"`
	Content   json.RawMessage `json:"content,omitempty"`
	Text      string          `json:"text,omitempty"`
}

type queryOutput struct {
	Found         bool                  `json:"found"`
	TaskID        string                `json:"task_id"`
	Generation    uint64                `json:"generation"`
	Status        model.TaskStatus      `json:"status"`
	Attempt       uint64                `json:"attempt"`
	CheckpointSeq uint64                `json:"checkpoint_seq"`
	Terminal      *task.TerminalReceipt `json:"terminal"`
	AckedAt       *time.Time            `json:"acked_at,omitempty"`
	Artifacts     []verifiedArtifact    `json:"artifacts"`
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "checkpoint-client: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: client <submit|query> [flags]")
	}
	switch args[0] {
	case "submit":
		return runSubmit(args[1:])
	case "query":
		return runQuery(args[1:])
	default:
		return fmt.Errorf("unknown subcommand %q (want submit or query)", args[0])
	}
}

func runSubmit(args []string) error {
	var flags submitFlags
	fs := flag.NewFlagSet("submit", flag.ContinueOnError)
	fs.StringVar(&flags.server, "server", defaultServer, "nib server base URL")
	fs.StringVar(&flags.token, "token", "", "nib API bearer token")
	fs.StringVar(&flags.ownerID, "owner-id", defaultOwnerID, "deterministic task owner id")
	fs.Uint64Var(&flags.generation, "generation", 1, "task generation")
	fs.IntVar(&flags.totalSteps, "total-steps", defaultTotalSteps, "total computation steps")
	fs.IntVar(&flags.stepDelayMS, "step-delay-ms", defaultStepDelayMS, "delay between steps in milliseconds")
	if err := fs.Parse(args); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), commandTimeout)
	defer cancel()
	spec, err := buildTaskSpec(flags)
	if err != nil {
		return err
	}
	sdk := client.New(flags.server, flags.token)
	resp, err := sdk.SubmitTask(ctx, spec, client.SubmitTaskOptions{})
	if err != nil {
		return fmt.Errorf("submit task: %w", err)
	}
	out := submitOutput{
		Accepted:   resp.Accepted,
		TaskID:     resp.TaskID,
		Generation: resp.Generation,
		Status:     resp.Status,
		Reason:     resp.Reason,
	}
	if err := writeJSON(out); err != nil {
		return err
	}
	if !resp.Accepted {
		return fmt.Errorf("task submission rejected: %s", resp.Reason)
	}
	return nil
}

func buildTaskSpec(flags submitFlags) (model.TaskSpec, error) {
	if strings.TrimSpace(flags.ownerID) == "" {
		return model.TaskSpec{}, errors.New("owner-id is required")
	}
	if flags.totalSteps <= 0 {
		return model.TaskSpec{}, fmt.Errorf("total-steps must be positive, got %d", flags.totalSteps)
	}
	if flags.stepDelayMS < 0 {
		return model.TaskSpec{}, fmt.Errorf("step-delay-ms must not be negative, got %d", flags.stepDelayMS)
	}
	payload, err := json.Marshal(checkpointfailover.Payload{
		TotalSteps:  flags.totalSteps,
		StepDelayMS: flags.stepDelayMS,
	})
	if err != nil {
		return model.TaskSpec{}, fmt.Errorf("encode payload: %w", err)
	}
	owner := model.OwnerRef{Namespace: "nib", Kind: "demo", ID: flags.ownerID}
	return model.TaskSpec{
		TaskID:     model.TaskID(owner, flags.generation),
		Owner:      owner,
		Executor:   checkpointfailover.DemoExecutorName,
		Generation: flags.generation,
		Resources: model.ResourceRequest{
			MilliCPU:    10,
			MemoryBytes: 1 << 20,
		},
		Payload: payload,
	}, nil
}

func runQuery(args []string) error {
	var flags queryFlags
	fs := flag.NewFlagSet("query", flag.ContinueOnError)
	fs.StringVar(&flags.server, "server", defaultServer, "nib server base URL")
	fs.StringVar(&flags.token, "token", "", "nib API bearer token")
	fs.StringVar(&flags.taskID, "task-id", "", "task id to query")
	fs.Uint64Var(&flags.generation, "generation", 1, "task generation")
	fs.BoolVar(&flags.ack, "ack", false, "send AckTaskTerminal after verification")
	fs.BoolVar(&flags.verifyArtifacts, "verify-artifacts", true, "download and verify terminal artifacts")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(flags.taskID) == "" {
		return errors.New("task-id is required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), commandTimeout)
	defer cancel()
	sdk := client.New(flags.server, flags.token)
	resp, err := sdk.GetTask(ctx, flags.taskID, flags.generation)
	if err != nil {
		return fmt.Errorf("get task: %w", err)
	}
	if !resp.Found || resp.Terminal == nil || !resp.Terminal.Status.IsTerminal() {
		return fmt.Errorf("task %s has no terminal receipt (found=%v status=%s)", flags.taskID, resp.Found, resp.Status)
	}
	artifacts, err := verifyTerminalArtifacts(ctx, sdk, resp.Terminal.ArtifactRefs, flags.verifyArtifacts)
	if err != nil {
		return err
	}
	if flags.ack {
		resp, err = acknowledge(ctx, sdk, flags)
		if err != nil {
			return err
		}
	}
	out := queryOutput{
		Found:         resp.Found,
		TaskID:        flags.taskID,
		Generation:    flags.generation,
		Status:        resp.Status,
		Attempt:       resp.Attempt,
		CheckpointSeq: resp.CheckpointSeq,
		Terminal:      resp.Terminal,
		AckedAt:       resp.Terminal.AckedAt,
		Artifacts:     artifacts,
	}
	return writeJSON(out)
}

func acknowledge(ctx context.Context, sdk *client.Client, flags queryFlags) (*task.GetTaskResp, error) {
	ackResp, err := sdk.AckTaskTerminal(ctx, task.AckTaskTerminalReq{
		TaskID:     flags.taskID,
		Generation: flags.generation,
		AckedAt:    time.Now().UTC(),
	})
	if err != nil {
		return nil, fmt.Errorf("ack task terminal: %w", err)
	}
	if !ackResp.Accepted && !ackResp.Deduped {
		return nil, fmt.Errorf("ack task terminal rejected: %s", ackResp.Reason)
	}
	after, err := sdk.GetTask(ctx, flags.taskID, flags.generation)
	if err != nil {
		return nil, fmt.Errorf("re-read acknowledged task: %w", err)
	}
	if after.Terminal == nil || after.Terminal.AckedAt == nil {
		return nil, errors.New("ack task terminal did not populate Terminal.AckedAt")
	}
	return after, nil
}

func verifyTerminalArtifacts(ctx context.Context, sdk *client.Client, refs []model.ArtifactRef, enabled bool) ([]verifiedArtifact, error) {
	results := make([]verifiedArtifact, 0, len(refs))
	for _, ref := range refs {
		artifact := verifiedArtifact{
			Name:      ref.Name,
			BlobKey:   ref.BlobKey,
			Digest:    ref.Digest,
			SizeBytes: ref.SizeBytes,
		}
		if !enabled {
			results = append(results, artifact)
			continue
		}
		raw, err := downloadArtifact(ctx, sdk, ref)
		if err != nil {
			return nil, err
		}
		artifact = attachContent(artifact, raw)
		results = append(results, artifact)
	}
	return results, nil
}

func downloadArtifact(ctx context.Context, sdk *client.Client, ref model.ArtifactRef) ([]byte, error) {
	presign, err := sdk.PresignBlob(ctx, client.PresignBlobRequest{
		Key:    ref.BlobKey,
		Method: http.MethodGet,
		SHA256: ref.Digest,
	})
	if err != nil {
		return nil, fmt.Errorf("presign artifact %q: %w", ref.Name, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, presign.URL, nil)
	if err != nil {
		return nil, fmt.Errorf("build artifact %q request: %w", ref.Name, err)
	}
	httpClient := &http.Client{Timeout: commandTimeout}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("download artifact %q: %w", ref.Name, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("download artifact %q: unexpected HTTP status %d", ref.Name, resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxArtifactReadSize+1))
	if err != nil {
		return nil, fmt.Errorf("read artifact %q: %w", ref.Name, err)
	}
	if len(raw) > maxArtifactReadSize {
		return nil, fmt.Errorf("artifact %q exceeds %d bytes", ref.Name, maxArtifactReadSize)
	}
	if ref.SizeBytes > 0 && int64(len(raw)) != ref.SizeBytes {
		return nil, fmt.Errorf("artifact %q size %d does not match terminal reference %d", ref.Name, len(raw), ref.SizeBytes)
	}
	sum := sha256.Sum256(raw)
	digest := hex.EncodeToString(sum[:])
	if ref.Digest != "" && digest != ref.Digest {
		return nil, fmt.Errorf("artifact %q digest %s does not match terminal reference %s", ref.Name, digest, ref.Digest)
	}
	return raw, nil
}

func attachContent(artifact verifiedArtifact, raw []byte) verifiedArtifact {
	if json.Valid(raw) {
		artifact.Content = append(json.RawMessage(nil), raw...)
	} else {
		artifact.Text = string(raw)
	}
	return artifact
}

func writeJSON(value any) error {
	encoded, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("encode output: %w", err)
	}
	_, err = fmt.Fprintln(os.Stdout, string(encoded))
	if err != nil {
		return fmt.Errorf("write output: %w", err)
	}
	return nil
}
