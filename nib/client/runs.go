package client

import (
	"context"
	"errors"
)

var errRunsPending = errors.New("run API pending implementation")

// UpsertRun creates or updates a run.
func (c *Client) UpsertRun(context.Context, UpsertRunRequest) (*RunRecord, error) {
	return nil, errRunsPending
}

// ListRuns lists run summaries matching the filter.
func (c *Client) ListRuns(context.Context, RunFilter) (*ListRunsResponse, error) {
	return nil, errRunsPending
}

// GetRun reads one run summary.
func (c *Client) GetRun(context.Context, string) (*RunSummary, error) {
	return nil, errRunsPending
}

// GetRunTopology reads the run and its task graph.
func (c *Client) GetRunTopology(context.Context, string) (*RunTopologyResponse, error) {
	return nil, errRunsPending
}
