package server

import "os/exec"

// execLookPath is a thin indirection so tests can stub binary discovery.
func execLookPath(name string) (string, error) { return exec.LookPath(name) }
