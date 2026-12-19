//go:build !race

package runtime

// raceInstrumented reports whether this test binary was built with -race; the
// race detector inflates TotalAlloc so allocation ceilings only apply without it.
const raceInstrumented = false
