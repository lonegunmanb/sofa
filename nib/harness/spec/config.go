package spec

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

type SignatureMode string

const (
	SignatureModeAuto        SignatureMode = "auto"
	SignatureModeAttestation SignatureMode = "attestation"
	SignatureModePGP         SignatureMode = "pgp"
	SignatureModeNone        SignatureMode = "none"
)

var (
	namePattern          = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*$`)
	envVarPattern        = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	semverPattern        = regexp.MustCompile(`^(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)(?:-((?:0|[1-9]\d*|\d*[a-zA-Z-][0-9a-zA-Z-]*)(?:\.(?:0|[1-9]\d*|\d*[a-zA-Z-][0-9a-zA-Z-]*))*))?(?:\+([0-9a-zA-Z-]+(?:\.[0-9a-zA-Z-]+)*))?$`)
	hostLabelPattern     = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]*[A-Za-z0-9])?$`)
	sourceSegmentPattern = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
)

// HarnessConfig holds the validated offline configuration snapshot for a harness block.
type HarnessConfig struct {
	Name        string
	Source      string
	SourceHost  string
	SourceOwner string
	SourceRepo  string
	Version     string
	Signature   SignatureMode
	SigningKey  string
	EnvRefs     map[string]string
}

// Validate checks all harness invariants and normalizes derived fields such as
// Signature defaults and parsed SourceHost/SourceOwner/SourceRepo.
func (c *HarnessConfig) Validate() error {
	if !namePattern.MatchString(c.Name) {
		return fmt.Errorf("harness name %q must start with an ASCII alphanumeric character and contain only ASCII letters, digits, '_', or '-'", c.Name)
	}
	if (c.Source == "") != (c.Version == "") {
		return fmt.Errorf("harness source and version must be set together or omitted together")
	}

	if c.Signature == "" {
		c.Signature = SignatureModeAuto
	}
	if err := validateSignatureMode(c.Signature); err != nil {
		return err
	}

	if c.Source == "" {
		if err := c.validateLocalMode(); err != nil {
			return err
		}
	} else if err := c.validateRemoteMode(); err != nil {
		return err
	}

	if err := validateEnvRefs(c.EnvRefs); err != nil {
		return err
	}
	return nil
}

func validateSignatureMode(mode SignatureMode) error {
	switch mode {
	case SignatureModeAuto, SignatureModeAttestation, SignatureModePGP, SignatureModeNone:
		return nil
	default:
		return fmt.Errorf("harness signature must be auto, attestation, pgp, or none")
	}
}

func (c *HarnessConfig) validateLocalMode() error {
	c.SourceHost = ""
	c.SourceOwner = ""
	c.SourceRepo = ""
	if c.Signature != SignatureModeAuto {
		return fmt.Errorf("harness signature %q is not valid in local plugin mode (omit source and version only with default signature)", c.Signature)
	}
	if strings.TrimSpace(c.SigningKey) != "" {
		return fmt.Errorf("harness signing_key cannot be set in local plugin mode")
	}
	return nil
}

func (c *HarnessConfig) validateRemoteMode() error {
	host, owner, repo, err := parseSource(c.Source)
	if err != nil {
		return err
	}
	c.SourceHost = host
	c.SourceOwner = owner
	c.SourceRepo = repo
	if err := validateVersion(c.Version); err != nil {
		return err
	}
	if c.Signature == SignatureModePGP && strings.TrimSpace(c.SigningKey) == "" {
		return fmt.Errorf("harness signing_key is required when signature is %q", SignatureModePGP)
	}
	if strings.TrimSpace(c.SigningKey) != "" && (c.Signature == SignatureModeAttestation || c.Signature == SignatureModeNone) {
		return fmt.Errorf("harness signing_key cannot be used when signature is %q", c.Signature)
	}
	return nil
}

func validateEnvRefs(refs map[string]string) error {
	for _, key := range slices.Sorted(maps.Keys(refs)) {
		value := refs[key]
		if !envVarPattern.MatchString(key) {
			return fmt.Errorf("harness env_refs key %q is not a valid environment variable name", key)
		}
		if !envVarPattern.MatchString(value) {
			return fmt.Errorf("harness env_refs value %q for key %q is not a valid environment variable name", value, key)
		}
	}
	return nil
}

func (c HarnessConfig) Clone() HarnessConfig {
	result := c
	if c.EnvRefs != nil {
		result.EnvRefs = maps.Clone(c.EnvRefs)
	} else {
		result.EnvRefs = map[string]string{}
	}
	return result
}

func parseSource(source string) (string, string, string, error) {
	if strings.IndexFunc(source, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r)
	}) >= 0 {
		return "", "", "", fmt.Errorf("harness source must not contain whitespace or control characters")
	}
	if strings.Contains(source, "://") {
		return "", "", "", fmt.Errorf("harness source must not include a URL scheme")
	}
	if strings.ContainsAny(source, "?#") {
		return "", "", "", fmt.Errorf("harness source must not contain query or fragment characters")
	}
	if strings.HasSuffix(strings.ToLower(source), ".git") {
		return "", "", "", fmt.Errorf("harness source must not end with .git")
	}

	parts := strings.Split(source, "/")
	if len(parts) != 3 {
		return "", "", "", fmt.Errorf("harness source %q must be in <host>/<owner>/<repo> format", source)
	}
	for _, part := range parts {
		if part == "" {
			return "", "", "", fmt.Errorf("harness source %q must be in <host>/<owner>/<repo> format", source)
		}
		if part == "." || part == ".." || strings.Contains(part, "..") {
			return "", "", "", fmt.Errorf("harness source %q must not contain . or .. path segments", source)
		}
	}

	host, owner, repo := parts[0], parts[1], parts[2]
	if !isValidHost(host) {
		return "", "", "", fmt.Errorf("harness source %q has an invalid host %q", source, host)
	}
	if !sourceSegmentPattern.MatchString(owner) || !sourceSegmentPattern.MatchString(repo) {
		return "", "", "", fmt.Errorf("harness source %q contains invalid owner or repo characters", source)
	}
	return host, owner, repo, nil
}

func isValidHost(host string) bool {
	if strings.Contains(host, "@") {
		return false
	}
	hostName := host
	if colon := strings.IndexByte(host, ':'); colon >= 0 {
		if strings.IndexByte(host[colon+1:], ':') >= 0 {
			return false
		}
		hostName = host[:colon]
		if !isValidPort(host[colon+1:]) {
			return false
		}
	}
	if hostName == "localhost" {
		return true
	}
	labels := strings.Split(hostName, ".")
	if len(labels) < 2 {
		return false
	}
	for _, label := range labels {
		if !hostLabelPattern.MatchString(label) {
			return false
		}
	}
	return true
}

func isValidPort(port string) bool {
	if len(port) == 0 || port[0] == '0' {
		return false
	}
	for i := 0; i < len(port); i++ {
		if port[i] < '0' || port[i] > '9' {
			return false
		}
	}
	n, err := strconv.Atoi(port)
	return err == nil && n >= 1 && n <= 65535
}

func validateVersion(version string) error {
	if strings.HasPrefix(version, "v") || strings.HasPrefix(version, "V") {
		return fmt.Errorf(
			"harness version %q must not start with %q; omit the leading \"v\" (tag v%s is resolved automatically)",
			version,
			version[:1],
			version[1:],
		)
	}
	if strings.ContainsAny(version, " \t\r\n<>=~^*|!") {
		return fmt.Errorf("harness version %q must be an exact semantic version without range operators", version)
	}
	if !semverPattern.MatchString(version) {
		return fmt.Errorf("harness version %q must be a valid semantic version (e.g. 0.1.0)", version)
	}
	return nil
}
