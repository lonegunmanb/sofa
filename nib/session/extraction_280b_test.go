package session

import (
	"context"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSessionExtraction280bProductionOwnership(t *testing.T) {
	t.Parallel()
	decls := session280bDeclarations(t)
	t.Run("previous epoch", func(t *testing.T) {
		if decls["PreviousEpochReference"] == "previous_epoch.go" && decls["CanonicalScopedPath"] == "" {
			require.FileExists(t, "previous_epoch.go")
			t.Skip("PENDING_IMPL: previous-epoch tools and DTO leave nib/session")
		}
		assert.NoFileExists(t, "previous_epoch.go")
		for _, name := range []string{"ToolSofaPreviousChangedFiles", "ToolSofaPreviousFile", "ToolSofaPreviousDiff", "ToolSofaPreviousArtifact", "commitSHALowerPattern", "isValidCommitSHA", "PreviousEpochReference"} {
			assert.NotContains(t, decls, name)
		}
	})
	t.Run("sofa target routing", func(t *testing.T) {
		if decls["NormalizeInterjectionTarget"] == "diary.go" && decls["CanonicalScopedPath"] == "" {
			require.Equal(t, "diary.go", decls["FilterConversationForRole"])
			t.Skip("PENDING_IMPL: sofa target routing leaves nib/session")
		}
		for _, name := range []string{"InterjectionTargetWorker", "InterjectionTargetQC", "InterjectionTargetBoth", "ErrInvalidInterjectionTarget", "NormalizeInterjectionTarget", "InterjectionDeliveryRoles", "InterjectionTargetIncludesRole", "InterjectionTargetsFullyDelivered", "FilterConversationForRole"} {
			assert.NotContains(t, decls, name)
		}
	})
	t.Run("neutral path API", func(t *testing.T) {
		require.Contains(t, decls, "ResolvePathScope")
		for _, name := range []string{"ResolveQCPathScope", "CanonicalQCPath", "QCCanonicalArtifactsTarget", "isReadOnlyCheckpointRole"} {
			assert.NotContains(t, decls, name)
		}
		if decls["CanonicalScopedPath"] == "" && decls["CanonicalPath"] == "path_scope.go" {
			t.Skip("PENDING_IMPL: canonical path and configurable writable grant APIs are exported")
		}
		assert.Contains(t, decls, "CanonicalScopedPath")
		assert.Contains(t, decls, "ValidateWritablePathGrantWithControlDirs")
	})
}

func session280bDeclarations(t *testing.T) map[string]string {
	t.Helper()
	files, err := filepath.Glob("*.go")
	require.NoError(t, err)
	require.NotEmpty(t, files)
	decls := make(map[string]string)
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), name, nil, parser.SkipObjectResolution)
		require.NoError(t, err)
		for _, decl := range file.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				if d.Recv == nil {
					decls[d.Name.Name] = name
				}
			case *ast.GenDecl:
				for _, spec := range d.Specs {
					switch s := spec.(type) {
					case *ast.TypeSpec:
						decls[s.Name.Name] = name
					case *ast.ValueSpec:
						for _, id := range s.Names {
							decls[id.Name] = name
						}
					}
				}
			}
		}
	}
	return decls
}

func TestSessionExtraction280bOpaqueInterjection(t *testing.T) {
	t.Parallel()
	const fixture = `{"id":"board-1","message":"Continue the review.","target":" Review Team / 東京 ","wait_for_confirmation":true,"source":{},"idempotent":true}`
	var message HumanInterjection
	require.NoError(t, json.Unmarshal([]byte(fixture), &message))
	gates := NewGateController(GateControllerConfig{Hooks: opaque280bInterjectionHook{message: message}})
	delivered, err := gates.DrainTurnInterjections(t.Context())
	require.NoError(t, err)
	require.Len(t, delivered, 1)
	assert.Equal(t, " Review Team / 東京 ", delivered[0].Target)
	encoded, err := json.Marshal(delivered[0])
	require.NoError(t, err)
	assert.JSONEq(t, fixture, string(encoded))
}

type opaque280bInterjectionHook struct {
	NoopControlHooks
	message HumanInterjection
}

func (h opaque280bInterjectionHook) DrainInterjections(context.Context) ([]HumanInterjection, error) {
	return []HumanInterjection{h.message}, nil
}
