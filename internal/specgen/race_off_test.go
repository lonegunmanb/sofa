//go:build !race

package specgen_test

// raceInstrumented reports whether this test binary was built with -race, so the
// generated harness is built with the same instrumentation.
const raceInstrumented = false
