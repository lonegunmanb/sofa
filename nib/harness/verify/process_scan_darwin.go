//go:build darwin

package verify

import (
	"bytes"

	"golang.org/x/sys/unix"
)

func scanSystemProcesses() []scannedProcess {
	procs, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return nil
	}
	out := make([]scannedProcess, 0, len(procs))
	for _, proc := range procs {
		pid := int(proc.Proc.P_pid)
		if pid <= 0 {
			continue
		}
		start := uint64(proc.Proc.P_starttime.Sec)*1_000_000 + uint64(proc.Proc.P_starttime.Usec)
		out = append(out, scannedProcess{
			pid:       pid,
			ppid:      int(proc.Eproc.Ppid),
			pgid:      int(proc.Eproc.Pgid),
			startTime: start,
		})
	}
	return out
}

func markerPIDs(token string) []int {
	if token == "" {
		return nil
	}
	needle := []byte(processMarkerEnvKey + "=" + token)
	var pids []int
	for _, proc := range scanSystemProcesses() {
		if proc.pid <= 0 {
			continue
		}
		data, err := unix.SysctlRaw("kern.procargs2", proc.pid)
		if err != nil {
			continue
		}
		if bytes.Contains(data, needle) {
			pids = append(pids, proc.pid)
		}
	}
	return pids
}
