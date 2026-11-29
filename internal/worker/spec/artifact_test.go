package spec

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

func TestSandboxRuntimeIsHost(t *testing.T) {
	tests := []struct {
		name    string
		sandbox cty.Value
		want    bool
	}{
		{
			name:    "object with host runtime",
			sandbox: cty.ObjectVal(map[string]cty.Value{"runtime": cty.StringVal("host")}),
			want:    true,
		},
		{
			name:    "object with padded upper case host runtime",
			sandbox: cty.ObjectVal(map[string]cty.Value{"runtime": cty.StringVal(" HOST ")}),
			want:    true,
		},
		{
			name:    "object with container runtime",
			sandbox: cty.ObjectVal(map[string]cty.Value{"runtime": cty.StringVal("podman")}),
			want:    false,
		},
		{
			name:    "legacy object without runtime attribute",
			sandbox: cty.ObjectVal(map[string]cty.Value{"image": cty.StringVal("alpine:latest")}),
			want:    false,
		},
		{
			name:    "object with null runtime",
			sandbox: cty.ObjectVal(map[string]cty.Value{"runtime": cty.NullVal(cty.String)}),
			want:    false,
		},
		{
			name:    "object with unknown runtime",
			sandbox: cty.ObjectVal(map[string]cty.Value{"runtime": cty.UnknownVal(cty.String)}),
			want:    false,
		},
		{
			name:    "object with non-string runtime",
			sandbox: cty.ObjectVal(map[string]cty.Value{"runtime": cty.NumberIntVal(1)}),
			want:    false,
		},
		{
			name:    "map with host runtime",
			sandbox: cty.MapVal(map[string]cty.Value{"runtime": cty.StringVal("host")}),
			want:    true,
		},
		{
			name:    "map with container runtime",
			sandbox: cty.MapVal(map[string]cty.Value{"runtime": cty.StringVal("podman")}),
			want:    false,
		},
		{
			name:    "map without runtime key",
			sandbox: cty.MapVal(map[string]cty.Value{"image": cty.StringVal("alpine:latest")}),
			want:    false,
		},
		{
			name:    "map with non-string element type",
			sandbox: cty.MapVal(map[string]cty.Value{"runtime": cty.NumberIntVal(1)}),
			want:    false,
		},
		{
			name:    "map with unknown runtime",
			sandbox: cty.MapVal(map[string]cty.Value{"runtime": cty.UnknownVal(cty.String)}),
			want:    false,
		},
		{
			name:    "null sandbox",
			sandbox: cty.NullVal(cty.DynamicPseudoType),
			want:    false,
		},
		{
			name:    "unknown sandbox",
			sandbox: cty.UnknownVal(cty.DynamicPseudoType),
			want:    false,
		},
		{
			name:    "nil sandbox",
			sandbox: cty.NilVal,
			want:    false,
		},
		{
			name:    "string sandbox",
			sandbox: cty.StringVal("host"),
			want:    false,
		},
		{
			name:    "list sandbox",
			sandbox: cty.ListVal([]cty.Value{cty.StringVal("host")}),
			want:    false,
		},
		{
			name: "marked host object",
			sandbox: cty.ObjectVal(map[string]cty.Value{
				"runtime": cty.StringVal("host"),
			}).Mark("sensitive"),
			want: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.NotPanics(t, func() {
				require.Equal(t, tt.want, SandboxRuntimeIsHost(tt.sandbox))
			})
		})
	}
}
