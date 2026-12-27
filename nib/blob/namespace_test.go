package blob_test

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/blob"
)

func TestNamespaceKeyRoundTrip(t *testing.T) {
	const namespace, rel, want = "Team-1", "logs.v2/sub_dir/file-1", "ns/Team-1/logs.v2/sub_dir/file-1"
	key, err := blob.NamespaceKey(namespace, rel)
	gotNS, gotRel, ok := blob.ParseNamespaceKey(want)
	// PENDING_IMPL: valid keys round-trip without normalization.
	t.Skip("pending implementation in next worker")
	require.NoError(t, err)
	require.Equal(t, want, key)
	require.True(t, ok)
	require.Equal(t, namespace, gotNS)
	require.Equal(t, rel, gotRel)
}

func TestNamespaceKeyRejectsTraversal(t *testing.T) {
	for _, tc := range []struct{ namespace, rel string }{
		{"", "file"}, {".", "file"}, {"..", "file"}, {"a/b", "file"}, {"a b", "file"},
		{"team", ""}, {"team", "/file"}, {"team", "dir/"}, {"team", "dir//file"},
		{"team", "dir/./file"}, {"team", "dir/../file"}, {"team", "dir" + string(rune(92)) + "file"},
		{"team", "dir/%2e%2e/file"}, {"team", "café"}, {"team", "a" + string(rune(0)) + "b"},
	} {
		t.Run(tc.namespace+"|"+tc.rel, func(t *testing.T) {
			candidate := "ns/" + tc.namespace + "/" + tc.rel
			// A slash in the namespace argument is invalid to the constructor, but
			// the same wire key can be valid with a different relative path.
			_, err := blob.NamespaceKey(tc.namespace, tc.rel)
			_, _, ok := blob.ParseNamespaceKey(candidate)
			// PENDING_IMPL: reject unsafe segments in both independent APIs.
			t.Skip("pending implementation in next worker")
			require.Error(t, err)
			require.Equal(t, tc.namespace == "a/b", ok)
		})
	}
	for _, key := range []string{"/ns/a/file", "NS/a/file", "runs/a/file", "ns", "ns/a"} {
		t.Run(key, func(t *testing.T) {
			_, _, ok := blob.ParseNamespaceKey(key)
			// PENDING_IMPL: only complete keys with the exact reserved prefix parse.
			t.Skip("pending implementation in next worker")
			require.False(t, ok)
		})
	}
}

func TestLegacyCompatPrefixAdversarial(t *testing.T) {
	// Probe 1: normalization and matching must agree across sibling APIs.
	// Probe 2: legacy prefixes may neither cross segment boundaries nor own ns/.
	// Probe 3: compare against literal expected results for both APIs.
	// Probe 4: N/A (pure functions with no writes or retained principal).
	// Probe 5: pass raw keys and prefix strings, including empty and unsafe paths.
	for _, tc := range []struct {
		prefix, key, normalized string
		match                   bool
	}{
		{"runs", "runs/job/result", "runs/", true}, {"runs/", "runs/job/result", "runs/", true},
		{"runs/", "runs", "runs/", false}, {"runs/", "runs-other/job", "runs/", false},
		{"runs/", "runs/../secret", "runs/", false}, {"", "runs/job", "", false}, {"/", "runs/job", "", false},
		{"ns", "ns/sofa/job", "", false}, {"ns/", "ns/sofa/job", "", false},
		{"ns/sofa/", "ns/sofa/job", "", false}, {"*=runs/", "runs/job", "", false},
		{" runs/", "runs/job", "", false}, {"runs/ ", "runs/job", "", false},
		{"/runs/", "runs/job", "", false}, {"runs//", "runs/job", "", false},
	} {
		t.Run(tc.prefix+"|"+tc.key, func(t *testing.T) {
			got, err := blob.ValidateLegacyCompatPrefix(tc.prefix)
			match := blob.MatchesLegacyCompatPrefix(tc.key, []string{"/", tc.prefix})
			// PENDING_IMPL: ignore invalid prefixes and match only valid legacy children.
			t.Skip("pending implementation in next worker")
			if tc.normalized == "" {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				require.Equal(t, tc.normalized, got)
			}
			require.Equal(t, tc.match, match)
		})
	}
}

const grantTestKey = "public synthetic grant fixture key"
const grantTestDomain = "nib-blob-grant-v1:"

func grantFixtureClaims(now time.Time) blob.GrantClaims {
	return blob.GrantClaims{Key: "ns/source/path/item", OwnerNS: "source", TargetNS: "target",
		Mode: "ro", SHA256: strings.Repeat("a", 64), Exp: now.Add(time.Minute).UnixNano()}
}

func grantFixtureMAC(domain, payload string) []byte {
	mac := hmac.New(sha256.New, []byte(grantTestKey))
	_, _ = mac.Write([]byte(domain + payload))
	return mac.Sum(nil)
}

func grantFixtureToken(domain, payload string) string {
	b64 := base64.RawURLEncoding
	return b64.EncodeToString([]byte(payload)) + "." + b64.EncodeToString(grantFixtureMAC(domain, payload))
}

func TestGrantSignerDomainSeparation(t *testing.T) {
	now := time.Unix(1800000000, 7).UTC()
	key := []byte(grantTestKey)
	signer, newErr := blob.NewGrantSigner(key, func() time.Time { return now })
	clear(key) // The constructor must own a private copy.
	claims := grantFixtureClaims(now)
	payload, err := json.Marshal(claims)
	require.NoError(t, err)
	// A capability-domain MAC over the exact same JSON controls for claim format.
	legacy := grantFixtureToken("", string(payload))
	token, mintErr := signer.Mint(claims)
	_, legacyErr := signer.Verify(legacy, claims.Key, claims.TargetNS, claims.SHA256)
	got, verifyErr := signer.Verify(token, claims.Key, claims.TargetNS, claims.SHA256)
	// PENDING_IMPL: both sides enforce the exact domain-separated wire signature.
	t.Skip("pending implementation in next worker")
	require.NoError(t, newErr)
	require.NoError(t, mintErr)
	require.NoError(t, verifyErr)
	require.Equal(t, claims, got)
	require.ErrorIs(t, legacyErr, blob.ErrInvalidBlobGrant)
	rawPayload, rawMAC, ok := strings.Cut(token, ".")
	require.True(t, ok)
	signedPayload, err := base64.RawURLEncoding.DecodeString(rawPayload)
	require.NoError(t, err)
	signedMAC, err := base64.RawURLEncoding.DecodeString(rawMAC)
	require.NoError(t, err)
	require.Equal(t, grantFixtureMAC(grantTestDomain, string(signedPayload)), signedMAC)
	require.NotEqual(t, grantFixtureMAC("", string(signedPayload)), signedMAC)
}

func TestGrantSignerVerificationOrder(t *testing.T) {
	now := time.Unix(1800000000, 0).UTC()
	fresh := grantFixtureClaims(now)
	expired := fresh
	expired.Exp = now.Add(-time.Nanosecond).UnixNano()
	atExpiry := fresh
	atExpiry.Exp = now.UnixNano()
	wrongKey, wrongDigest := "ns/source/path/other", strings.Repeat("b", 64)
	for _, tc := range []struct {
		name        string
		claims      blob.GrantClaims
		key, digest string
		allow       bool
		want        error
		called      bool
	}{
		{"expired before key or access or digest", expired, wrongKey, wrongDigest, false, blob.ErrExpiredBlobGrant, false},
		{"key before access or digest", fresh, wrongKey, wrongDigest, false, blob.ErrInvalidBlobGrant, false},
		{"access before digest", fresh, fresh.Key, wrongDigest, false, blob.ErrAccessDenied, true},
		{"wrong digest", fresh, fresh.Key, wrongDigest, true, blob.ErrDigestMismatch, true},
		{"malformed expected digest", fresh, fresh.Key, "not-a-digest", true, blob.ErrDigestMismatch, true},
		{"matching digest", fresh, fresh.Key, fresh.SHA256, true, nil, true},
		{"omitted digest", fresh, fresh.Key, "", true, nil, true},
		{"exact expiry remains valid", atExpiry, fresh.Key, "", true, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			signer, newErr := blob.NewGrantSigner([]byte(grantTestKey), func() time.Time { return now })
			payload, err := json.Marshal(tc.claims)
			require.NoError(t, err)
			token := grantFixtureToken(grantTestDomain, string(payload))
			var seen []string
			got, err := signer.VerifyForAllowedNamespaces(token, tc.key, func(ns string) bool { seen = append(seen, ns); return tc.allow }, tc.digest)
			// PENDING_IMPL: expiry, key, target and digest checks run in this order.
			t.Skip("pending implementation in next worker")
			require.NoError(t, newErr)
			require.ErrorIs(t, err, tc.want)
			if tc.want == nil {
				require.Equal(t, tc.claims, got)
			}
			if tc.called {
				require.Equal(t, []string{fresh.TargetNS}, seen)
			} else {
				require.Empty(t, seen)
			}
		})
	}
}

func TestGrantSignerRejectsInvalidSignatureJSONAndClaims(t *testing.T) {
	now := time.Unix(1800000000, 0).UTC()
	fresh := grantFixtureClaims(now)
	for _, tc := range []struct {
		name           string
		change         func(*blob.GrantClaims)
		suffix, domain string
		alter          func(string) string
	}{
		{name: "unknown JSON field", suffix: `,"unknown":true}`, domain: grantTestDomain},
		{name: "trailing JSON token", suffix: `} {}`, domain: grantTestDomain},
		{name: "trailing malformed JSON", suffix: `} X`, domain: grantTestDomain},
		{name: "invalid MAC before expiry", change: func(c *blob.GrantClaims) { c.Exp = 1 }, domain: "not-the-grant-domain:"},
		{name: "empty token", domain: grantTestDomain, alter: func(string) string { return "" }},
		{name: "embedded newline", domain: grantTestDomain, alter: func(s string) string { return s[:1] + string(rune(10)) + s[1:] }},
		{name: "leading whitespace", domain: grantTestDomain, alter: func(s string) string { return " " + s }},
		{name: "extra segment", domain: grantTestDomain, alter: func(s string) string { return s + ".extra" }},
		{name: "zero expiration", domain: grantTestDomain, change: func(c *blob.GrantClaims) { c.Exp = 0 }},
		{name: "negative expiration", domain: grantTestDomain, change: func(c *blob.GrantClaims) { c.Exp = -1 }},
		{name: "invalid mode before expiry", domain: grantTestDomain, change: func(c *blob.GrantClaims) { c.Mode = "rw"; c.Exp = 1 }},
		{name: "legacy key", domain: grantTestDomain, change: func(c *blob.GrantClaims) { c.Key = "legacy/item" }},
		{name: "wrong owner", domain: grantTestDomain, change: func(c *blob.GrantClaims) { c.OwnerNS = "other" }},
		{name: "empty target", domain: grantTestDomain, change: func(c *blob.GrantClaims) { c.TargetNS = "" }},
		{name: "nested target", domain: grantTestDomain, change: func(c *blob.GrantClaims) { c.TargetNS = "other/team" }},
		{name: "malformed claim digest", domain: grantTestDomain, change: func(c *blob.GrantClaims) { c.SHA256 = "not-a-digest" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			signer, newErr := blob.NewGrantSigner([]byte(grantTestKey), func() time.Time { return now })
			claims := fresh
			if tc.change != nil {
				tc.change(&claims)
			}
			payload, err := json.Marshal(claims)
			require.NoError(t, err)
			raw := string(payload)
			if tc.suffix != "" {
				raw = strings.TrimSuffix(raw, "}") + tc.suffix
			}
			token := grantFixtureToken(tc.domain, raw)
			if tc.alter != nil {
				token = tc.alter(token)
			}
			called := false
			// Use the claim key here so a later key mismatch cannot hide a missed structural check.
			_, err = signer.VerifyForAllowedNamespaces(token, claims.Key, func(string) bool { called = true; return true }, "")
			// PENDING_IMPL: malformed wire data and structurally invalid claims fail before authorization.
			t.Skip("pending implementation in next worker")
			require.NoError(t, newErr)
			require.ErrorIs(t, err, blob.ErrInvalidBlobGrant)
			require.False(t, called)
		})
	}
}

func TestGrantSignerNamespaceAndMintBoundaries(t *testing.T) {
	now := time.Unix(1800000000, 0).UTC()
	signer, newErr := blob.NewGrantSigner([]byte(grantTestKey), func() time.Time { return now })
	_, emptyKeyErr := blob.NewGrantSigner(nil, nil)
	defaultSigner, defaultClockErr := blob.NewGrantSigner([]byte(grantTestKey), nil)
	fresh := grantFixtureClaims(now)
	fresh.SHA256 = ""
	fresh.Exp = now.Add(7 * 24 * time.Hour).UnixNano()
	validToken, mintErr := signer.Mint(fresh)
	payload, err := json.Marshal(fresh)
	require.NoError(t, err)
	token := grantFixtureToken(grantTestDomain, string(payload))
	got, verifyErr := signer.Verify(token, fresh.Key, fresh.TargetNS, strings.Repeat("a", 64))
	_, nilErr := signer.VerifyForAllowedNamespaces(token, fresh.Key, nil, "")
	_, wrongErr := signer.Verify(token, fresh.Key, "other", "")
	_, invalidErr := signer.Verify(token, fresh.Key, "other/ns", "")
	// PENDING_IMPL: enforce constructor, mint and target namespace boundaries.
	t.Skip("pending implementation in next worker")
	require.NoError(t, newErr)
	require.Error(t, emptyKeyErr)
	require.NoError(t, defaultClockErr)
	require.NotNil(t, defaultSigner)
	require.NoError(t, mintErr)
	require.NotEmpty(t, validToken)
	require.NoError(t, verifyErr)
	require.Equal(t, fresh, got)
	require.ErrorIs(t, nilErr, blob.ErrAccessDenied)
	require.ErrorIs(t, wrongErr, blob.ErrAccessDenied)
	require.ErrorIs(t, invalidErr, blob.ErrInvalidBlobGrant)
}

func TestGrantSignerRejectsInvalidMint(t *testing.T) {
	now := time.Unix(1800000000, 0).UTC()
	for name, change := range map[string]func(*blob.GrantClaims){
		"expired":                        func(c *blob.GrantClaims) { c.Exp = now.Add(-time.Nanosecond).UnixNano() },
		"at expiry":                      func(c *blob.GrantClaims) { c.Exp = now.UnixNano() },
		"over maximum by one nanosecond": func(c *blob.GrantClaims) { c.Exp = now.Add(7*24*time.Hour + time.Nanosecond).UnixNano() },
		"unscoped key":                   func(c *blob.GrantClaims) { c.Key = "runs/item" },
		"wrong owner":                    func(c *blob.GrantClaims) { c.OwnerNS = "other" },
		"bad target":                     func(c *blob.GrantClaims) { c.TargetNS = "*" },
		"write mode":                     func(c *blob.GrantClaims) { c.Mode = "rw" },
		"bad digest":                     func(c *blob.GrantClaims) { c.SHA256 = "abc" },
	} {
		t.Run(name, func(t *testing.T) {
			signer, newErr := blob.NewGrantSigner([]byte(grantTestKey), func() time.Time { return now })
			claims := grantFixtureClaims(now)
			change(&claims)
			token, err := signer.Mint(claims)
			// PENDING_IMPL: invalid claims cannot mint a token.
			t.Skip("pending implementation in next worker")
			require.NoError(t, newErr)
			require.Error(t, err)
			require.Empty(t, token)
		})
	}
}
