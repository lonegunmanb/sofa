package webui

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestBuildWebUICommandRecoversInterruptedSwap(t *testing.T) {
	t.Parallel()
	root := filepath.Join(t.TempDir(), "checkout with spaces")
	binDir := filepath.Join(root, "bin")
	for _, dir := range []string{
		binDir,
		filepath.Join(root, "nib", "web"),
		filepath.Join(root, "nib", "webui", ".dist-backup"),
		filepath.Join(root, "nib", "webui", ".dist-stage"),
	} {
		require.NoError(t, os.MkdirAll(dir, 0o750))
	}
	writeBuildFixtureFile(t, filepath.Join(root, "nib", "web", "package.json"), []byte("{}"))
	writeBuildFixtureFile(t, filepath.Join(root, "nib", "webui", "handler.go"), []byte("package webui\n"))
	keepBytes := []byte("original placeholder\n")
	writeBuildFixtureFile(t, filepath.Join(root, "nib", "webui", ".dist-backup", ".keep"), keepBytes)
	writeBuildFixtureFile(t, filepath.Join(root, "nib", "webui", ".dist-backup", "index.html"), []byte("old index\n"))
	writeBuildFixtureFile(t, filepath.Join(root, "nib", "webui", ".dist-stage", "index.html"), []byte("interrupted index\n"))
	writeNPMStub(t, binDir)

	builder, err := filepath.Abs(filepath.Join("..", "scripts", "build-webui.go"))
	require.NoError(t, err)
	cmd := exec.CommandContext(context.Background(), "go", "run", builder)
	cmd.Dir = root
	cmd.Env = buildFixtureEnv(binDir, "off")
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, string(output))

	index, err := os.ReadFile(filepath.Join(root, "nib", "webui", "dist", "index.html"))
	require.NoError(t, err)
	require.Equal(t, "new index", strings.TrimSpace(string(index)))
	keep, err := os.ReadFile(filepath.Join(root, "nib", "webui", "dist", ".keep"))
	require.NoError(t, err)
	require.Equal(t, keepBytes, keep)
	_, statErr := os.Stat(filepath.Join(root, "nib", "webui", ".dist-backup"))
	require.ErrorIs(t, statErr, os.ErrNotExist)

	recorded, err := os.ReadFile(filepath.Join(root, "npm-args.txt"))
	require.NoError(t, err)
	expectedArgs := "--prefix " + filepath.Join("nib", "web") + " run build"
	require.Equal(t, expectedArgs, strings.TrimSpace(string(recorded)))
}

func writeBuildFixtureFile(t *testing.T, path string, data []byte) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, data, 0o644))
}

func writeNPMStub(t *testing.T, binDir string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		script := "@echo off\r\n" +
			"setlocal\r\n" +
			"echo %* > npm-args.txt\r\n" +
			"if not \"%~1\"==\"--prefix\" exit /b 11\r\n" +
			"if not \"%~2\"==\"nib\\web\" exit /b 12\r\n" +
			"if not \"%~3\"==\"run\" exit /b 13\r\n" +
			"if not \"%~4\"==\"build\" exit /b 14\r\n" +
			"if not exist nib\\web\\dist mkdir nib\\web\\dist\r\n" +
			"echo new index> nib\\web\\dist\\index.html\r\n"
		writeBuildFixtureFile(t, filepath.Join(binDir, "npm.cmd"), []byte(script))
		return
	}
	script := "#!/bin/sh\n" +
		"set -eu\n" +
		"printf '%s\\n' \"$*\" > npm-args.txt\n" +
		"[ \"${1-}\" = \"--prefix\" ] || exit 11\n" +
		"[ \"${2-}\" = \"nib/web\" ] || exit 12\n" +
		"[ \"${3-}\" = \"run\" ] || exit 13\n" +
		"[ \"${4-}\" = \"build\" ] || exit 14\n" +
		"mkdir -p nib/web/dist\n" +
		"printf 'new index\\n' > nib/web/dist/index.html\n"
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "npm"), []byte(script), 0o755))
}

func buildFixtureEnv(binDir string, moduleMode string) []string {
	overrides := map[string]string{
		"PATH":        binDir + string(os.PathListSeparator) + os.Getenv("PATH"),
		"GOWORK":      "off",
		"GO111MODULE": moduleMode,
	}
	upper := make(map[string]string, len(overrides))
	for key, value := range overrides {
		upper[strings.ToUpper(key)] = value
	}
	env := make([]string, 0, len(os.Environ())+len(overrides))
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if _, replaced := upper[strings.ToUpper(key)]; replaced {
			continue
		}
		env = append(env, entry)
	}
	for key, value := range overrides {
		env = append(env, key+"="+value)
	}
	return env
}
