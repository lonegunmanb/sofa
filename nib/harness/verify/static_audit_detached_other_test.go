//go:build !linux

package verify

import "os/exec"

func helperDetachedSupported() bool { return false }

func configureHelperDetached(*exec.Cmd) {}
