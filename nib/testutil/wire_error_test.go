package testutil_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/nib/testutil"
)

type customDomainError struct {
	Code string
	Msg  string
}

func (e *customDomainError) Error() string {
	return fmt.Sprintf("%s: %s", e.Code, e.Msg)
}

func TestSimulateWireError_And_WrapRPCErrorBoundary(t *testing.T) {
	if testutil.SimulateWireError(nil) != nil {
		t.Fatalf("SimulateWireError(nil) != nil")
	}
	if testutil.WrapRPCErrorBoundary(nil) != nil {
		t.Fatalf("WrapRPCErrorBoundary(nil) != nil")
	}

	sentinel := errors.New("ERR_SLOT_CONFLICT: lease already held")
	wrapped := fmt.Errorf("dispatch failed: %w", sentinel)

	wire := testutil.SimulateWireError(wrapped)
	if wire.Error() != wrapped.Error() {
		t.Fatalf("wire text = %q, want %q", wire.Error(), wrapped.Error())
	}
	if errors.Is(wire, sentinel) || errors.Is(wire, wrapped) {
		t.Fatalf("SimulateWireError must strip errors.Is identity")
	}

	rpc := testutil.WrapRPCErrorBoundary(wrapped)
	if !strings.Contains(rpc.Error(), sentinel.Error()) {
		t.Fatalf("WrapRPCErrorBoundary lost message text: %q", rpc.Error())
	}
	if errors.Is(rpc, sentinel) || errors.Is(rpc, wrapped) {
		t.Fatalf("WrapRPCErrorBoundary must strip errors.Is identity")
	}

	typed := &customDomainError{Code: "CONFLICT", Msg: "stale generation"}
	var target *customDomainError
	if errors.As(testutil.SimulateWireError(typed), &target) {
		t.Fatalf("SimulateWireError must strip errors.As type identity")
	}
	if errors.As(testutil.WrapRPCErrorBoundary(typed), &target) {
		t.Fatalf("WrapRPCErrorBoundary must strip errors.As type identity")
	}
}

type recordingTB struct {
	testing.TB
	errors []string
	fatals []string
}

func (r *recordingTB) Helper() {}
func (r *recordingTB) Errorf(format string, args ...any) {
	r.errors = append(r.errors, fmt.Sprintf(format, args...))
}
func (r *recordingTB) Fatalf(format string, args ...any) {
	r.fatals = append(r.fatals, fmt.Sprintf(format, args...))
	panic("recordingTB.Fatalf")
}

func TestAssertSurvivesWireBoundary(t *testing.T) {
	sentinel := errors.New("ERR_LEASE_EXPIRED: generation mismatch")

	// Resilient predicate (checks structured wire token) passes.
	isLeaseExpired := func(err error) bool {
		return err != nil && strings.Contains(err.Error(), "ERR_LEASE_EXPIRED")
	}
	testutil.AssertSurvivesWireBoundary(t, sentinel, isLeaseExpired)

	// Brittle predicate (relies on raw errors.Is) MUST be caught.
	rec := &recordingTB{TB: t}
	testutil.AssertSurvivesWireBoundary(rec, sentinel, func(err error) bool {
		return errors.Is(err, sentinel)
	})
	if len(rec.errors) != 2 {
		t.Fatalf("expected 2 failures (SimulateWireError + WrapRPCErrorBoundary) for brittle errors.Is predicate, got %d: %v", len(rec.errors), rec.errors)
	}

	// Exact string match predicate passes SimulateWireError but MUST be caught by WrapRPCErrorBoundary.
	recExact := &recordingTB{TB: t}
	testutil.AssertSurvivesWireBoundary(recExact, sentinel, func(err error) bool {
		return err != nil && err.Error() == sentinel.Error()
	})
	if len(recExact.errors) != 1 {
		t.Fatalf("expected 1 failure (WrapRPCErrorBoundary) for exact string predicate, got %d: %v", len(recExact.errors), recExact.errors)
	}
}
