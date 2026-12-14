package runner

import (
	"context"

	harnessspec "github.com/lonegunmanb/sofa/internal/harness/spec"
	harnessinstaller "github.com/lonegunmanb/sofa/nib/harness/installer"
)

// prepareHarnessPlugin validates the full internal harness configuration before
// projecting it to the HCL-agnostic config consumed by the nib installer. The
// nib package deliberately owns no cty options, so options validation must stay
// on the internal side of the boundary; otherwise launch paths would silently
// accept malformed options until they failed later during plugin lookup.
func prepareHarnessPlugin(
	ctx context.Context,
	inst *harnessinstaller.Installer,
	cfg harnessspec.HarnessConfig,
	platform harnessinstaller.Platform,
	opts harnessinstaller.ResolveOptions,
) (harnessinstaller.PreparedPlugin, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return harnessinstaller.PreparedPlugin{}, err
	}
	if err := platform.Validate(); err != nil {
		return harnessinstaller.PreparedPlugin{}, err
	}
	full := cfg.Clone()
	if err := full.Validate(); err != nil {
		return harnessinstaller.PreparedPlugin{}, err
	}
	if inst == nil {
		inst = harnessinstaller.NewInstaller()
	}
	return inst.Prepare(ctx, full.Pure(), platform, opts)
}
