package client

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// PutSchema creates or replaces an executor schema.
func (c *Client) PutSchema(ctx context.Context, schema ExecutorSchema) (*ExecutorSchema, error) {
	service := strings.TrimSpace(schema.Service)
	executor := strings.TrimSpace(schema.Executor)
	if service == "" {
		return nil, fmt.Errorf("nib client: PutSchema requires a non-empty service")
	}
	if executor == "" {
		return nil, fmt.Errorf("nib client: PutSchema requires a non-empty executor")
	}
	schema.Service = service
	schema.Executor = executor
	path := "/api/v1/schemas/" + url.PathEscape(service) + "/" + url.PathEscape(executor)
	var resp ExecutorSchema
	if err := c.doJSON(ctx, http.MethodPut, path, schema, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// GetCatalog lists executor schemas visible to the caller.
func (c *Client) GetCatalog(ctx context.Context, service, executor string) (*CatalogResponse, error) {
	query := url.Values{}
	if trimmed := strings.TrimSpace(service); trimmed != "" {
		query.Set("service", trimmed)
	}
	if trimmed := strings.TrimSpace(executor); trimmed != "" {
		query.Set("executor", trimmed)
	}
	path := "/api/v1/catalog"
	if encoded := query.Encode(); encoded != "" {
		path += "?" + encoded
	}
	var resp CatalogResponse
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}
