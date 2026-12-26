package gatequality

import "io"

// RejectPendingImpl checks Go test sources below root, with optional
// root-relative directory exclusions.
// TODO: Implement the scan for Issue #175.
func RejectPendingImpl(root string, excludedDirs ...string) error { return nil }

// RejectUnexpectedSkips checks a go test -json stream. Allowlist keys are the
// full package import path and exact test name separated by a space, or the
// package import path alone for a skip with no Test field.
// TODO: Implement the stream check for Issue #175.
func RejectUnexpectedSkips(r io.Reader, allowlist map[string]struct{}) error { return nil }
