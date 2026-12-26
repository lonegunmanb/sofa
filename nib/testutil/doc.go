// Package testutil provides shared, domain-agnostic, concurrency-safe test
// primitives reusable across sofa, nib, and downstream consumers.
//
// The package is organized into three categories:
//
//  1. Fault Injection (fault.go):
//     FaultSchedule for deterministic FIFO and call-index error injection, and
//     HTTPFaultSchedule / HTTPFaultMiddleware for deterministic transient HTTP
//     error responses (503, 429, malformed bodies) with httptest.
//
//  2. Independent Storage & Call Spies (spy.go):
//     IOCounter, CountingStateManager (wrapping actor.StateManagerContext
//     for logical call counting and rollback-pure fault injection without
//     invoking user marshalers), and CountingActorStateClient (wrapping
//     dapr/go-sdk/client.Client for exact downstream backend I/O and wire-byte
//     accounting), plus Counter and generic CallSpy[T] for exact call-count
//     and channel-synchronized assertions without wall-clock sleeps.
//
//  3. Wire Error Serialization Simulation (wire_error.go):
//     SimulateWireError, WrapRPCErrorBoundary, and AssertSurvivesWireBoundary
//     for stripping Go sentinel error identity across simulated RPC/HTTP
//     boundaries to catch raw errors.Is / errors.As coupling.
package testutil
