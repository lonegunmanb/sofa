package server_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/server"
)

func TestFileDecisionStorePersistsAllFieldsAcrossRestart(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "state", "nib-decisions.json")
	createdAt := time.Date(2026, 4, 15, 9, 30, 0, 0, time.UTC)
	answeredAt := createdAt.Add(5 * time.Minute)

	first, err := server.NewFileDecisionStore(path)
	require.NoError(t, err)

	pending := client.Decision{
		ID: "dec-pending-1",
		OwnerRef: model.OwnerRef{
			Namespace: "default",
			Kind:      "run",
			ID:        "run-120",
			SubID:     "worker.alpha",
		},
		TaskID:     "task-alpha",
		Generation: 7,
		Status:     server.DecisionStatusPending,
		Prompt:     "Select deployment strategy",
		Metadata:   json.RawMessage(`{"category":"approval","options":["canary","blue-green"]}`),
		CreatedAt:  createdAt,
	}
	answered := client.Decision{
		ID: "dec-answered-2",
		OwnerRef: model.OwnerRef{
			Namespace: "prod",
			Kind:      "run",
			ID:        "run-121",
			SubID:     "trap.gate",
		},
		TaskID:     "task-beta",
		Generation: 12,
		Status:     server.DecisionStatusAnswered,
		Prompt:     "Approve release?",
		Metadata:   json.RawMessage(`{"severity":"high"}`),
		Answer:     json.RawMessage(`{"choice":"approve","note":"LGTM"}`),
		CreatedAt:  createdAt.Add(time.Second),
		AnsweredAt: answeredAt,
	}

	require.NoError(t, first.Save(context.Background(), answered))
	require.NoError(t, first.Save(context.Background(), pending))

	// Reopen from disk in a fresh store instance.
	reopened, err := server.NewFileDecisionStore(path)
	require.NoError(t, err)

	gotPending, ok, err := reopened.Get(context.Background(), pending.ID)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, pending, gotPending)

	gotAnswered, ok, err := reopened.Get(context.Background(), answered.ID)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, answered, gotAnswered)

	list, err := reopened.List(context.Background())
	require.NoError(t, err)
	require.Len(t, list, 2)
	assert.Equal(t, pending.ID, list[0].ID)
	assert.Equal(t, answered.ID, list[1].ID)
}

func TestFileDecisionStoreHTTPRestartPersistenceAndAnswer(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "nib-decisions.json")
	createdAt := time.Date(2026, 4, 15, 10, 0, 0, 0, time.UTC)
	answeredAt := createdAt.Add(2 * time.Minute)

	// Instance 1: create pending decision bound to a WAITING_HUMAN task.
	store1, err := server.NewFileDecisionStoreWithClock(path, fixedClock(createdAt))
	require.NoError(t, err)
	srv1 := newTestServer(t, server.Config{
		Decisions: store1,
		Tasks:     &fakeTaskClient{},
		Clock:     fixedClock(createdAt),
	})

	createRec := doJSONRequest(t, srv1.PublicHandler(), http.MethodPost, "/api/v1/decisions", testAPIToken,
		client.CreateDecisionRequest{
			ID: "dec-restart-1",
			OwnerRef: model.OwnerRef{
				Namespace: "default",
				Kind:      "run",
				ID:        "run-restart",
				SubID:     "worker.a",
			},
			TaskID:     "task-waiting",
			Generation: 3,
			Prompt:     "Need human choice",
			Metadata:   json.RawMessage(`{"kind":"question"}`),
		}, nil)
	require.Equal(t, http.StatusOK, createRec.Code)

	// Instance 2: simulate server restart by reopening FileDecisionStore on the same path.
	store2, err := server.NewFileDecisionStoreWithClock(path, fixedClock(answeredAt))
	require.NoError(t, err)
	tasks2 := &fakeTaskClient{}
	srv2 := newTestServer(t, server.Config{
		Decisions: store2,
		Tasks:     tasks2,
		Clock:     fixedClock(answeredAt),
	})

	listRec := doJSONRequest(t, srv2.PublicHandler(), http.MethodGet, "/api/v1/decisions", testAPIToken, nil, nil)
	require.Equal(t, http.StatusOK, listRec.Code)
	listed := decodeResponse[client.ListDecisionsResponse](t, listRec)
	require.Len(t, listed.Decisions, 1)
	assert.Equal(t, "dec-restart-1", listed.Decisions[0].ID)
	assert.Equal(t, server.DecisionStatusPending, listed.Decisions[0].Status)
	assert.Equal(t, "task-waiting", listed.Decisions[0].TaskID)
	assert.Equal(t, uint64(3), listed.Decisions[0].Generation)

	answerPayload := json.RawMessage(`{"selected":"proceed"}`)
	answerRec := doJSONRequest(t, srv2.PublicHandler(), http.MethodPost, "/api/v1/decisions/dec-restart-1/answer", testAPIToken,
		client.AnswerDecisionRequest{Answer: answerPayload}, nil)
	require.Equal(t, http.StatusOK, answerRec.Code)
	answered := decodeResponse[client.AnswerDecisionResponse](t, answerRec)
	assert.True(t, answered.Accepted)
	assert.Equal(t, server.DecisionStatusAnswered, answered.Decision.Status)
	assert.Equal(t, answerPayload, answered.Decision.Answer)
	assert.Equal(t, answeredAt, answered.Decision.AnsweredAt)
	require.Len(t, tasks2.decisions, 1)
	assert.Equal(t, "task-waiting", tasks2.decisions[0].TaskID)

	// Instance 3: answered state survives another restart, and idempotent re-answer still succeeds.
	store3, err := server.NewFileDecisionStore(path)
	require.NoError(t, err)
	got, ok, err := store3.Get(context.Background(), "dec-restart-1")
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, server.DecisionStatusAnswered, got.Status)
	assert.Equal(t, answerPayload, got.Answer)
	assert.Equal(t, answeredAt, got.AnsweredAt)

	srv3 := newTestServer(t, server.Config{
		Decisions: store3,
		Tasks:     &fakeTaskClient{},
		Clock:     fixedClock(answeredAt.Add(time.Minute)),
	})
	retryRec := doJSONRequest(t, srv3.PublicHandler(), http.MethodPost, "/api/v1/decisions/dec-restart-1/answer", testAPIToken,
		client.AnswerDecisionRequest{Answer: answerPayload}, nil)
	require.Equal(t, http.StatusOK, retryRec.Code)
}

func TestFileDecisionStoreConcurrentAccess(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "concurrent-decisions.json")
	store, err := server.NewFileDecisionStore(path)
	require.NoError(t, err)

	const workers = 8
	const perWorker = 10
	var wg sync.WaitGroup
	errCh := make(chan error, workers*perWorker*3)

	for w := range workers {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			for i := range perWorker {
				id := fmt.Sprintf("dec-%02d-%02d", workerID, i)
				if err := store.Save(context.Background(), client.Decision{
					ID:     id,
					Status: server.DecisionStatusPending,
					Prompt: "prompt " + id,
				}); err != nil {
					errCh <- err
					return
				}
				if _, ok, err := store.Get(context.Background(), id); err != nil || !ok {
					errCh <- fmt.Errorf("get %s: ok=%v err=%w", id, ok, err)
					return
				}
				if _, err := store.List(context.Background()); err != nil {
					errCh <- err
					return
				}
			}
		}(w)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		require.NoError(t, err)
	}

	reopened, err := server.NewFileDecisionStore(path)
	require.NoError(t, err)
	all, err := reopened.List(context.Background())
	require.NoError(t, err)
	assert.Len(t, all, workers*perWorker)
}

func TestFileDecisionStore_Adversarial(t *testing.T) {
	t.Parallel()

	t.Run("empty path fails closed", func(t *testing.T) {
		t.Parallel()
		_, err := server.NewFileDecisionStore("   ")
		require.Error(t, err)
	})

	t.Run("missing file starts empty", func(t *testing.T) {
		t.Parallel()
		store, err := server.NewFileDecisionStore(filepath.Join(t.TempDir(), "does-not-exist.json"))
		require.NoError(t, err)
		items, err := store.List(context.Background())
		require.NoError(t, err)
		assert.Empty(t, items)
		_, ok, err := store.Get(context.Background(), "missing")
		require.NoError(t, err)
		assert.False(t, ok)
	})

	t.Run("whitespace-only file starts empty", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "empty.json")
		require.NoError(t, os.WriteFile(path, []byte(" \n\t "), 0o600))
		store, err := server.NewFileDecisionStore(path)
		require.NoError(t, err)
		items, err := store.List(context.Background())
		require.NoError(t, err)
		assert.Empty(t, items)
	})

	t.Run("corrupt json fails closed", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "corrupt.json")
		require.NoError(t, os.WriteFile(path, []byte("{not-json"), 0o600))
		_, err := server.NewFileDecisionStore(path)
		require.Error(t, err)
	})

	t.Run("unsupported version fails closed", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "future.json")
		require.NoError(t, os.WriteFile(path, []byte(`{"version":99,"decisions":[]}`), 0o600))
		_, err := server.NewFileDecisionStore(path)
		require.Error(t, err)
	})

	t.Run("empty id rejected on load and save", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "bad-id.json")
		require.NoError(t, os.WriteFile(path, []byte(`{"version":1,"decisions":[{"id":""}]}`), 0o600))
		_, err := server.NewFileDecisionStore(path)
		require.Error(t, err)

		goodPath := filepath.Join(t.TempDir(), "good.json")
		store, err := server.NewFileDecisionStore(goodPath)
		require.NoError(t, err)
		require.Error(t, store.Save(context.Background(), client.Decision{ID: "  "}))
	})

	t.Run("defensive copy prevents caller mutation", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "copy.json")
		store, err := server.NewFileDecisionStore(path)
		require.NoError(t, err)
		meta := json.RawMessage(`{"k":"v"}`)
		ans := json.RawMessage(`{"a":"b"}`)
		require.NoError(t, store.Save(context.Background(), client.Decision{
			ID:       "dec-copy",
			Status:   server.DecisionStatusAnswered,
			Metadata: meta,
			Answer:   ans,
		}))
		meta[2] = 'X'
		ans[2] = 'Y'

		got, ok, err := store.Get(context.Background(), "dec-copy")
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, json.RawMessage(`{"k":"v"}`), got.Metadata)
		assert.Equal(t, json.RawMessage(`{"a":"b"}`), got.Answer)

		got.Metadata[2] = 'Z'
		got2, ok, err := store.Get(context.Background(), "dec-copy")
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, json.RawMessage(`{"k":"v"}`), got2.Metadata)
	})

	t.Run("cancelled context rejected", func(t *testing.T) {
		t.Parallel()
		store, err := server.NewFileDecisionStore(filepath.Join(t.TempDir(), "ctx.json"))
		require.NoError(t, err)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		require.ErrorIs(t, store.Save(ctx, client.Decision{ID: "dec-1"}), context.Canceled)
		_, _, err = store.Get(ctx, "dec-1")
		require.ErrorIs(t, err, context.Canceled)
		_, err = store.List(ctx)
		require.ErrorIs(t, err, context.Canceled)
	})
}
