//go:build !windows && !linux && !darwin

package verify

import (
	"context"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

func scanSystemProcesses() []scannedProcess {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "ps", "-axo", "pid=,ppid=,pgid=").Output()
	if err != nil {
		return nil
	}
	var procs []scannedProcess
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		pid, err := strconv.Atoi(fields[0])
		if err != nil || pid <= 0 {
			continue
		}
		ppid, err := strconv.Atoi(fields[1])
		if err != nil {
			continue
		}
		pgid, err := strconv.Atoi(fields[2])
		if err != nil {
			continue
		}
		procs = append(procs, scannedProcess{pid: pid, ppid: ppid, pgid: pgid})
	}
	return procs
}

func markerPIDs(string) []int {
	return nil
}
