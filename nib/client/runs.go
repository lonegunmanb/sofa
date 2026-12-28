package client

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

type upsertRunWire struct {
	RunID        string          `json:"run_id"`
	Namespace    string          `json:"namespace"`
	Service      string          `json:"service,omitempty"`
	RunKind      string          `json:"run_kind,omitempty"`
	DisplayName  string          `json:"display_name,omitempty"`
	Labels       json.RawMessage `json:"labels,omitempty"`
	PlannedNodes json.RawMessage `json:"planned_nodes,omitempty"`
}

func newUpsertRunWire(req UpsertRunRequest) (upsertRunWire, error) {
	wire := upsertRunWire{
		RunID:       req.RunID,
		Namespace:   req.Namespace,
		Service:     req.Service,
		RunKind:     req.RunKind,
		DisplayName: req.DisplayName,
	}
	if req.Labels != nil {
		raw, err := json.Marshal(req.Labels)
		if err != nil {
			return upsertRunWire{}, err
		}
		wire.Labels = raw
	}
	if req.PlannedNodes != nil {
		raw, err := json.Marshal(req.PlannedNodes)
		if err != nil {
			return upsertRunWire{}, err
		}
		wire.PlannedNodes = raw
	}
	return wire, nil
}

// UpsertRun creates or updates a run.
func (c *Client) UpsertRun(ctx context.Context, req UpsertRunRequest) (*RunRecord, error) {
	wire, err := newUpsertRunWire(req)
	if err != nil {
		return nil, err
	}
	var resp RunRecord
	if err := c.doJSON(ctx, http.MethodPost, "/api/v1/runs", &wire, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// ListRuns lists run summaries matching the filter.
func (c *Client) ListRuns(ctx context.Context, filter RunFilter) (*ListRunsResponse, error) {
	path := "/api/v1/runs"
	if query := encodeRunFilter(filter); query != "" {
		path += "?" + query
	}
	var resp ListRunsResponse
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func encodeRunFilter(filter RunFilter) string {
	values := url.Values{}
	addRunFilter(values, "namespace", filter.Namespace)
	addRunFilter(values, "service", filter.Service)
	addRunFilter(values, "run_kind", filter.RunKind)
	addRunFilter(values, "status", filter.Status)
	if filter.Limit != 0 {
		values.Set("limit", strconv.Itoa(filter.Limit))
	}
	return values.Encode()
}

func addRunFilter(values url.Values, key, value string) {
	value = strings.TrimSpace(value)
	if value != "" {
		values.Set(key, value)
	}
}

// GetRun reads one run summary.
func (c *Client) GetRun(ctx context.Context, runID string) (*RunSummary, error) {
	var resp RunSummary
	path := "/api/v1/runs/" + url.PathEscape(runID)
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// GetRunTopology reads the run and its task graph.
func (c *Client) GetRunTopology(ctx context.Context, runID string) (*RunTopologyResponse, error) {
	var resp RunTopologyResponse
	path := "/api/v1/runs/" + url.PathEscape(runID) + "/topology"
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}
