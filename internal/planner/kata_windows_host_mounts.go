package planner

import (
	"fmt"
	goruntime "runtime"
	"sort"

	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
)

// validateKataWindowsHostMounts fails Plan when a planned sandbox uses runtime "katacontainer" on
// Windows and binds a host directory whose listing WSL2 9p/Kata virtiofsd would truncate. Every
// planned sandbox block is checked, including sandboxes that are only bound as a QC sandbox. The
// check is a no-op for every other host OS and runtime.
func (c *SofaConfig) validateKataWindowsHostMounts() error {
	hostOS := c.hostOS
	if hostOS == "" {
		hostOS = goruntime.GOOS
	}

	addresses := make([]string, 0, len(c.GetVertices()))
	for address := range c.GetVertices() {
		addresses = append(addresses, address)
	}
	sort.Strings(addresses)

	for _, address := range addresses {
		block, ok := c.GetVertices()[address].(*sandboxspec.SandboxBlock)
		if !ok {
			continue
		}
		sandbox := block.SandboxConfig()
		if err := sandboxspec.ValidateKataWindowsHostMounts(
			sandbox.Runtime,
			sandbox.Mounts,
			sandboxspec.KataWindowsHostMountCheck{
				HostOS:  hostOS,
				ReadDir: c.kataHostDirReader,
			},
		); err != nil {
			return fmt.Errorf("%s: %w", address, err)
		}
	}
	return nil
}
