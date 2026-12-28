package server

import (
	"context"
	"errors"
	"time"

	"github.com/lonegunmanb/sofa/nib/client"
)

// StageDefinition is the wire definition of a task stage.
type StageDefinition = client.StageDefinition

// TaskCapabilities describes the features supported by a task kind.
type TaskCapabilities = client.TaskCapabilities

// TaskKindSchema is the wire schema for one task kind.
type TaskKindSchema = client.TaskKindSchema

// ExecutorSchema is the wire schema for an executor and its task kinds.
type ExecutorSchema = client.ExecutorSchema

// CatalogResponse is the wire response for GET /api/v1/catalog.
type CatalogResponse = client.CatalogResponse

var (
	// ErrInvalidSchema identifies a schema that fails validation.
	ErrInvalidSchema = errors.New("invalid executor schema")
	// ErrSchemaPayloadTooLarge identifies a schema that cannot fit in Dapr state.
	ErrSchemaPayloadTooLarge = errors.New("schema store payload too large")

	errSchemaStorePending = errors.New("schema store implementation pending")
)

// SchemaStoreConfig configures retention and the server clock.
type SchemaStoreConfig struct {
	MaxSchemas      int // Defaults to 256.
	MaxPayloadBytes int // Defaults to 3 MiB for Dapr.
	Clock           func() time.Time
}

// SchemaStore stores executor schemas keyed by (service, executor).
type SchemaStore interface {
	Put(ctx context.Context, schema client.ExecutorSchema) (client.ExecutorSchema, error)
	Get(ctx context.Context, service, executor string) (client.ExecutorSchema, bool, error)
	List(ctx context.Context) ([]client.ExecutorSchema, error)
	Close() error
}

// NewMemorySchemaStore constructs an in-memory schema store.
func NewMemorySchemaStore(SchemaStoreConfig) SchemaStore { return pendingSchemaStore{} }

// NewFileSchemaStore opens a local schema store.
func NewFileSchemaStore(string, SchemaStoreConfig) (SchemaStore, error) {
	return nil, errSchemaStorePending
}

// NewDaprSchemaStore constructs a Dapr-backed schema store.
func NewDaprSchemaStore(DaprStateClient, SchemaStoreConfig) SchemaStore { return pendingSchemaStore{} }

type pendingSchemaStore struct{}

func (pendingSchemaStore) Put(context.Context, client.ExecutorSchema) (client.ExecutorSchema, error) {
	return client.ExecutorSchema{}, errSchemaStorePending
}

func (pendingSchemaStore) Get(context.Context, string, string) (client.ExecutorSchema, bool, error) {
	return client.ExecutorSchema{}, false, errSchemaStorePending
}

func (pendingSchemaStore) List(context.Context) ([]client.ExecutorSchema, error) {
	return nil, errSchemaStorePending
}

func (pendingSchemaStore) Close() error { return nil }
