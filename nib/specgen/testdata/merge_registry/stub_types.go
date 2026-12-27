package actors

// MergeEffects, MergeCtrl and RegistryCtrl are minimal compile-time stubs so
// the AST fixture package typechecks when linted. The generator only reads the
// //sofa:compose directive and the typed wiring from merge_registry_compose.go.
type MergeEffects struct{}

func (MergeEffects) ClaimSlot()     {}
func (MergeEffects) ReleaseClaim()  {}
func (MergeEffects) ReportSuspect() {}

type MergeCtrl struct {
	Queue           []string
	InFlight        string
	InFlightClaim   string
	PendingReleases []string
}

type RegistryCtrl struct {
	ClaimHeld   map[string]bool
	ClaimWorker map[string]string
}
