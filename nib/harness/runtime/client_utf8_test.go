package runtime

import (
	"context"
	"testing"

	"github.com/hashicorp/go-plugin"
	"github.com/lonegunmanb/sofa/nib/grpcutf8"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

func TestPrepareClientConfigDoesNotDuplicateHarnessSanitizers(t *testing.T) {
	t.Parallel()

	base := baseClientConfig(OpenerOptions{})
	require.Len(t, base.GRPCDialOptions, 2)

	builtIn, err := prepareClientConfigBase(context.Background(), base, false)
	require.NoError(t, err)
	assert.Len(t, builtIn.GRPCDialOptions, 2, "built-in openers must not append the sanitizers a second time")
	assert.NotSame(t, base, builtIn)

	execCfg := ExecClientConfig(ExecRunnerSpec{}, OpenerOptions{})
	require.Len(t, execCfg.GRPCDialOptions, 2)

	empty, err := prepareClientConfigBase(context.Background(), &plugin.ClientConfig{}, true)
	require.NoError(t, err)
	assert.Len(t, empty.GRPCDialOptions, 2, "externally supplied empty configs still get both sanitizer chains")

	custom := &plugin.ClientConfig{GRPCDialOptions: []grpc.DialOption{
		grpc.WithChainUnaryInterceptor(grpcutf8.UnaryClientInterceptor()),
	}}
	external, err := prepareClientConfigBase(context.Background(), custom, true)
	require.NoError(t, err)
	assert.Len(t, custom.GRPCDialOptions, 1, "caller config must never be mutated")
	assert.Len(t, external.GRPCDialOptions, 3, "external configs receive exactly one unary and one stream chain option")

	_, err = prepareClientConfigBase(context.Background(), nil, true)
	require.Error(t, err)
}
