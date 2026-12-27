package worker

import "errors"

var errWorkerSandboxPending = errors.New("worker sandbox implementation pending")

// Validate checks the worker's static sandbox configuration.
func (p WorkerSandboxPolicy) Validate() error { return errWorkerSandboxPending }

// Clone returns an independent copy of the sandbox policy.
func (p WorkerSandboxPolicy) Clone() WorkerSandboxPolicy { return WorkerSandboxPolicy{} }

// ExtractWorkerRuntimes returns the supported runtimes from worker attributes.
func ExtractWorkerRuntimes(attrs map[string]string, allowHost bool) []string { return nil }

// ResolveNamespacePolicy returns the effective sandbox policy for ns.
func (p WorkerSandboxPolicy) ResolveNamespacePolicy(ns string, workerRuntimes []string, allowHost bool) (ResolvedNamespacePolicy, error) {
	return ResolvedNamespacePolicy{}, errWorkerSandboxPending
}
