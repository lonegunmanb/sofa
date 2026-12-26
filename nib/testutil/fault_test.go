package testutil_test

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/lonegunmanb/sofa/nib/testutil"
)

func TestFaultSchedule_FIFOAndIndex(t *testing.T) {
	errA := errors.New("fault A")
	errB := errors.New("fault B")
	errAt := errors.New("fault at index 2")

	var s testutil.FaultSchedule
	s.FailNext(errA)
	s.FailNextN(2, errB)
	s.FailNextN(0, errA)  // ignored
	s.FailNextN(-1, errA) // ignored
	s.FailAt(-1, errAt)   // ignored
	s.FailAt(2, errAt)

	// Call 0: FIFO errA
	if got := s.Next(); !errors.Is(got, errA) {
		t.Fatalf("call 0: got %v, want %v", got, errA)
	}
	// Call 1: FIFO errB (1 of 2)
	if got := s.Next(); !errors.Is(got, errB) {
		t.Fatalf("call 1: got %v, want %v", got, errB)
	}
	// Call 2: FailAt(2) takes precedence without consuming remaining FIFO errB
	if got := s.Next(); !errors.Is(got, errAt) {
		t.Fatalf("call 2: got %v, want %v", got, errAt)
	}
	// Call 3: remaining FIFO errB (2 of 2)
	if got := s.Next(); !errors.Is(got, errB) {
		t.Fatalf("call 3: got %v, want %v", got, errB)
	}
	// Call 4: drained -> nil
	if got := s.Next(); got != nil {
		t.Fatalf("call 4: got %v, want nil", got)
	}
	if got := s.Calls(); got != 5 {
		t.Fatalf("Calls() = %d, want 5", got)
	}

	s.Reset()
	if got := s.Calls(); got != 0 {
		t.Fatalf("after Reset Calls() = %d, want 0", got)
	}
	if got := s.Next(); got != nil {
		t.Fatalf("after Reset Next() = %v, want nil", got)
	}
}

func TestFaultSchedule_ConcurrentAccess(t *testing.T) {
	s := testutil.NewFaultSchedule()
	errInjected := errors.New("transient")
	const workers = 16
	const callsPerWorker = 25
	const totalFaults = 100
	s.FailNextN(totalFaults, errInjected)

	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		failures int
	)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			local := 0
			for range callsPerWorker {
				if err := s.Next(); errors.Is(err, errInjected) {
					local++
				}
			}
			mu.Lock()
			failures += local
			mu.Unlock()
		}()
	}
	wg.Wait()

	if failures != totalFaults {
		t.Fatalf("observed %d faults, want %d", failures, totalFaults)
	}
	if got := s.Calls(); got != workers*callsPerWorker {
		t.Fatalf("Calls() = %d, want %d", got, workers*callsPerWorker)
	}
}

func TestHTTPFaultMiddleware_ResponseRecorder(t *testing.T) {
	var upstreamHits testutil.Counter
	upstream := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		upstreamHits.Inc()
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"ok":true}`)
	})

	sched := testutil.NewHTTPFaultSchedule()
	sched.FailNextHTTP(http.StatusServiceUnavailable, "unavailable")
	hdrs := http.Header{"Retry-After": []string{"3"}}
	sched.FailNextHTTPWithHeaders(http.StatusTooManyRequests, "rate limited", hdrs)
	// Mutating caller header map after scheduling must not affect injected header.
	hdrs.Set("Retry-After", "999")
	sched.FailAtHTTP(3, http.StatusBadGateway, "{malformed-json")

	handler := testutil.HTTPFaultMiddleware(upstream, sched)

	// Request 0: 503
	rec0 := httptest.NewRecorder()
	handler.ServeHTTP(rec0, httptest.NewRequest(http.MethodGet, "/test", nil))
	if rec0.Code != http.StatusServiceUnavailable || rec0.Body.String() != "unavailable" {
		t.Fatalf("req 0: got %d %q", rec0.Code, rec0.Body.String())
	}

	// Request 1: 429 with preserved Retry-After: 3
	rec1 := httptest.NewRecorder()
	handler.ServeHTTP(rec1, httptest.NewRequest(http.MethodGet, "/test", nil))
	if rec1.Code != http.StatusTooManyRequests || rec1.Header().Get("Retry-After") != "3" {
		t.Fatalf("req 1: got %d Retry-After=%q", rec1.Code, rec1.Header().Get("Retry-After"))
	}

	// Request 2: passes through to upstream
	rec2 := httptest.NewRecorder()
	handler.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/test", nil))
	if rec2.Code != http.StatusOK || rec2.Body.String() != `{"ok":true}` {
		t.Fatalf("req 2: got %d %q", rec2.Code, rec2.Body.String())
	}

	// Request 3: FailAtHTTP(3) malformed JSON
	rec3 := httptest.NewRecorder()
	handler.ServeHTTP(rec3, httptest.NewRequest(http.MethodGet, "/test", nil))
	if rec3.Code != http.StatusBadGateway || rec3.Body.String() != "{malformed-json" {
		t.Fatalf("req 3: got %d %q", rec3.Code, rec3.Body.String())
	}

	if upstreamHits.Load() != 1 {
		t.Fatalf("upstreamHits = %d, want 1", upstreamHits.Load())
	}
	if sched.Calls() != 4 {
		t.Fatalf("sched.Calls() = %d, want 4", sched.Calls())
	}
}

func TestHTTPFaultMiddleware_HTTPTestServer(t *testing.T) {
	sched := testutil.NewHTTPFaultSchedule()
	sched.FailNextNHTTP(2, http.StatusServiceUnavailable, "busy")

	srv := httptest.NewServer(testutil.HTTPFaultMiddleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok")
	}), sched))
	defer srv.Close()

	client := srv.Client()
	for i := range 3 {
		resp, err := client.Get(srv.URL)
		if err != nil {
			t.Fatalf("req %d: %v", i, err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		wantCode := http.StatusServiceUnavailable
		if i == 2 {
			wantCode = http.StatusOK
		}
		if resp.StatusCode != wantCode {
			t.Fatalf("req %d: status = %d, want %d (body=%q)", i, resp.StatusCode, wantCode, string(body))
		}
	}
}
