package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"strings"

	daprclient "github.com/dapr/go-sdk/client"
)

// Sidecar service invocation method names served by the worker daemon.
const (
	SidecarAskMethod   = "sidecar_ask"
	SidecarGetMethod   = "sidecar_get"
	SidecarResetMethod = "sidecar_reset"
)

// SidecarRPCError is a sidecar business rejection returned inside the response envelope. The RPC
// itself succeeded; the control plane maps Code onto its HTTP status.
type SidecarRPCError struct {
	Code    string
	Message string
}

func (e *SidecarRPCError) Error() string {
	if e == nil {
		return ""
	}
	if e.Message == "" {
		return fmt.Sprintf("worker daemon: sidecar request rejected: %s", e.Code)
	}
	return fmt.Sprintf("worker daemon: sidecar request rejected: %s: %s", e.Code, e.Message)
}

// InvokeSidecarAsk asks the worker daemon that owns the node for one new sidecar turn.
func InvokeSidecarAsk(ctx context.Context, c daprclient.Client, appID string, req SidecarAskRequest) (SidecarAskResponse, error) {
	var resp SidecarAskResponse
	if err := invokeSidecarRPC(ctx, c, appID, SidecarAskMethod, req, &resp); err != nil {
		return SidecarAskResponse{}, err
	}
	if resp.ErrorCode != "" {
		return resp, &SidecarRPCError{Code: resp.ErrorCode, Message: resp.Error}
	}
	return resp, nil
}

// InvokeSidecarGet reads the sidecar projection of one node execution.
func InvokeSidecarGet(ctx context.Context, c daprclient.Client, appID string, req SidecarGetRequest) (SidecarGetResponse, error) {
	var resp SidecarGetResponse
	if err := invokeSidecarRPC(ctx, c, appID, SidecarGetMethod, req, &resp); err != nil {
		return SidecarGetResponse{}, err
	}
	if resp.ErrorCode != "" {
		return resp, &SidecarRPCError{Code: resp.ErrorCode, Message: resp.Error}
	}
	return resp, nil
}

// InvokeSidecarReset tears the node's live sidecar session down.
func InvokeSidecarReset(ctx context.Context, c daprclient.Client, appID string, req SidecarResetRequest) (SidecarResetResponse, error) {
	var resp SidecarResetResponse
	if err := invokeSidecarRPC(ctx, c, appID, SidecarResetMethod, req, &resp); err != nil {
		return SidecarResetResponse{}, err
	}
	if resp.ErrorCode != "" {
		return resp, &SidecarRPCError{Code: resp.ErrorCode, Message: resp.Error}
	}
	return resp, nil
}

// invokeSidecarRPC performs one Dapr service invocation and decodes its JSON response. Transport
// failures are returned untouched so callers can distinguish them from business rejections.
func invokeSidecarRPC(ctx context.Context, c daprclient.Client, appID, method string, req, out any) error {
	if c == nil {
		return errors.New("worker daemon: dapr client is not configured")
	}
	if strings.TrimSpace(appID) == "" {
		return errors.New("worker daemon: sidecar invocation requires a target app id")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	payload, err := json.Marshal(req)
	if err != nil {
		return fmt.Errorf("worker daemon: encode %s request: %w", method, err)
	}
	data, err := c.InvokeMethodWithContent(ctx, appID, method, "POST", &daprclient.DataContent{
		Data:        payload,
		ContentType: "application/json",
	})
	if err != nil {
		return err
	}
	if len(data) == 0 {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("worker daemon: decode %s response: %w", method, err)
	}
	return nil
}
