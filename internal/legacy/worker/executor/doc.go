// Package executor freezes the worker execution SPI: the boundary between a scheduler-side
// worker daemon (which owns leases, fencing, logging, blob assembly and the Dapr surface) and a
// host-supplied implementation that actually runs a node, an action, a trap probe or a merge
// candidate.
//
// Everything in this package is domain-agnostic. Payloads that only a concrete host understands —
// a worker spec, an executable-tool environment map, an arbitration directive, an action config or
// a trap rework list — travel as opaque [json.RawMessage] so this package never has to model them.
// A host decodes them with its own types at its own boundary.
//
// The package is deliberately free of internal/sofa imports: it may be imported from outside the
// sofa module, which is what makes an external executor (r42) possible.
package executor
