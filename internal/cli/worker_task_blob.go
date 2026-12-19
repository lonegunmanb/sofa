package cli

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/blob/presigned"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
)

const (
	envTaskBlobServerAddr = "SOFA_SERVER_ADDR"
	envTaskBlobAPIToken   = "SOFA_API_TOKEN"
)

// presignBlobClient is the control-plane boundary that mints short-lived object
// capabilities for a single task shard.
type presignBlobClient interface {
	PresignBlob(ctx context.Context, req nibclient.PresignBlobRequest) (*nibclient.PresignBlobResponse, error)
}

// newEnvTaskBlobStoreResolver builds a per-task blob store resolver from the
// control-plane API environment. A missing server address leaves archival
// disabled (zero-credential mode without a reachable control plane).
func newEnvTaskBlobStoreResolver(lookup func(string) (string, bool)) func(context.Context, string, string, uint64) (blob.Store, error) {
	if lookup == nil {
		lookup = func(string) (string, bool) { return "", false }
	}
	return func(_ context.Context, runID, nodeAddr string, epoch uint64) (blob.Store, error) {
		addr := strings.TrimSpace(envOrDefault(lookup, envTaskBlobServerAddr, ""))
		if addr == "" {
			return nil, nil
		}
		client := nibclient.New(addr, strings.TrimSpace(envOrDefault(lookup, envTaskBlobAPIToken, "")))
		return newTaskScopedPresignedStore(client, runID, nodeAddr, epoch)
	}
}

func newTaskBlobStoreResolver(client presignBlobClient) func(context.Context, string, string, uint64) (blob.Store, error) {
	return func(_ context.Context, runID, nodeAddr string, epoch uint64) (blob.Store, error) {
		if client == nil {
			return nil, nil
		}
		return newTaskScopedPresignedStore(client, runID, nodeAddr, epoch)
	}
}

func newTaskScopedPresignedStore(client presignBlobClient, runID, nodeAddr string, epoch uint64) (blob.Store, error) {
	if client == nil {
		return nil, nil
	}
	if strings.TrimSpace(runID) == "" || strings.TrimSpace(nodeAddr) == "" || epoch == 0 {
		return nil, errors.New("task blob scope requires run_id, node_addr and a non-zero epoch")
	}
	minter := &taskScopedBlobMinter{
		client:     client,
		runID:      runID,
		nodeAddr:   nodeAddr,
		epoch:      epoch,
		nodeLogKey: runner.NodeLogBlobKey(runID, nodeAddr, epoch),
	}
	return presigned.New(presigned.Options{Minter: minter, PutMinter: minter})
}

type taskScopedBlobMinter struct {
	client     presignBlobClient
	runID      string
	nodeAddr   string
	epoch      uint64
	nodeLogKey string
}

func (m *taskScopedBlobMinter) authorize(key string) error {
	if err := blob.ValidateKey(key); err != nil {
		return err
	}
	if key == m.nodeLogKey {
		return nil
	}
	return fmt.Errorf("task blob key %q is not authorized for (%s, %s, epoch %d)", key, m.runID, m.nodeAddr, m.epoch)
}

func (m *taskScopedBlobMinter) MintGetURL(ctx context.Context, key string) (blob.PresignedURL, error) {
	return m.presign(ctx, key, http.MethodGet, "", 0)
}

func (m *taskScopedBlobMinter) MintHeadURL(ctx context.Context, key string) (blob.PresignedURL, error) {
	return m.presign(ctx, key, http.MethodHead, "", 0)
}

func (m *taskScopedBlobMinter) MintPutURL(ctx context.Context, key, sha256Hex string, sizeBytes int64) (blob.PresignedURL, error) {
	return m.presign(ctx, key, http.MethodPut, sha256Hex, sizeBytes)
}

func (m *taskScopedBlobMinter) presign(ctx context.Context, key, method, sha256Hex string, sizeBytes int64) (blob.PresignedURL, error) {
	if err := m.authorize(key); err != nil {
		return blob.PresignedURL{}, err
	}
	resp, err := m.client.PresignBlob(ctx, nibclient.PresignBlobRequest{
		Key:       key,
		Method:    method,
		SHA256:    sha256Hex,
		SizeBytes: sizeBytes,
	})
	if err != nil {
		return blob.PresignedURL{}, err
	}
	if resp == nil || strings.TrimSpace(resp.URL) == "" {
		return blob.PresignedURL{}, fmt.Errorf("control plane returned an empty presigned URL for %q", key)
	}
	return blob.PresignedURL{
		URL:       resp.URL,
		Method:    resp.Method,
		ExpiresAt: resp.ExpiresAt,
		Headers:   resp.Headers,
	}, nil
}
