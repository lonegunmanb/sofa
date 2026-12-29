// Package installer defines the trust and cache contracts for versioned plugins.
package installer

import (
	"fmt"
	"time"

	"github.com/lonegunmanb/sofa/nib/model"
)

const defaultDownloadTimeout = 2 * time.Minute

// TrustPolicy controls which releases may be installed and how they are fetched.
type TrustPolicy struct {
	AllowedSources  []string
	Offline         bool
	DownloadTimeout time.Duration
}

// Validate normalizes and checks the trust policy.
func (p TrustPolicy) Validate() error {
	_, err := p.normalizedAllowedSources()
	return err
}

// Allows reports whether source is permitted by the normalized allowlist.
func (p TrustPolicy) Allows(source string) (bool, error) {
	allowed, err := p.normalizedAllowedSources()
	if err != nil {
		return false, err
	}
	canonical, err := model.NormalizePluginSource(source)
	if err != nil {
		return false, err
	}
	return model.MatchAllowedSource(canonical, allowed), nil
}

func (p TrustPolicy) normalizedAllowedSources() ([]string, error) {
	if len(p.AllowedSources) == 0 {
		return nil, fmt.Errorf("plugin trust policy requires at least one allowed source")
	}
	allowed := make([]string, 0, len(p.AllowedSources))
	seen := make(map[string]struct{}, len(p.AllowedSources))
	for _, raw := range p.AllowedSources {
		canonical, err := model.NormalizePluginSource(raw)
		if err != nil {
			return nil, fmt.Errorf("allowed source %q: %w", raw, err)
		}
		if _, duplicate := seen[canonical]; duplicate {
			continue
		}
		seen[canonical] = struct{}{}
		allowed = append(allowed, canonical)
	}
	return allowed, nil
}

func (p TrustPolicy) downloadTimeout() time.Duration {
	if p.DownloadTimeout > 0 {
		return p.DownloadTimeout
	}
	return defaultDownloadTimeout
}
