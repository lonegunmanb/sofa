package client

import (
	"context"
	"errors"
)

// PutSchema is the compile-only entry point for pending schema registration.
func (c *Client) PutSchema(_ context.Context, _ ExecutorSchema) (*ExecutorSchema, error) {
	return nil, errors.ErrUnsupported
}

// GetCatalog is the compile-only entry point for the pending schema catalog.
func (c *Client) GetCatalog(_ context.Context, _, _ string) (*CatalogResponse, error) {
	return nil, errors.ErrUnsupported
}
