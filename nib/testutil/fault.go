package testutil

import (
	"io"
	"net/http"
	"sync"
)

// FaultSchedule is a concurrency-safe FIFO and call-index fault injector.
// A zero-value FaultSchedule is ready to use and injects no errors until
// faults are scheduled.
type FaultSchedule struct {
	mu    sync.Mutex
	calls int64
	queue []error
	at    map[int64]error
}

// NewFaultSchedule returns an empty FaultSchedule.
func NewFaultSchedule() *FaultSchedule {
	return &FaultSchedule{}
}

// FailNext schedules err to be returned by the next Next call in FIFO order.
func (s *FaultSchedule) FailNext(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.queue = append(s.queue, err)
}

// FailNextN schedules err to be returned by the next n Next calls in FIFO order.
// Non-positive values of n are ignored.
func (s *FaultSchedule) FailNextN(n int, err error) {
	if n <= 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for range n {
		s.queue = append(s.queue, err)
	}
}

// FailAt schedules err to be returned on the 0-based callIndex-th call to Next
// (0 is the first call). Negative callIndex values are ignored. If a callIndex
// fault matches, it takes precedence over queued FIFO faults without consuming
// the FIFO head.
func (s *FaultSchedule) FailAt(callIndex int64, err error) {
	if callIndex < 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.at == nil {
		s.at = make(map[int64]error)
	}
	s.at[callIndex] = err
}

// Next advances the call counter and returns any error scheduled for this call,
// or nil if no fault is scheduled.
func (s *FaultSchedule) Next() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	idx := s.calls
	s.calls++

	if err, ok := s.at[idx]; ok {
		delete(s.at, idx)
		return err
	}
	if len(s.queue) > 0 {
		err := s.queue[0]
		s.queue[0] = nil
		s.queue = s.queue[1:]
		return err
	}
	return nil
}

// Calls returns the total number of Next invocations since creation or Reset.
func (s *FaultSchedule) Calls() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

// Reset clears all scheduled faults and resets the call counter to zero.
func (s *FaultSchedule) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = 0
	s.queue = nil
	s.at = nil
}

// HTTPFault describes one synthetic HTTP error response injected by
// HTTPFaultMiddleware.
type HTTPFault struct {
	StatusCode int
	Body       string
	Headers    http.Header
}

// HTTPFaultSchedule is a concurrency-safe FIFO and call-index schedule of
// transient HTTP error responses for HTTPFaultMiddleware. A zero-value
// HTTPFaultSchedule is ready to use and passes all requests through.
type HTTPFaultSchedule struct {
	mu    sync.Mutex
	calls int64
	queue []HTTPFault
	at    map[int64]HTTPFault
}

// NewHTTPFaultSchedule returns an empty HTTPFaultSchedule.
func NewHTTPFaultSchedule() *HTTPFaultSchedule {
	return &HTTPFaultSchedule{}
}

// FailNextHTTP schedules a synthetic HTTP response with statusCode and body
// for the next request in FIFO order.
func (s *HTTPFaultSchedule) FailNextHTTP(statusCode int, body string) {
	s.FailNextHTTPWithHeaders(statusCode, body, nil)
}

// FailNextHTTPWithHeaders schedules a synthetic HTTP response with statusCode,
// body, and a defensive clone of headers for the next request in FIFO order.
func (s *HTTPFaultSchedule) FailNextHTTPWithHeaders(statusCode int, body string, headers http.Header) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.queue = append(s.queue, HTTPFault{
		StatusCode: statusCode,
		Body:       body,
		Headers:    headers.Clone(),
	})
}

// FailNextNHTTP schedules n consecutive synthetic HTTP responses in FIFO order.
// Non-positive values of n are ignored.
func (s *HTTPFaultSchedule) FailNextNHTTP(n int, statusCode int, body string) {
	if n <= 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for range n {
		s.queue = append(s.queue, HTTPFault{
			StatusCode: statusCode,
			Body:       body,
		})
	}
}

// FailAtHTTP schedules a synthetic HTTP response on the 0-based callIndex-th
// request (0 is the first request). Negative callIndex values are ignored.
func (s *HTTPFaultSchedule) FailAtHTTP(callIndex int64, statusCode int, body string) {
	if callIndex < 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.at == nil {
		s.at = make(map[int64]HTTPFault)
	}
	s.at[callIndex] = HTTPFault{
		StatusCode: statusCode,
		Body:       body,
	}
}

// Next advances the request counter and returns the scheduled HTTPFault and
// true if this request should be intercepted, or zero HTTPFault and false if
// the request should pass through to the wrapped handler.
func (s *HTTPFaultSchedule) Next() (HTTPFault, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	idx := s.calls
	s.calls++

	if fault, ok := s.at[idx]; ok {
		delete(s.at, idx)
		fault.Headers = fault.Headers.Clone()
		return fault, true
	}
	if len(s.queue) > 0 {
		fault := s.queue[0]
		s.queue[0] = HTTPFault{}
		s.queue = s.queue[1:]
		fault.Headers = fault.Headers.Clone()
		return fault, true
	}
	return HTTPFault{}, false
}

// Calls returns the total number of requests observed since creation or Reset.
func (s *HTTPFaultSchedule) Calls() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

// Reset clears all scheduled HTTP faults and resets the call counter to zero.
func (s *HTTPFaultSchedule) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = 0
	s.queue = nil
	s.at = nil
}

// HTTPFaultMiddleware wraps handler so requests matching schedule receive the
// configured synthetic HTTP status/body/headers without invoking handler. It
// is compatible with both httptest.ResponseRecorder and httptest.Server,
// leaving HTTP transport semantics (such as HEAD body suppression) to net/http.
func HTTPFaultMiddleware(handler http.Handler, schedule *HTTPFaultSchedule) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if schedule != nil {
			if fault, ok := schedule.Next(); ok {
				writeHTTPFault(w, fault)
				return
			}
		}
		if handler == nil {
			http.NotFound(w, r)
			return
		}
		handler.ServeHTTP(w, r)
	})
}

func writeHTTPFault(w http.ResponseWriter, fault HTTPFault) {
	dst := w.Header()
	for k, vals := range fault.Headers {
		for _, v := range vals {
			dst.Add(k, v)
		}
	}
	status := fault.StatusCode
	if status == 0 {
		status = http.StatusInternalServerError
	}
	w.WriteHeader(status)
	if fault.Body != "" {
		_, _ = io.WriteString(w, fault.Body)
	}
}
