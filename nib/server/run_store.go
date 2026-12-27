package server

import (
	"context"
	"errors"
	"time"

	"github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
)

// RunStoreConfig controls retention and supplies a clock for timestamps.
type RunStoreConfig struct {
	MaxRuns         int
	MaxPayloadBytes int
	Clock           func() time.Time
}

var (
	ErrRunNamespaceConflict = errors.New("run namespace conflict")
	ErrInvalidRunRecord     = errors.New("invalid run record")
	ErrRunPayloadTooLarge   = errors.New("run payload too large")
)

// RunStore persists run metadata and task membership.
type RunStore interface {
	Upsert(ctx context.Context, req client.UpsertRunRequest, replacePlanned bool) (client.RunRecord, error)
	AttachTasks(ctx context.Context, runRef model.RunRef, namespace string, taskIDs []string) (client.RunRecord, error)
	Get(ctx context.Context, runID string) (client.RunRecord, bool, error)
	List(ctx context.Context) ([]client.RunRecord, error)
	Close() error
}

// NewMemoryRunStore constructs an in-memory run store.
func NewMemoryRunStore(_ RunStoreConfig) RunStore { return nil } // TODO: implement in Slice 294a.

// NewFileRunStore opens a file-backed run store.
func NewFileRunStore(_ string, _ RunStoreConfig) (RunStore, error) { return nil, nil } // TODO: implement in Slice 294a.

// NewDaprRunStore constructs a Dapr-backed run store.
func NewDaprRunStore(_ DaprStateClient, _ RunStoreConfig) RunStore { return nil } // TODO: implement in Slice 294a.
