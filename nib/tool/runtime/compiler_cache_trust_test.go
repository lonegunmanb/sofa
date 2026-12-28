package runtime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	goruntime "runtime"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeToolBuild struct {
	payload []byte
	calls   atomic.Int32
}

func (f *fakeToolBuild) build(_ context.Context, _ string, _ []string, args ...string) error {
	f.calls.Add(1)
	if len(args) == 0 {
		return errors.New("missing go arguments")
	}
	if args[0] == "get" {
		return nil
	}
	if args[0] != "build" {
		return errors.New("unexpected go command")
	}
	outPath := ""
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "-o" {
			outPath = args[i+1]
			break
		}
	}
	if outPath == "" {
		return errors.New("missing build output path")
	}
	return os.WriteFile(outPath, f.payload, 0o755)
}

func trustedCacheTestSpec() ToolSpecDTO {
	return ToolSpecDTO{
		ID:     "trusted-test-tool",
		Kind:   "go",
		Source: "func main() {}",
	}
}

func setCacheBaseEnv(t *testing.T, base string) {
	t.Helper()
	t.Setenv("HOME", base)
	t.Setenv("XDG_CACHE_HOME", base)
	t.Setenv("LOCALAPPDATA", base)
}

func TestCompilerDefaultCacheDirIsPrivatePerAccountNamespace(t *testing.T) {
	baseA := filepath.Join(t.TempDir(), "cache-a")
	baseB := filepath.Join(t.TempDir(), "cache-b")
	require.NoError(t, os.MkdirAll(baseA, 0o700))
	require.NoError(t, os.MkdirAll(baseB, 0o700))

	setCacheBaseEnv(t, baseA)
	firstBuild := &fakeToolBuild{payload: []byte("binary-a")}
	firstCompiler := NewCompiler(CompilerOptions{BuildFunc: firstBuild.build})
	firstDir := filepath.Clean(firstCompiler.cacheDir)
	require.NotEqual(t, filepath.Join(os.TempDir(), "sofa-tool-cache"), firstDir)
	require.Contains(t, firstDir, filepath.Clean(baseA))

	compiledA, err := firstCompiler.Compile(context.Background(), trustedCacheTestSpec())
	require.NoError(t, err)
	assert.Equal(t, int32(1), firstBuild.calls.Load())
	infoA, err := os.Stat(firstCompiler.cacheDir)
	require.NoError(t, err)
	if goruntime.GOOS != "windows" {
		assert.Equal(t, os.FileMode(compilerCacheRootMode), infoA.Mode().Perm())
	}

	hitBuild := &fakeToolBuild{payload: []byte("binary-a")}
	hitCompiler := NewCompiler(CompilerOptions{BuildFunc: hitBuild.build})
	require.Equal(t, firstDir, filepath.Clean(hitCompiler.cacheDir))
	hitA, err := hitCompiler.Compile(context.Background(), trustedCacheTestSpec())
	require.NoError(t, err)
	assert.Equal(t, compiledA.BinaryPath, hitA.BinaryPath)
	assert.Zero(t, hitBuild.calls.Load())

	setCacheBaseEnv(t, baseB)
	secondBuild := &fakeToolBuild{payload: []byte("binary-b")}
	secondCompiler := NewCompiler(CompilerOptions{BuildFunc: secondBuild.build})
	secondDir := filepath.Clean(secondCompiler.cacheDir)
	require.Contains(t, secondDir, filepath.Clean(baseB))
	require.NotEqual(t, firstDir, secondDir)

	compiledB, err := secondCompiler.Compile(context.Background(), trustedCacheTestSpec())
	require.NoError(t, err)
	assert.Equal(t, int32(1), secondBuild.calls.Load())
	assert.NotEqual(t, compiledA.BinaryPath, compiledB.BinaryPath)
}

func TestTempCompilerCacheDirIsPerAccountNamespace(t *testing.T) {
	first := tempCompilerCacheDir(1000)
	second := tempCompilerCacheDir(1001)
	assert.NotEqual(t, first, second)
	assert.NotEqual(t, filepath.Join(os.TempDir(), "sofa-tool-cache"), first)
	assert.Contains(t, filepath.Base(first), "1000")
	assert.Contains(t, filepath.Base(second), "1001")
}

func TestCompilerRejectsUntrustedCacheRoot(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("POSIX ownership and mode semantics do not apply on Windows")
	}

	t.Run("world writable root", func(t *testing.T) {
		cacheDir := filepath.Join(t.TempDir(), "untrusted-cache")
		require.NoError(t, os.Mkdir(cacheDir, 0o777))
		require.NoError(t, os.Chmod(cacheDir, 0o777))
		build := &fakeToolBuild{payload: []byte("untrusted")}
		compiler := NewCompiler(CompilerOptions{CacheDir: cacheDir, BuildFunc: build.build})
		_, err := compiler.Compile(context.Background(), trustedCacheTestSpec())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not owned and exclusively writable")
		assert.Zero(t, build.calls.Load())
	})

	t.Run("symlink root", func(t *testing.T) {
		target := t.TempDir()
		cacheLink := filepath.Join(t.TempDir(), "cache-link")
		require.NoError(t, os.Symlink(target, cacheLink))
		build := &fakeToolBuild{payload: []byte("untrusted")}
		compiler := NewCompiler(CompilerOptions{CacheDir: cacheLink, BuildFunc: build.build})
		_, err := compiler.Compile(context.Background(), trustedCacheTestSpec())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "must not be a symlink")
		assert.Zero(t, build.calls.Load())
	})

	t.Run("untrusted parent", func(t *testing.T) {
		parent := filepath.Join(t.TempDir(), "shared-parent")
		require.NoError(t, os.Mkdir(parent, 0o777))
		require.NoError(t, os.Chmod(parent, 0o777))
		cacheDir := filepath.Join(parent, "cache")
		build := &fakeToolBuild{payload: []byte("untrusted")}
		compiler := NewCompiler(CompilerOptions{CacheDir: cacheDir, BuildFunc: build.build})
		_, err := compiler.Compile(context.Background(), trustedCacheTestSpec())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "cache parent directory")
		assert.Zero(t, build.calls.Load())
	})

	if os.Geteuid() == 0 {
		t.Run("other owner root", func(t *testing.T) {
			cacheDir := filepath.Join(t.TempDir(), "other-owner-cache")
			require.NoError(t, os.Mkdir(cacheDir, 0o700))
			otherUID := os.Geteuid() + 1
			if err := os.Chown(cacheDir, otherUID, otherUID); err != nil {
				t.Skipf("cannot chown test cache root: %v", err)
			}
			t.Cleanup(func() { _ = os.Chown(cacheDir, os.Geteuid(), os.Geteuid()) })
			build := &fakeToolBuild{payload: []byte("untrusted")}
			compiler := NewCompiler(CompilerOptions{CacheDir: cacheDir, BuildFunc: build.build})
			_, err := compiler.Compile(context.Background(), trustedCacheTestSpec())
			require.Error(t, err)
			assert.Contains(t, err.Error(), "not owned and exclusively writable")
			assert.Zero(t, build.calls.Load())
		})
	}
}

func TestCompilerRejectsUntrustedCacheEntryDir(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("POSIX ownership and mode semantics do not apply on Windows")
	}
	cacheDir := filepath.Join(t.TempDir(), "tool-cache")
	require.NoError(t, os.Mkdir(cacheDir, 0o700))
	spec := trustedCacheTestSpec()
	wrapped := GenerateGoToolWrapper(spec.Source)
	key := computeToolCacheKey(wrapped, nil, goruntime.GOOS, goruntime.GOARCH, normalizeGoVersion(""))
	keyDir := filepath.Join(cacheDir, key)
	require.NoError(t, os.Mkdir(keyDir, 0o777))
	require.NoError(t, os.Chmod(keyDir, 0o777))

	build := &fakeToolBuild{payload: []byte("untrusted")}
	compiler := NewCompiler(CompilerOptions{CacheDir: cacheDir, BuildFunc: build.build})
	_, err := compiler.Compile(context.Background(), spec)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not owned and exclusively writable")
	assert.Zero(t, build.calls.Load())
}

func TestCompilerRejectsUntrustedCachedBinary(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("POSIX ownership and mode semantics do not apply on Windows")
	}
	cacheDir := filepath.Join(t.TempDir(), "tool-cache")
	firstBuild := &fakeToolBuild{payload: []byte("trusted-binary")}
	firstCompiler := NewCompiler(CompilerOptions{CacheDir: cacheDir, BuildFunc: firstBuild.build})
	compiled, err := firstCompiler.Compile(context.Background(), trustedCacheTestSpec())
	require.NoError(t, err)
	require.Equal(t, int32(1), firstBuild.calls.Load())

	require.NoError(t, os.Chmod(compiled.BinaryPath, 0o777))
	secondBuild := &fakeToolBuild{payload: []byte("replacement")}
	secondCompiler := NewCompiler(CompilerOptions{CacheDir: cacheDir, BuildFunc: secondBuild.build})
	_, err = secondCompiler.Compile(context.Background(), trustedCacheTestSpec())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not owned and exclusively writable")
	assert.Zero(t, secondBuild.calls.Load())

	require.NoError(t, os.Chmod(compiled.BinaryPath, 0o755))
	decoy := filepath.Join(t.TempDir(), "decoy")
	require.NoError(t, os.WriteFile(decoy, []byte("decoy"), 0o755))
	require.NoError(t, os.Remove(compiled.BinaryPath))
	require.NoError(t, os.Symlink(decoy, compiled.BinaryPath))
	_, err = secondCompiler.Compile(context.Background(), trustedCacheTestSpec())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must not be a symlink")
	assert.Zero(t, secondBuild.calls.Load())
}

func TestStageToolsDirRejectsUntrustedSource(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("POSIX ownership and mode semantics do not apply on Windows")
	}

	t.Run("world writable source", func(t *testing.T) {
		srcDir := filepath.Join(t.TempDir(), "src")
		require.NoError(t, os.Mkdir(srcDir, 0o700))
		src := filepath.Join(srcDir, "tool")
		require.NoError(t, os.WriteFile(src, []byte("binary"), 0o777))
		require.NoError(t, os.Chmod(src, 0o777))
		dst := filepath.Join(t.TempDir(), "staged")
		err := StageToolsDir(context.Background(), dst, []CompiledTool{{
			ToolID:     "t",
			BinaryPath: src,
			TargetOS:   goruntime.GOOS,
		}})
		require.Error(t, err)
		assert.Contains(t, err.Error(), `stage tool "t"`)
		assert.Contains(t, err.Error(), "not owned and exclusively writable")
	})

	t.Run("symlink source", func(t *testing.T) {
		targetDir := filepath.Join(t.TempDir(), "target")
		require.NoError(t, os.Mkdir(targetDir, 0o700))
		target := filepath.Join(targetDir, "real")
		require.NoError(t, os.WriteFile(target, []byte("binary"), 0o755))
		srcDir := filepath.Join(t.TempDir(), "src")
		require.NoError(t, os.Mkdir(srcDir, 0o700))
		src := filepath.Join(srcDir, "tool")
		require.NoError(t, os.Symlink(target, src))
		dst := filepath.Join(t.TempDir(), "staged")
		err := StageToolsDir(context.Background(), dst, []CompiledTool{{
			ToolID:     "t",
			BinaryPath: src,
			TargetOS:   goruntime.GOOS,
		}})
		require.Error(t, err)
		assert.Contains(t, err.Error(), `stage tool "t"`)
		assert.Contains(t, err.Error(), "must not be a symlink")
	})
}

func TestCompilerAcceptsProtectedAdministratorStateDirLayout(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("POSIX ownership and mode semantics do not apply on Windows")
	}
	stateDir := filepath.Join(t.TempDir(), "var-lib-sofa")
	require.NoError(t, os.Mkdir(stateDir, 0o755))
	require.NoError(t, os.Chmod(stateDir, 0o755))
	if os.Geteuid() != 0 {
		// Root-owned /var/lib style ancestors require administrator privileges to construct in
		// an unprivileged test; the unprivileged layout still verifies protected-ancestor
		// acceptance when the state directory is not group/world writable.
		t.Log("running unprivileged; validating non-group/world-writable state-dir ancestor")
	}
	cacheDir := filepath.Join(stateDir, "tool-cache")
	require.NoError(t, os.Mkdir(cacheDir, compilerCacheRootMode))
	build := &fakeToolBuild{payload: []byte("state-dir-binary")}
	compiler := NewCompiler(CompilerOptions{CacheDir: cacheDir, BuildFunc: build.build})
	_, err := compiler.Compile(context.Background(), trustedCacheTestSpec())
	require.NoError(t, err)
	assert.Equal(t, int32(1), build.calls.Load())
}

func TestCompilerDefaultCacheFallsBackWhenUserCacheLocationIsUnusable(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("HOME/XDG_CACHE_HOME user cache resolution is Unix-specific")
	}
	tmpRoot := t.TempDir()
	t.Setenv("TMPDIR", tmpRoot) //nolint:tmgocheck // POSIX cache trust test redirects os.TempDir via TMPDIR
	blockingFile := filepath.Join(t.TempDir(), "not-a-directory")
	require.NoError(t, os.WriteFile(blockingFile, []byte("file"), 0o600))
	unusable := filepath.Join(blockingFile, "cache")
	setCacheBaseEnv(t, unusable)

	cacheDir := defaultCompilerCacheDir()
	assert.Contains(t, cacheDir, filepath.Clean(tmpRoot))
	assert.NotEqual(t, unusable, filepath.Clean(cacheDir))

	build := &fakeToolBuild{payload: []byte("fallback-binary")}
	compiler := NewCompiler(CompilerOptions{BuildFunc: build.build})
	require.Equal(t, filepath.Clean(cacheDir), filepath.Clean(compiler.cacheDir))
	_, err := compiler.Compile(context.Background(), trustedCacheTestSpec())
	require.NoError(t, err)
	assert.Equal(t, int32(1), build.calls.Load())
}

func TestCompilerRejectsPrivateStateDirUnderUntrustedHigherAncestor(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("POSIX ownership and mode semantics do not apply on Windows")
	}
	sharedParent := filepath.Join(t.TempDir(), "group-writable-volume")
	require.NoError(t, os.Mkdir(sharedParent, 0o777))
	require.NoError(t, os.Chmod(sharedParent, 0o777))
	stateDir := filepath.Join(sharedParent, "state")
	require.NoError(t, os.Mkdir(stateDir, 0o700))
	cacheDir := filepath.Join(stateDir, "tool-cache")
	require.NoError(t, os.Mkdir(cacheDir, compilerCacheRootMode))

	build := &fakeToolBuild{payload: []byte("untrusted-ancestor")}
	compiler := NewCompiler(CompilerOptions{CacheDir: cacheDir, BuildFunc: build.build})
	_, err := compiler.Compile(context.Background(), trustedCacheTestSpec())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cache parent directory")
	assert.Zero(t, build.calls.Load())
}
