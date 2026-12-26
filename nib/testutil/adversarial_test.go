package testutil_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/lonegunmanb/sofa/nib/actorrt"
	"github.com/lonegunmanb/sofa/nib/testutil"
)

// TestAdversarial_TestUtil exercises the 5 mechanical adversarial probes:
//   - Probe 1 (Sibling Entrypoints & Concurrency): subtest "probe1_concurrent_siblings_and_reset"
//   - Probe 2 (Shared Container, Key-Space & Quota Collision): subtest "probe2_schedule_index_and_fifo_collision"
//   - Probe 3 (Independent Oracles & Lifecycle Survival): subtest "probe3_independent_oracle_and_deactivation_survival"
//   - Probe 4 (Fault-Rollback Purity & In-Flight Cancellation): subtest "probe4_rollback_purity_and_canceled_waiters"
//   - Probe 5 (Zero-Bypass External Seam & Boundary-Hostile Inputs): subtest "probe5_http_and_wire_boundary_hostile_inputs"
func TestAdversarial_TestUtil(t *testing.T) {
	t.Run("probe1_concurrent_siblings_and_reset", func(t *testing.T) {
		sched := testutil.NewFaultSchedule()
		httpSched := testutil.NewHTTPFaultSchedule()
		spy := testutil.NewCallSpy[string]()
		errInjected := errors.New("injected")

		var wg sync.WaitGroup
		for i := range 8 {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				for range 20 {
					sched.FailNext(errInjected)
					_ = sched.Next()
					_ = sched.Calls()
					httpSched.FailNextHTTP(http.StatusServiceUnavailable, "retry")
					_, _ = httpSched.Next()
					_ = httpSched.Calls()
					spy.Record("item")
					_ = spy.Calls()
					_, _ = spy.Last()
					if id%3 == 0 {
						sched.Reset()
						httpSched.Reset()
						spy.Reset()
					}
				}
			}(i)
		}
		wg.Wait()
	})

	t.Run("probe2_schedule_index_and_fifo_collision", func(t *testing.T) {
		// Interleave FailAt and FailNext at overlapping indices; FailAt must
		// fire at its exact index without dropping queued FIFO entries.
		errFIFO := errors.New("fifo")
		errAt0 := errors.New("at-0")
		errAt1 := errors.New("at-1")

		s := testutil.NewFaultSchedule()
		s.FailNext(errFIFO)
		s.FailAt(0, errAt0)
		s.FailAt(1, errAt1)

		if got := s.Next(); !errors.Is(got, errAt0) {
			t.Fatalf("call 0: got %v, want %v", got, errAt0)
		}
		if got := s.Next(); !errors.Is(got, errAt1) {
			t.Fatalf("call 1: got %v, want %v", got, errAt1)
		}
		if got := s.Next(); !errors.Is(got, errFIFO) {
			t.Fatalf("call 2: got %v, want %v (FIFO must not be dropped by FailAt)", got, errFIFO)
		}
		if got := s.Next(); got != nil {
			t.Fatalf("call 3: got %v, want nil", got)
		}
	})

	t.Run("probe3_independent_oracle_and_deactivation_survival", func(t *testing.T) {
		ctx := context.Background()
		mem := actorrt.NewMemStateManager()
		spy := testutil.NewCountingStateManager(mem)

		// Commit a key, deactivate, read it back, then perform a subsequent
		// sibling write and deactivate again to verify both survive reload.
		if err := spy.Set(ctx, "k1", "alpha"); err != nil {
			t.Fatalf("Set k1: %v", err)
		}
		if err := spy.Save(ctx); err != nil {
			t.Fatalf("Save k1: %v", err)
		}
		if spy.Writes.Load() != 1 || spy.BytesWritten.Load() != int64(len("alpha")) {
			t.Fatalf("expected 1 write with 5 bytes, got Writes=%d BytesWritten=%d", spy.Writes.Load(), spy.BytesWritten.Load())
		}

		reloadedMem := mem.SimulateDeactivate()
		reloadedSpy := testutil.NewCountingStateManager(reloadedMem)
		var out1 string
		if err := reloadedSpy.Get(ctx, "k1", &out1); err != nil {
			t.Fatalf("Get after deactivation: %v", err)
		}
		if out1 != "alpha" || reloadedSpy.Reads.Load() != 1 || reloadedSpy.BytesRead.Load() != int64(len("alpha")) {
			t.Fatalf("unexpected reload state: out=%q Reads=%d BytesRead=%d", out1, reloadedSpy.Reads.Load(), reloadedSpy.BytesRead.Load())
		}

		// Subsequent sibling write on reloaded view must survive a second deactivation.
		if err := reloadedSpy.Set(ctx, "k2", "beta"); err != nil {
			t.Fatalf("Set k2: %v", err)
		}
		if err := reloadedSpy.Save(ctx); err != nil {
			t.Fatalf("Save k2: %v", err)
		}
		finalSpy := testutil.NewCountingStateManager(reloadedMem.SimulateDeactivate())
		var got1, got2 string
		if err := finalSpy.Get(ctx, "k1", &got1); err != nil {
			t.Fatalf("final Get k1: %v", err)
		}
		if err := finalSpy.Get(ctx, "k2", &got2); err != nil {
			t.Fatalf("final Get k2: %v", err)
		}
		if got1 != "alpha" || got2 != "beta" || finalSpy.Reads.Load() != 2 {
			t.Fatalf("sibling mutation survival failed: got1=%q got2=%q Reads=%d", got1, got2, finalSpy.Reads.Load())
		}
	})

	t.Run("probe4_rollback_purity_and_canceled_waiters", func(t *testing.T) {
		ctx := context.Background()
		mem := actorrt.NewMemStateManager()
		spy := testutil.NewCountingStateManager(mem)

		// Seed durable state.
		if err := spy.Set(ctx, "acct", "balance=100"); err != nil {
			t.Fatalf("seed Set: %v", err)
		}
		if err := spy.Save(ctx); err != nil {
			t.Fatalf("seed Save: %v", err)
		}

		// Inject save failure on mutation: neither durable store nor write counters advance.
		spy.FailNextSave(errors.New("quorum lost"))
		if err := spy.Set(ctx, "acct", "balance=999"); err != nil {
			t.Fatalf("mutated Set: %v", err)
		}
		if err := spy.Save(ctx); err == nil {
			t.Fatalf("expected injected Save error")
		}
		if spy.Writes.Load() != 1 {
			t.Fatalf("Writes advanced on failed Save: %d", spy.Writes.Load())
		}
		var durable string
		if err := mem.SimulateDeactivate().Get(ctx, "acct", &durable); err != nil {
			t.Fatalf("durable Get: %v", err)
		}
		if durable != "balance=100" {
			t.Fatalf("durable state mutated on failed Save: %q", durable)
		}

		// Use synctest.Test so waiter registration is deterministically
		// synchronized before cancellation and before the waking Record(2).
		synctest.Test(t, func(t *testing.T) {
			callSpy := testutil.NewCallSpy[int]()
			waitCtx, cancel := context.WithCancel(context.Background())
			errCh := make(chan error, 1)
			go func() {
				errCh <- callSpy.WaitForCount(waitCtx, 2)
			}()
			synctest.Wait()
			cancel()
			if err := <-errCh; !errors.Is(err, context.Canceled) {
				t.Fatalf("expected context.Canceled, got %v", err)
			}

			liveCh := make(chan error, 1)
			go func() {
				liveCh <- callSpy.WaitForCount(context.Background(), 2)
			}()
			synctest.Wait()
			callSpy.Record(1)
			synctest.Wait()
			select {
			case err := <-liveCh:
				t.Fatalf("waiter woke prematurely after 1 call: %v", err)
			default:
			}
			callSpy.Record(2)
			if err := <-liveCh; err != nil {
				t.Fatalf("live waiter failed: %v", err)
			}
		})
	})

	t.Run("probe5_http_and_wire_boundary_hostile_inputs", func(t *testing.T) {
		// Zero status code defaults safely to 500; nil wrapped handler returns 404.
		sched := testutil.NewHTTPFaultSchedule()
		sched.FailNextHTTP(0, "")
		srv := httptest.NewServer(testutil.HTTPFaultMiddleware(nil, sched))
		defer srv.Close()

		resp0, err := srv.Client().Get(srv.URL)
		if err != nil {
			t.Fatalf("req 0: %v", err)
		}
		_, _ = io.ReadAll(resp0.Body)
		_ = resp0.Body.Close()
		if resp0.StatusCode != http.StatusInternalServerError {
			t.Fatalf("zero status code: got %d, want 500", resp0.StatusCode)
		}

		resp1, err := srv.Client().Get(srv.URL)
		if err != nil {
			t.Fatalf("req 1: %v", err)
		}
		_, _ = io.ReadAll(resp1.Body)
		_ = resp1.Body.Close()
		if resp1.StatusCode != http.StatusNotFound {
			t.Fatalf("nil handler fallback: got %d, want 404", resp1.StatusCode)
		}

		// Non-ASCII UTF-8 and reserved path-like error text survive wire boundary intact.
		hostile := errors.New("ERR_BOUNDARY: ../secret/路径\x00token")
		testutil.AssertSurvivesWireBoundary(t, hostile, func(err error) bool {
			return err != nil && strings.Contains(err.Error(), "ERR_BOUNDARY: ../secret/路径")
		})
	})
}
