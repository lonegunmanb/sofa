// Package devicehealth is the compatibility facade kept for the gradual Stage 12
// migration to the nib substrate.
//
// Deprecated: every symbol below is a real Go type alias or a plain constant /
// variable / function forward to github.com/lonegunmanb/sofa/nib/devicehealth. New code must
// import the nib package directly; slice 191 deletes this package.
package devicehealth

import (
	sched "github.com/lonegunmanb/sofa/nib/sched"

	nibdevicehealth "github.com/lonegunmanb/sofa/nib/devicehealth"
)

func Clone(p0 []sched.NodeDeviceGroup) []sched.NodeDeviceGroup {
	return nibdevicehealth.Clone(p0)
}

func OverlayHealth(p0 []sched.NodeDeviceGroup, p1 []sched.NodeDeviceGroup) []sched.NodeDeviceGroup {
	return nibdevicehealth.OverlayHealth(p0, p1)
}
