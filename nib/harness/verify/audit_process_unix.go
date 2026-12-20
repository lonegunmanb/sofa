//go:build !windows

package verify

import (
	"os/exec"
)

func acquireHostProcessOwnership() *processOwnership {
	return nil
}

func newAuditProcess(cmd *exec.Cmd, _ *processOwnership) (auditProcess, error) {
	return newSupervisorProcess(cmd)
}
