// Package version exposes the build metadata injected by GoReleaser through -ldflags -X.
package version

import "fmt"

// Version, Commit, and Date are variables (not constants) so release builds can
// inject them with `-ldflags "-X github.com/lonegunmanb/sofa/internal/version.Version=..."`.
var (
	Version = "dev"
	Commit  = "none"
	Date    = "unknown"
)

// BuildInfo is the JSON/HTTP representation of the running binary's build metadata.
type BuildInfo struct {
	Version string `json:"version"`
	Commit  string `json:"commit"`
	Date    string `json:"date"`
}

// Info returns the current build metadata.
func Info() BuildInfo {
	return BuildInfo{Version: Version, Commit: Commit, Date: Date}
}

// String renders a concise human-readable build identifier.
func (b BuildInfo) String() string {
	return fmt.Sprintf("sofa %s (commit=%s, date=%s)", b.Version, b.Commit, b.Date)
}
