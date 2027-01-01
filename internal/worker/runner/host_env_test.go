package runner

import (
	"slices"
	"strings"
	"testing"

	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
)

// TestSofaHostChildEnvConformance pins the documented host inheritance contract
// across the main host launcher and sidecar launcher while excluding the
// reserved nib/conformance verifier secrets at the real launch boundary.
func TestSofaHostChildEnvConformance(t *testing.T) {
	ambient := map[string]string{
		"GOOGLE_APPLICATION_CREDENTIALS": "/tmp/sofa-conformance-adc.json",
		"GH_TOKEN":                       "ghp_sofa_conformance_ambient",
		"PATH":                           "/usr/local/bin:/usr/bin:/bin",
		"NIB_CONFORMANCE_TOKEN":          "verifier-token",
		"NIB_CONFORMANCE_API_KEY":        "verifier-api-key",
		"NIB_CONFORMANCE_SECRET":         "verifier-secret",
		"NIB_CONFORMANCE_PLAIN":          "preserved",
		"APP_API_TOKEN":                  "app-api-token",
		"PLUGIN_TEST":                    "plugin-test-value",
	}
	for key, value := range ambient {
		t.Setenv(key, value)
	}

	hostEnv := (&HostSessionLauncher{}).baseEnv()
	sidecarEnv := (&SidecarExecutor{}).hostBaseEnv()
	for name, env := range map[string][]string{"host": hostEnv, "sidecar": sidecarEnv} {
		t.Run(name, func(t *testing.T) {
			for key, value := range map[string]string{
				"GOOGLE_APPLICATION_CREDENTIALS": ambient["GOOGLE_APPLICATION_CREDENTIALS"],
				"GH_TOKEN":                       ambient["GH_TOKEN"],
				"PATH":                           ambient["PATH"],
				"NIB_CONFORMANCE_PLAIN":          "preserved",
			} {
				if !slices.Contains(env, key+"="+value) {
					t.Errorf("%s base environment dropped %s=%s", name, key, value)
				}
			}
			for _, key := range []string{
				"NIB_CONFORMANCE_TOKEN",
				"NIB_CONFORMANCE_API_KEY",
				"NIB_CONFORMANCE_SECRET",
				"APP_API_TOKEN",
				"PLUGIN_TEST",
			} {
				if containsEnvKey(env, key) {
					t.Errorf("%s base environment retained prohibited key %s", name, key)
				}
			}
		})
	}

	t.Run("reserved_keys_are_case_insensitive", func(t *testing.T) {
		sanitized := SanitizeHostChildBaseEnv([]string{
			"nib_conformance_token=lower",
			"Nib_Conformance_Api_Key=mixed",
			"NIB_CONFORMANCE_SECRET=upper",
			"NIB_CONFORMANCE_PLAIN=preserved",
			"GOOGLE_APPLICATION_CREDENTIALS=/tmp/adc.json",
			"GH_TOKEN=ghp_ambient",
		})
		for _, key := range []string{"nib_conformance_token", "Nib_Conformance_Api_Key", "NIB_CONFORMANCE_SECRET"} {
			if containsEnvKey(sanitized, key) {
				t.Errorf("reserved key %s survived case-insensitive filter", key)
			}
		}
		for _, entry := range []string{
			"NIB_CONFORMANCE_PLAIN=preserved",
			"GOOGLE_APPLICATION_CREDENTIALS=/tmp/adc.json",
			"GH_TOKEN=ghp_ambient",
		} {
			if !slices.Contains(sanitized, entry) {
				t.Errorf("sanitizer dropped documented ambient entry %q", entry)
			}
		}
	})

	t.Run("explicit_base_env_overlay_precedence", func(t *testing.T) {
		explicit := []string{
			"APP_API_TOKEN=explicit-app-token",
			"NIB_CONFORMANCE_TOKEN=explicit-verifier-token",
			"GH_TOKEN=explicit-gh-token",
		}
		host := &HostSessionLauncher{BaseEnv: func() []string { return slices.Clone(explicit) }}
		if got := host.baseEnv(); !slices.Equal(got, explicit) {
			t.Errorf("host explicit BaseEnv = %v, want %v", got, explicit)
		}
		sidecar := &SidecarExecutor{HostBaseEnv: func() []string { return slices.Clone(explicit) }}
		got := sidecar.hostLauncher().(*HostSessionLauncher).baseEnv()
		for _, entry := range explicit {
			if !slices.Contains(got, entry) {
				t.Errorf("sidecar explicit HostBaseEnv overlay dropped %q: %v", entry, got)
			}
		}
	})

	t.Run("device_overlay_precedence", func(t *testing.T) {
		base := SanitizeHostChildBaseEnv([]string{
			"PATH=/usr/bin",
			"CUDA_VISIBLE_DEVICES=0,1",
		})
		overlaid := sandboxruntime.WithHostDeviceEnv(base, nil, "linux")
		count := 0
		for _, entry := range overlaid {
			if strings.HasPrefix(strings.ToUpper(entry), "CUDA_VISIBLE_DEVICES=") {
				count++
				if entry != "CUDA_VISIBLE_DEVICES=" {
					t.Errorf("device overlay entry = %q, want explicit empty overlay", entry)
				}
			}
		}
		if count != 1 {
			t.Errorf("CUDA_VISIBLE_DEVICES entries = %d, want 1", count)
		}
	})
}

func containsEnvKey(env []string, key string) bool {
	for _, entry := range env {
		name, _, hasValue := strings.Cut(entry, "=")
		if hasValue && strings.EqualFold(strings.TrimSpace(name), key) {
			return true
		}
	}
	return false
}
