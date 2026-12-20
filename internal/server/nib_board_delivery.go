package server

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/lonegunmanb/sofa/nib/actor/task"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/session"
)

const (
	nibBoardDeliveryInitialBackoff = 100 * time.Millisecond
	nibBoardDeliveryMaxBackoff     = 2 * time.Second
	nibBoardDeliveryMaxAttempts    = 45
	nibBoardDeliveryStopWait       = 2 * time.Second
)

type nibBoardDeliveryKey struct {
	runID     string
	nodeAddr  string
	messageID string
}

type nibBoardDeliveryState struct {
	ctx     context.Context
	cancel  context.CancelFunc
	pending map[nibBoardDeliveryKey]struct{}
	wg      sync.WaitGroup
}

func (s *Server) scheduleNibBoardDeliveryRetry(
	runID, nodeAddr, taskID string,
	taskResp *task.GetTaskResp,
	entry session.ConversationEntry,
) {
	if s == nil || taskResp == nil {
		return
	}
	if _, ok := s.cfg.NibClient.(NibTaskDecisionDeliverer); !ok {
		return
	}
	key := nibBoardDeliveryKey{runID: runID, nodeAddr: nodeAddr, messageID: entry.ID}
	s.boardDeliveryMu.Lock()
	if s.boardDeliveryClosed {
		s.boardDeliveryMu.Unlock()
		return
	}
	state := s.boardDeliveryState
	if state == nil {
		ctx, cancel := context.WithCancel(context.Background())
		state = &nibBoardDeliveryState{
			ctx:     ctx,
			cancel:  cancel,
			pending: make(map[nibBoardDeliveryKey]struct{}),
		}
		s.boardDeliveryState = state
	}
	if _, exists := state.pending[key]; exists {
		s.boardDeliveryMu.Unlock()
		return
	}
	state.pending[key] = struct{}{}
	state.wg.Add(1)
	s.boardDeliveryMu.Unlock()

	expectedGeneration := taskResp.Generation
	go s.retryNibBoardDelivery(state, key, taskID, expectedGeneration, entry)
}

func (s *Server) retryNibBoardDelivery(
	state *nibBoardDeliveryState,
	key nibBoardDeliveryKey,
	taskID string,
	expectedGeneration uint64,
	entry session.ConversationEntry,
) {
	defer func() {
		s.boardDeliveryMu.Lock()
		if s.boardDeliveryState == state {
			delete(state.pending, key)
		}
		s.boardDeliveryMu.Unlock()
		state.wg.Done()
	}()
	backoff := nibBoardDeliveryInitialBackoff
	for attempt := 0; attempt < nibBoardDeliveryMaxAttempts; attempt++ {
		if !waitNibBoardDeliveryRetry(state.ctx, backoff) {
			return
		}
		target, keepRetrying := s.resolveNibBoardRetryTarget(state.ctx, taskID, expectedGeneration)
		if target == nil {
			if !keepRetrying {
				return
			}
		} else if err := s.deliverNibBoardInterjection(state.ctx, taskID, target, entry); err == nil {
			return
		}
		if backoff < nibBoardDeliveryMaxBackoff {
			backoff *= 2
			if backoff > nibBoardDeliveryMaxBackoff {
				backoff = nibBoardDeliveryMaxBackoff
			}
		}
	}
}

// resolveNibBoardRetryTarget refreshes the authoritative task snapshot for the retry.
// It returns a deliverable snapshot for the same generation, nil with keepRetrying=true
// when the task is still transitioning (transient lookup error or no active lease), and
// nil with keepRetrying=false when the task is gone, terminal, or fenced by a different
// generation. Failover keeps the generation and increments Attempt while rotating the
// worker lease, so reusing the original snapshot would address a retired lease forever.
func (s *Server) resolveNibBoardRetryTarget(
	ctx context.Context,
	taskID string,
	expectedGeneration uint64,
) (*task.GetTaskResp, bool) {
	if s == nil || s.cfg.NibClient == nil {
		return nil, false
	}
	resp, err := s.cfg.NibClient.GetTask(ctx, taskID, expectedGeneration)
	if err != nil {
		var apiErr *nibclient.APIError
		if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound {
			return nil, false
		}
		return nil, true
	}
	if resp == nil || !resp.Found {
		return nil, false
	}
	if expectedGeneration != 0 && resp.Generation != expectedGeneration {
		return nil, false
	}
	if nibTaskTerminalError(resp) != nil {
		return nil, false
	}
	if strings.TrimSpace(resp.LeaseID) == "" {
		return nil, true
	}
	return resp, false
}

func (s *Server) stopNibBoardDeliveryRetries() {
	if s == nil {
		return
	}
	s.boardDeliveryMu.Lock()
	state := s.boardDeliveryState
	s.boardDeliveryState = nil
	s.boardDeliveryClosed = true
	s.boardDeliveryMu.Unlock()
	if state == nil {
		return
	}
	state.cancel()
	done := make(chan struct{})
	go func() {
		state.wg.Wait()
		close(done)
	}()
	timer := time.NewTimer(nibBoardDeliveryStopWait)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
	}
}

func waitNibBoardDeliveryRetry(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
