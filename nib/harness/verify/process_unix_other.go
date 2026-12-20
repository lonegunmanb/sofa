//go:build !windows && !linux

package verify

func descendantPIDs(_ int) []int {
	return nil
}
