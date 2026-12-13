package model_test

import (
	"context"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const modelImportPath = "github.com/lonegunmanb/sofa/nib/model"

func TestModelDependsOnlyOnStandardLibrary(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	cmd := exec.CommandContext(ctx, "go", "list", "-deps", "-f",
		`{{if and (not .Standard) (ne .ImportPath "`+modelImportPath+`")}}{{.ImportPath}}{{end}}`, ".")
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, string(output))

	for _, line := range strings.Split(strings.TrimSpace(string(output)), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		t.Errorf("nib/model must not depend on non-standard package %q", line)
	}
}
