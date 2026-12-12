package installer

import "testing"

func TestArchiveDefaultsFitSelfContainedCodex(t *testing.T) {
	if DefaultMaxSingleFileBytes != 512<<20 {
		t.Fatalf("DefaultMaxSingleFileBytes = %d, want %d", DefaultMaxSingleFileBytes, int64(512<<20))
	}
	if DefaultMaxTotalBytes != 1<<30 {
		t.Fatalf("DefaultMaxTotalBytes = %d, want %d", DefaultMaxTotalBytes, int64(1<<30))
	}
	// The ~278.5 MiB Codex ZIP must fit each per-entry cap as well as the aggregate cap.
	const codexZipBytes = int64(278_500_000)
	if codexZipBytes > DefaultMaxSingleFileBytes || codexZipBytes > DefaultMaxTotalBytes {
		t.Fatalf("installer limits %d/%d do not fit a %d-byte Codex ZIP",
			DefaultMaxSingleFileBytes, DefaultMaxTotalBytes, codexZipBytes)
	}
}
