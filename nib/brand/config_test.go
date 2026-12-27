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

func TestBrandDefaults281b(t *testing.T) {
	t.Parallel()
	wantSofa := brand.Config{
		AppName: "sofa", PubSubName: "sofa-pubsub", EventTopicPrefix: "sofa",
		EnvVarPrefix: "SOFA_VAR_", PlanExtension: ".sofaplan", ToolPrefix: "sofa_", ContainerRootDir: "/.sofa",
	}
	require.Equal(t, wantSofa, brand.DefaultSofa())
	require.Equal(t, wantSofa, (brand.Config{}).WithDefaults())

	// Bind this to DefaultNib when the package-level constructor is added.
	var defaultNib func() brand.Config
	if defaultNib == nil {
		t.Skip("PENDING_IMPL: DefaultNib() supplies all seven Nib brand defaults")
	}
	got := defaultNib()
	require.Equal(t, brand.Config{
		AppName: "nib", PubSubName: "nib-pubsub", EventTopicPrefix: "nib",
		EnvVarPrefix: "NIB_VAR_", PlanExtension: ".nibplan", ToolPrefix: "nib_", ContainerRootDir: "/.nib",
	}, got)
	assertBrandWorkerTopic281b(t, got, "nib.worker.events")
}

func TestBrandWorkerEventsTopic281b(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                  string
		cfg                   brand.Config
		defaultedPrefix, want string
	}{
		{"sofa", brand.DefaultSofa(), "sofa", "sofa.worker.events"},
		{"zero", brand.Config{}, "sofa", "sofa.worker.events"},
		{"blank", brand.Config{EventTopicPrefix: " \t\n"}, "sofa", "sofa.worker.events"},
		{"custom_trimmed", brand.Config{AppName: "other", EventTopicPrefix: " \tResearch.V2\u00a0"}, " \tResearch.V2\u00a0", "Research.V2.worker.events"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.defaultedPrefix, tc.cfg.WithDefaults().EventTopicPrefix)
			assertBrandWorkerTopic281b(t, tc.cfg, tc.want)
		})
	}
}

func assertBrandWorkerTopic281b(t *testing.T, cfg brand.Config, want string) {
	t.Helper()
	topic, ok := any(cfg).(interface{ WorkerEventsTopic() string })
	if !ok {
		t.Skip("PENDING_IMPL: Config.WorkerEventsTopic() trims the defaulted prefix and appends .worker.events; zero Config keeps the SOFA topic")
	}
	require.Equal(t, want, topic.WorkerEventsTopic())
}
