//go:build integration

package run_test

import (
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"testing"
)

// requireQC215cDaprRuntime skips when the local Dapr runtime binary is not
// installed. The canonical integration scenarios exercise the real daprd
// actor/reminder/HTTP boundary and therefore cannot run without it.
func requireQC215cDaprRuntime(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("daprd"); err == nil {
		return
	}
	home, err := os.UserHomeDir()
	if err == nil {
		bin := "daprd"
		if goruntime.GOOS == "windows" {
			bin = "daprd.exe"
		}
		if _, statErr := os.Stat(filepath.Join(home, ".dapr", "bin", bin)); statErr == nil {
			return
		}
	}
	t.Skip("daprd binary not available; real Dapr integration test skipped")
}
