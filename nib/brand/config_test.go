package brand_test

import (
	"testing"

	"github.com/lonegunmanb/sofa/nib/brand"
)

func TestDefaultSofaExactValues(t *testing.T) {
	t.Parallel()

	cfg := brand.DefaultSofa()
	cases := []struct {
		field string
		got   string
		want  string
	}{
		{"AppName", cfg.AppName, "sofa"},
		{"PubSubName", cfg.PubSubName, "sofa-pubsub"},
		{"EventTopicPrefix", cfg.EventTopicPrefix, "sofa"},
		{"EnvVarPrefix", cfg.EnvVarPrefix, "SOFA_VAR_"},
		{"PlanExtension", cfg.PlanExtension, ".sofaplan"},
		{"ToolPrefix", cfg.ToolPrefix, "sofa_"},
		{"ContainerRootDir", cfg.ContainerRootDir, "/.sofa"},
	}
	for _, tc := range cases {
		if tc.got != tc.want {
			t.Errorf("%s = %q, want %q", tc.field, tc.got, tc.want)
		}
	}
}

func TestDefaultSofaReturnsIndependentValue(t *testing.T) {
	t.Parallel()

	first := brand.DefaultSofa()
	first.AppName = "mutated"
	second := brand.DefaultSofa()
	if second.AppName != "sofa" {
		t.Fatalf("DefaultSofa() must return a fresh value, got AppName %q", second.AppName)
	}
}

func TestWithDefaultsFillsEveryZeroField(t *testing.T) {
	t.Parallel()

	got := brand.Config{}.WithDefaults()
	want := brand.DefaultSofa()
	if got != want {
		t.Fatalf("(Config{}).WithDefaults() = %#v, want %#v", got, want)
	}
}

func TestWithDefaultsFillsWhitespaceOnlyFields(t *testing.T) {
	t.Parallel()

	in := brand.Config{
		AppName:          "  ",
		PubSubName:       "\t",
		EventTopicPrefix: "",
		EnvVarPrefix:     "\n",
		PlanExtension:    " ",
		ToolPrefix:       "",
		ContainerRootDir: "\t ",
	}
	if got, want := in.WithDefaults(), brand.DefaultSofa(); got != want {
		t.Fatalf("WithDefaults() = %#v, want %#v", got, want)
	}
}

func TestWithDefaultsPreservesOverrides(t *testing.T) {
	t.Parallel()

	in := brand.Config{
		AppName:    "nib",
		ToolPrefix: "nib_",
	}
	got := in.WithDefaults()
	if got.AppName != "nib" || got.ToolPrefix != "nib_" {
		t.Fatalf("overrides dropped: %#v", got)
	}
	want := brand.DefaultSofa()
	if got.PubSubName != want.PubSubName ||
		got.EventTopicPrefix != want.EventTopicPrefix ||
		got.EnvVarPrefix != want.EnvVarPrefix ||
		got.PlanExtension != want.PlanExtension ||
		got.ContainerRootDir != want.ContainerRootDir {
		t.Fatalf("blank fields not defaulted: %#v", got)
	}
}
