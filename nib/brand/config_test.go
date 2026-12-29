package brand_test

import (
	"testing"

	"github.com/stretchr/testify/require"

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

	assertNibDefaults(t, brand.Config{}.WithDefaults(), brand.DefaultNib())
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
	assertNibDefaults(t, in.WithDefaults(), brand.DefaultNib())
}

func TestWithDefaultsPreservesOverrides(t *testing.T) {
	t.Parallel()

	in := brand.Config{
		AppName:    " Research ",
		ToolPrefix: "research_",
	}
	got := in.WithDefaults()
	if got.AppName != in.AppName || got.ToolPrefix != in.ToolPrefix {
		t.Fatalf("overrides dropped: %#v", got)
	}
	want := brand.DefaultNib()
	want.AppName, want.ToolPrefix = in.AppName, in.ToolPrefix
	assertNibDefaults(t, got, want)
}

func assertNibDefaults(t *testing.T, got, want brand.Config) {
	t.Helper()
	require.Equal(t, want, got)
}

func TestBrandDefaults281b(t *testing.T) {
	t.Parallel()
	wantSofa := brand.Config{
		AppName: "sofa", PubSubName: "sofa-pubsub", EventTopicPrefix: "sofa",
		EnvVarPrefix: "SOFA_VAR_", PlanExtension: ".sofaplan", ToolPrefix: "sofa_", ContainerRootDir: "/.sofa",
	}
	require.Equal(t, wantSofa, brand.DefaultSofa())

	got := brand.DefaultNib()
	require.Equal(t, brand.Config{
		AppName: "nib", PubSubName: "nib-pubsub", EventTopicPrefix: "nib",
		EnvVarPrefix: "NIB_VAR_", PlanExtension: ".nibplan", ToolPrefix: "nib_", ContainerRootDir: "/.nib",
	}, got)
	require.Equal(t, got, (brand.Config{}).WithDefaults())
	require.Equal(t, "nib.worker.events", got.WorkerEventsTopic())
}

func TestBrandWorkerEventsTopic281b(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                  string
		cfg                   brand.Config
		defaultedPrefix, want string
	}{
		{"sofa", brand.DefaultSofa(), "sofa", "sofa.worker.events"},
		{"zero", brand.Config{}, "nib", "nib.worker.events"},
		{"blank", brand.Config{EventTopicPrefix: " \t\n"}, "nib", "nib.worker.events"},
		{"custom_trimmed", brand.Config{AppName: "other", EventTopicPrefix: " \tResearch.V2\u00a0"}, " \tResearch.V2\u00a0", "Research.V2.worker.events"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prefix, topic := tc.cfg.WithDefaults().EventTopicPrefix, tc.cfg.WorkerEventsTopic()
			require.Equal(t, tc.defaultedPrefix, prefix)
			require.Equal(t, tc.want, topic)
		})
	}
}
