package tlcrunner

import nib "github.com/lonegunmanb/sofa/nib/tlcrunner"

// ComputeModelArtifactSHA256 returns the LF-normalized model fingerprint.
func ComputeModelArtifactSHA256(tlaBytes, cfgBytes []byte) string {
	return nib.ComputeModelArtifactSHA256(tlaBytes, cfgBytes)
}

// ParseLock decodes a proofs.lock.json ledger.
func ParseLock(raw []byte) (*Lock, error) { return nib.ParseLock(raw) }

// LoadLock reads a ledger from disk.
func LoadLock(path string) (*Lock, error) { return nib.LoadLock(path) }

// SaveLock writes the ledger atomically, creating the parent directory.
func SaveLock(path string, lock *Lock) error { return nib.SaveLock(path, lock) }

// SelectAffectedModels decides which models need a real TLC run.
func SelectAffectedModels(models []ModelArtifact, opts SelectOptions) []Decision {
	return nib.SelectAffectedModels(models, opts)
}

// AffectedModelNames returns the models touched by the change set.
func AffectedModelNames(models []ModelArtifact, opts SelectOptions) map[string]bool {
	return nib.AffectedModelNames(models, opts)
}

// CheckDiskDrift compares on-disk generated artifacts with regenerated models.
func CheckDiskDrift(root string, models []ModelArtifact, lock *Lock, lockPath string) error {
	return nib.CheckDiskDrift(root, models, lock, lockPath)
}

// CheckDrift fails when regenerated models disagree with the committed ledger.
func CheckDrift(models []ModelArtifact, lock *Lock, lockPath string) error {
	return nib.CheckDrift(models, lock, lockPath)
}

// CheckModelDrift checks only the passed models against the ledger.
func CheckModelDrift(models []ModelArtifact, lock *Lock, lockPath string) error {
	return nib.CheckModelDrift(models, lock, lockPath)
}

// CheckNoStaleRecords fails on ledger records no longer generated.
func CheckNoStaleRecords(models []ModelArtifact, lock *Lock, lockPath string) error {
	return nib.CheckNoStaleRecords(models, lock, lockPath)
}

// UpdateLock records a verified run in a fresh ledger.
func UpdateLock(models []ModelArtifact, results map[string]Result, tla2toolsSHA256 string) *Lock {
	return nib.UpdateLock(models, results, tla2toolsSHA256)
}
