package testutil

import (
	"errors"
	"fmt"
	"testing"
)

// SimulateWireError strips Go sentinel error identity and unwrap chains while
// preserving err.Error() verbatim, simulating serialization across an HTTP,
// gRPC, or Dapr transport boundary. It returns nil when err is nil.
func SimulateWireError(err error) error {
	if err == nil {
		return nil
	}
	return errors.New(err.Error())
}

// WrapRPCErrorBoundary simulates a remote RPC transport envelope (such as Dapr
// or gRPC) that strips Go sentinel error identity and prefixes the status text
// while preserving err.Error() as a substring. It returns nil when err is nil.
func WrapRPCErrorBoundary(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("rpc error: code = Unknown desc = %s", err.Error())
}

// AssertSurvivesWireBoundary verifies that predicate matches err before
// serialization, after SimulateWireError, and after WrapRPCErrorBoundary. This
// catches error classifiers that rely on raw errors.Is / errors.As or exact
// string equality across process boundaries.
func AssertSurvivesWireBoundary(t testing.TB, err error, predicate func(error) bool) {
	t.Helper()
	if predicate == nil {
		t.Fatalf("AssertSurvivesWireBoundary: predicate must not be nil")
	}
	if err == nil {
		t.Fatalf("AssertSurvivesWireBoundary: err must not be nil")
	}
	if !predicate(err) {
		t.Errorf("predicate did not match original error: %v", err)
	}
	wireErr := SimulateWireError(err)
	if !predicate(wireErr) {
		t.Errorf("predicate failed after SimulateWireError (do not rely on raw errors.Is/errors.As across wire boundaries): %v", wireErr)
	}
	rpcErr := WrapRPCErrorBoundary(err)
	if !predicate(rpcErr) {
		t.Errorf("predicate failed after WrapRPCErrorBoundary (do not rely on raw errors.Is/errors.As or exact string equality across RPC boundaries): %v", rpcErr)
	}
}
