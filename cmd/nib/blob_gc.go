package main

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/lonegunmanb/sofa/nib/artifact"
	"github.com/lonegunmanb/sofa/nib/blob"
)

var errPeriodicBlobGCUnsupported = errors.New(
	"blob gc: periodic reclamation is unsupported: authoritative cross-process artifact " +
		"retirement and publisher/pin-owner coordination is unavailable; keep --blob-gc-interval=0",
)

type blobGCOptions struct {
	Interval time.Duration
	Prefix   string
	OnResult func(blob.GCResult)
	OnError  func(error)
}

func startPeriodicBlobGC(
	_ context.Context,
	store blob.Store,
	pins artifact.PinStore,
	opts blobGCOptions,
) (func(), error) {
	if opts.Interval <= 0 {
		return func() {}, nil
	}
	collector, err := blob.NewGC(store, artifactBlobGCProtector(pins))
	if err != nil {
		return nil, err
	}
	if err := blob.ValidatePrefix(opts.Prefix); err != nil {
		return nil, err
	}
	lister, ok := store.(blob.KeyLister)
	if !ok {
		return nil, errors.New("blob gc: store does not support key listing")
	}
	// Keep the fail-closed, prefix-bounded sweep path wired to the production GC
	// engine, but never start a destructive ticker without authoritative
	// retirement coordination across every publisher and pin owner.
	_ = periodicBlobGCSweep(collector, lister, opts.Prefix)
	return nil, errPeriodicBlobGCUnsupported
}

func periodicBlobGCSweep(
	collector *blob.GC,
	_ blob.KeyLister,
	prefix string,
) func(context.Context) (blob.GCResult, error) {
	// A nonempty prefix is a hard deletion boundary; only the empty prefix
	// performs a full-store scan. Never expand a prefix into other namespaces.
	return func(ctx context.Context) (blob.GCResult, error) {
		return collector.SweepPrefix(ctx, prefix)
	}
}

type artifactGCProtector struct {
	pins  blob.Protector
	guard blob.KeyGuardProvider
}

func artifactBlobGCProtector(pins blob.Protector) blob.Protector {
	if pins == nil {
		return nil
	}
	guard, _ := pins.(blob.KeyGuardProvider)
	return artifactGCProtector{pins: pins, guard: guard}
}

func (p artifactGCProtector) IsProtected(key string) bool {
	// Artifact deletion fails closed. Base artifacts may be referenced by
	// existing run state or seeded diverge copies, while attempt-scoped
	// artifacts span upload-before-first-pin and independent cross-process pin
	// stores. Without an authoritative shared lifecycle protocol, absence from
	// this process's pin snapshot cannot prove abandonment. Non-artifact keys
	// are also protected so prefixes never expand eligibility.
	if isAttemptScopedArtifactBlobKey(key) {
		return true
	}
	if isArtifactBlobKey(key) {
		return true
	}
	return true
}

func (p artifactGCProtector) KeyGuard() *blob.KeyGuard {
	if p.guard == nil {
		return nil
	}
	return p.guard.KeyGuard()
}

func isArtifactBlobKey(key string) bool {
	if isAttemptScopedArtifactBlobKey(key) {
		return true
	}
	rest, ok := strings.CutPrefix(key, "runs/")
	if !ok {
		return false
	}
	runID, rest, ok := strings.Cut(rest, "/")
	if !ok || runID == "" {
		return false
	}
	return strings.HasPrefix(rest, "artifacts/")
}

func isAttemptScopedArtifactBlobKey(key string) bool {
	segment, rest, ok := strings.Cut(key, "/")
	if !ok || !isBlobGCAttemptSegment(segment) {
		return false
	}
	rest, ok = strings.CutPrefix(rest, "runs/")
	if !ok {
		return false
	}
	runID, rest, ok := strings.Cut(rest, "/")
	if !ok || runID == "" {
		return false
	}
	return strings.HasPrefix(rest, "artifacts/")
}

func isBlobGCAttemptSegment(segment string) bool {
	digits, ok := strings.CutPrefix(segment, "g")
	if !ok {
		return false
	}
	generation, attempt, ok := strings.Cut(digits, "-a")
	if !ok || generation == "" || attempt == "" {
		return false
	}
	return blobGCAllDigits(generation) && blobGCAllDigits(attempt)
}

func blobGCAllDigits(value string) bool {
	for i := 0; i < len(value); i++ {
		if value[i] < '0' || value[i] > '9' {
			return false
		}
	}
	return true
}
