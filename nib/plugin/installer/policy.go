// Package installer defines the trust and cache contracts for versioned plugins.
package installer

import "time"

// TrustPolicy controls which releases may be installed and how they are fetched.
type TrustPolicy struct {
	AllowedSources  []string
	Offline         bool
	DownloadTimeout time.Duration
}
