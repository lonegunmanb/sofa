//go:build !windows

package verify

import (
	"os"
)

func init() {
	if os.Getenv(supervisorModeEnv) != "1" {
		return
	}
	os.Exit(runSupervisorMain())
}
