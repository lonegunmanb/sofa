//go:build linux

package verify

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// descendantPIDs returns all descendants of rootPID deepest-first by scanning
// /proc/<pid>/stat parent links. It returns nil on any scan failure.
func descendantPIDs(rootPID int) []int {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	children := make(map[int][]int)
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 0 {
			continue
		}
		data, err := os.ReadFile(filepath.Join("/proc", entry.Name(), "stat"))
		if err != nil {
			continue
		}
		ppid, ok := parseStatPPID(data)
		if !ok {
			continue
		}
		children[ppid] = append(children[ppid], pid)
	}
	var ordered []int
	var visit func(pid int, seen map[int]struct{})
	visit = func(pid int, seen map[int]struct{}) {
		for _, child := range children[pid] {
			if _, ok := seen[child]; ok {
				continue
			}
			seen[child] = struct{}{}
			visit(child, seen)
			ordered = append(ordered, child)
		}
	}
	visit(rootPID, map[int]struct{}{rootPID: {}})
	return ordered
}

func parseStatPPID(data []byte) (int, bool) {
	line := string(data)
	closeIdx := strings.LastIndexByte(line, ')')
	if closeIdx < 0 || closeIdx+2 >= len(line) {
		return 0, false
	}
	fields := strings.Fields(line[closeIdx+1:])
	if len(fields) < 2 {
		return 0, false
	}
	ppid, err := strconv.Atoi(fields[1])
	if err != nil {
		return 0, false
	}
	return ppid, true
}
