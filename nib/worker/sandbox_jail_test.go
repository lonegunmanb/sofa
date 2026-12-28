package worker

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
)

func TestWorkerSandboxPolicyValidate(t *testing.T) {
	t.Run("zero value", func(t *testing.T) {
		err := (WorkerSandboxPolicy{}).Validate()
		require.NoError(t, err)
	})
	root := t.TempDir()
	t.Run("valid configured policy", func(t *testing.T) {
		err := sandboxPolicyFixture(root).Validate()
		require.NoError(t, err)
	})
	for name, path := range map[string]string{
		"space": " ", "relative": "relative/path", "root": filepath.VolumeName(root) + string(os.PathSeparator),
		"colon": filepath.Join(root, "a:b"), "newline": root + "\n", "CR": root + "\r", "NUL": root + "\x00",
	} {
		t.Run("scratch root/"+name, func(t *testing.T) {
			assertInvalidSandboxPolicy(t, WorkerSandboxPolicy{ScratchRoot: path})
		})
		t.Run("named host path/"+name, func(t *testing.T) {
			assertInvalidSandboxPolicy(t, WorkerSandboxPolicy{NamedHostMounts: map[string]NamedHostMountSpec{"cache": {HostPath: path, ReadOnly: true}}})
		})
	}
	t.Run("writable named host mount", func(t *testing.T) {
		assertInvalidSandboxPolicy(t, WorkerSandboxPolicy{NamedHostMounts: map[string]NamedHostMountSpec{"cache": {HostPath: root}}})
	})
	for _, key := range []string{"", "-cache", "cache/share", strings.Repeat("k", 65)} {
		t.Run(fmt.Sprintf("named host key %q", key), func(t *testing.T) {
			assertInvalidSandboxPolicy(t, WorkerSandboxPolicy{NamedHostMounts: map[string]NamedHostMountSpec{key: {HostPath: root, ReadOnly: true}}})
		})
	}
}

func TestWorkerSandboxPolicyValidateNamespaces(t *testing.T) {
	root := t.TempDir()
	for _, key := range []string{"", " ", " tenant", "tenant\t"} {
		t.Run(fmt.Sprintf("namespace %q", key), func(t *testing.T) {
			assertInvalidSandboxPolicy(t, WorkerSandboxPolicy{Namespaces: map[string]NamespaceSandboxPolicy{key: {AllowDockerNesting: true}}})
		})
	}
	for name, ns := range map[string]NamespaceSandboxPolicy{
		"unknown mount":     {AllowedNamedHostMounts: []string{"unknown"}},
		"empty mount":       {AllowedNamedHostMounts: []string{""}},
		"padded mount":      {AllowedNamedHostMounts: []string{"cache "}},
		"duplicate mount":   {AllowedNamedHostMounts: []string{"cache", "cache"}},
		"legacy runtime":    {AllowedRuntimes: []string{"kirk"}},
		"empty runtime":     {AllowedRuntimes: []string{""}},
		"padded runtime":    {AllowedRuntimes: []string{" docker"}},
		"duplicate runtime": {AllowedRuntimes: []string{"docker", "docker"}},
	} {
		t.Run(name, func(t *testing.T) {
			p := sandboxPolicyFixture(root)
			p.Namespaces["tenant"] = ns
			assertInvalidSandboxPolicy(t, p)
		})
	}
}

func assertInvalidSandboxPolicy(t *testing.T, p WorkerSandboxPolicy) {
	t.Helper()
	err := p.Validate()
	require.Error(t, err)
}

func sandboxPolicyFixture(root string) WorkerSandboxPolicy {
	return WorkerSandboxPolicy{
		ScratchRoot: root,
		NamedHostMounts: map[string]NamedHostMountSpec{
			"cache": {HostPath: filepath.Join(root, "cache"), ReadOnly: true},
			"bin":   {HostPath: filepath.Join(root, "bin"), ReadOnly: true},
		},
		Namespaces: map[string]NamespaceSandboxPolicy{
			"tenant": {AllowDockerNesting: true, AllowedNamedHostMounts: []string{"cache", "bin"}, AllowedRuntimes: []string{"podman", "host", "docker"}},
		},
	}
}

func mutateSandboxPolicy(p WorkerSandboxPolicy) {
	ns := p.Namespaces["tenant"]
	ns.AllowedNamedHostMounts[0] = "bypass"
	ns.AllowedRuntimes[0] = "kirk"
	p.Namespaces["other"] = NamespaceSandboxPolicy{AllowDockerNesting: true}
	delete(p.Namespaces, "tenant")
	p.NamedHostMounts["cache"] = NamedHostMountSpec{HostPath: "relative"}
}

func TestWorkerSandboxPolicyClone(t *testing.T) {
	root := t.TempDir()
	p := sandboxPolicyFixture(root)
	got := p.Clone()
	mutateSandboxPolicy(p)
	require.Equal(t, sandboxPolicyFixture(root), got)
}

func TestWorkerSandboxPolicyAdversarial(t *testing.T) {
	// Probe 1: N/A; policy is fixed at construction and has no update operation.
	// Probe 2: ConstructorCopy checks that mutation cannot grant a second namespace access.
	// Probe 3: ConstructorCopy checks the actual policy stored on the worker.
	// Probe 4: ConstructorRejectsInvalid checks rejection before returning a worker.
	// Probe 5: ConstructorCopy goes through NewTaskWorker; the jail tests use real disk entries.
	t.Run("ConstructorCopy", func(t *testing.T) {
		root := t.TempDir()
		policy := sandboxPolicyFixture(root)
		w := newTestWorkerWithOptions(t, &fakeRegistry{}, &fakeTasks{}, nil, func(opts *Options) { opts.SandboxPolicy = policy })
		mutateSandboxPolicy(policy)
		got := w.opts.SandboxPolicy
		require.Equal(t, sandboxPolicyFixture(root), got)
	})
	t.Run("ConstructorRejectsInvalid", func(t *testing.T) {
		p := WorkerSandboxPolicy{ScratchRoot: "relative"}
		w, err := NewTaskWorker(Options{Registry: &fakeRegistry{}, Tasks: &fakeTasks{}, SandboxPolicy: p})
		if w != nil {
			t.Cleanup(w.Stop)
		}
		require.Error(t, err)
		require.Nil(t, w)
	})
}

func TestExtractWorkerRuntimes(t *testing.T) {
	attrs := map[string]string{"runtime": " Podman,HOST,nerdctl,podman,kirk,Docker, unknown,KataContainer, , host "}
	for name, tc := range map[string]struct {
		attrs     map[string]string
		allowHost bool
		want      []string
	}{
		"disabled host":    {attrs, false, []string{"docker", "katacontainer", "nerdctl", "podman"}},
		"enabled host":     {attrs, true, []string{"docker", "host", "katacontainer", "nerdctl", "podman"}},
		"absent attribute": {nil, false, nil},
	} {
		t.Run(name, func(t *testing.T) {
			got := ExtractWorkerRuntimes(tc.attrs, tc.allowHost)
			if len(tc.want) == 0 {
				require.Empty(t, got)
				return
			}
			require.Equal(t, tc.want, got)
		})
	}
}

func TestResolveNamespacePolicy(t *testing.T) {
	p := sandboxPolicyFixture(t.TempDir())
	for _, ns := range []string{"", " ", "tenant "} {
		tweaked := WorkerSandboxPolicy{Namespaces: map[string]NamespaceSandboxPolicy{ns: p.Namespaces["tenant"]}} // An exact malformed key cannot grant access.
		t.Run(fmt.Sprintf("invalid namespace %q", ns), func(t *testing.T) {
			_, err := tweaked.ResolveNamespacePolicy(ns, []string{"docker"}, true)
			require.ErrorIs(t, err, executor.ErrSandboxPermissionDenied)
		})
	}
	p.Namespaces["inherit"] = NamespaceSandboxPolicy{}
	workerRuntimes := []string{"podman", "nerdctl", "host", "docker"}
	for name, tc := range map[string]struct {
		ns        string
		supported []string
		allowHost bool
		want      ResolvedNamespacePolicy
	}{
		"unconfigured namespace":              {"other", workerRuntimes, false, ResolvedNamespacePolicy{AllowedRuntimes: []string{"docker", "nerdctl", "podman"}}},
		"inherit and allow host":              {"inherit", workerRuntimes, true, ResolvedNamespacePolicy{AllowedRuntimes: []string{"docker", "host", "nerdctl", "podman"}}},
		"intersection and strip host":         {"tenant", workerRuntimes, false, ResolvedNamespacePolicy{true, []string{"bin", "cache"}, []string{"docker", "podman"}}},
		"empty intersection does not inherit": {"tenant", []string{"nerdctl", "host"}, false, ResolvedNamespacePolicy{true, []string{"bin", "cache"}, nil}},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := p.ResolveNamespacePolicy(tc.ns, tc.supported, tc.allowHost)
			require.NoError(t, err)
			require.Equal(t, tc.want.AllowDockerNesting, got.AllowDockerNesting)
			require.Equal(t, tc.want.AllowedNamedHostMounts, got.AllowedNamedHostMounts)
			if len(tc.want.AllowedRuntimes) == 0 {
				require.Empty(t, got.AllowedRuntimes)
				return
			}
			require.Equal(t, tc.want.AllowedRuntimes, got.AllowedRuntimes)
		})
	}
}

func TestAllocateScratchDir(t *testing.T) {
	root := t.TempDir()
	for name, ids := range map[string][2]string{
		"dot and length":      {"CON.foo", strings.Repeat("x", 40)},
		"empty slug fallback": {"---", "..."},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := AllocateScratchDir(root, ids[0], ids[1], 12, 34)
			require.NoError(t, err)
			taskDir := filepath.Dir(got)
			nsDir := filepath.Dir(taskDir)
			require.Equal(t, root, filepath.Dir(nsDir))
			require.Equal(t, "g12-a34", filepath.Base(got))
			assertScratchSlug(t, filepath.Base(nsDir), ids[0])
			assertScratchSlug(t, filepath.Base(taskDir), ids[1])
			if name == "empty slug fallback" {
				require.True(t, strings.HasPrefix(filepath.Base(nsDir), "id-"))
			}
			assertPrivateScratchDir(t, got)
		})
	}
}

func TestAllocateScratchDirRestoresPrivateModeOnReuse(t *testing.T) {
	root := t.TempDir()
	attemptDir := filepath.Join(root, "team-"+scratchIDHash("team"), "task-"+scratchIDHash("task"), "g1-a1")
	require.NoError(t, os.MkdirAll(attemptDir, 0o700))
	before, err := os.Lstat(attemptDir)
	require.NoError(t, err)
	if runtime.GOOS != "windows" {
		require.NoError(t, os.Chmod(attemptDir, 0o755))
		before, err = os.Lstat(attemptDir)
		require.NoError(t, err)
		require.Equal(t, os.FileMode(0o755), before.Mode().Perm())
	}
	got, err := AllocateScratchDir(root, "team", "task", 1, 1)
	require.NoError(t, err)
	require.Equal(t, attemptDir, got)
	assertPrivateScratchDir(t, got)
	after, err := os.Lstat(got)
	require.NoError(t, err)
	require.True(t, os.SameFile(before, after), "allocation must reuse the existing directory")
}

func TestAllocateScratchDirScopeIsolation(t *testing.T) {
	root := t.TempDir()
	got, err := AllocateScratchDir(root, "team.a", "same-task", 1, 1)
	other, otherErr := AllocateScratchDir(root, "team-a", "same-task", 1, 1)
	next, nextErr := AllocateScratchDir(root, "team.a", "same-task", 1, 2)
	require.NoError(t, err)
	require.NoError(t, otherErr)
	require.NoError(t, nextErr)
	require.NotEqual(t, filepath.Dir(filepath.Dir(got)), filepath.Dir(filepath.Dir(other)))
	require.Equal(t, filepath.Dir(got), filepath.Dir(next))
	require.NotEqual(t, got, next)
}

func assertScratchSlug(t *testing.T, got, input string) {
	t.Helper()
	require.Regexp(t, `^[A-Za-z0-9_][A-Za-z0-9_-]{0,31}-[0-9a-f]{8}$`, got)
	require.True(t, strings.HasSuffix(got, "-"+scratchIDHash(input)), "slug %q must carry the hash of %q", got, input)
}

func scratchIDHash(id string) string {
	sum := sha256.Sum256([]byte(id))
	return fmt.Sprintf("%x", sum[:4])
}

func assertPrivateScratchDir(t *testing.T, dir string) {
	t.Helper()
	info, err := os.Lstat(dir)
	require.NoError(t, err)
	require.True(t, info.IsDir())
	if runtime.GOOS != "windows" {
		require.Equal(t, os.FileMode(0o700), info.Mode().Perm())
	}
}

func TestAllocateScratchDirRejectsInvalidInputs(t *testing.T) {
	root := t.TempDir()
	for name, args := range map[string][3]string{
		"empty namespace": {root, "", "task"}, "padded namespace": {root, " team", "task"},
		"empty task": {root, "team", ""}, "padded task": {root, "team", "task "},
		"relative root": {"relative", "team", "task"}, "root with colon": {filepath.Join(root, "bad:root"), "team", "task"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := AllocateScratchDir(args[0], args[1], args[2], 1, 1)
			require.ErrorIs(t, err, executor.ErrSandboxInvalidArgument)
		})
	}
}

func TestAllocateScratchDirRejectsSymlinks(t *testing.T) {
	for _, where := range []string{"scratch root", "namespace component", "task component"} {
		t.Run(where, func(t *testing.T) {
			root, outside := t.TempDir(), t.TempDir()
			marker := filepath.Join(outside, "keep")
			require.NoError(t, os.WriteFile(marker, []byte("unchanged"), 0o600))
			nsDir := filepath.Join(root, "team-"+scratchIDHash("team"))
			switch where {
			case "scratch root":
				root = filepath.Join(root, "link")
				makeScratchDirLink(t, outside, root)
			case "namespace component":
				makeScratchDirLink(t, outside, nsDir)
			case "task component":
				require.NoError(t, os.Mkdir(nsDir, 0o700))
				makeScratchDirLink(t, outside, filepath.Join(nsDir, "task-"+scratchIDHash("task")))
			}
			_, err := AllocateScratchDir(root, "team", "task", 1, 1)
			require.ErrorIs(t, err, executor.ErrSandboxPermissionDenied)
			entries, readErr := os.ReadDir(outside)
			require.NoError(t, readErr)
			require.Len(t, entries, 1)
			require.Equal(t, "keep", entries[0].Name())
			got, readErr := os.ReadFile(marker)
			require.NoError(t, readErr)
			require.Equal(t, "unchanged", string(got))
		})
	}
}

func TestAllocateScratchDirRejectsSymlinkAtAttempt(t *testing.T) {
	fixture := t.TempDir()
	root, target := filepath.Join(fixture, "scratch"), filepath.Join(fixture, "target")
	taskDir := filepath.Join(root, "team-"+scratchIDHash("team"), "task-"+scratchIDHash("task"))
	require.NoError(t, os.MkdirAll(taskDir, 0o700))
	require.NoError(t, os.Mkdir(target, 0o700))
	require.NoError(t, os.Chmod(target, 0o755))
	before, err := os.Stat(target)
	require.NoError(t, err)
	makeScratchDirLink(t, target, filepath.Join(taskDir, "g1-a1"))
	_, err = AllocateScratchDir(root, "team", "task", 1, 1)
	require.ErrorIs(t, err, executor.ErrSandboxPermissionDenied)
	after, err := os.Stat(target)
	require.NoError(t, err)
	require.Equal(t, before.Mode(), after.Mode())
}

func makeScratchDirLink(t *testing.T, target, link string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		cmd := exec.CommandContext(t.Context(), "cmd", "/c", "mklink", "/J", link, target)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "create directory junction %q -> %q: %s", link, target, out)
		return
	}
	require.NoError(t, os.Symlink(target, link))
}

type scratchTestFileInfo struct {
	mode os.FileMode
}

func (scratchTestFileInfo) Name() string        { return "entry" }
func (scratchTestFileInfo) Size() int64         { return 0 }
func (f scratchTestFileInfo) Mode() fs.FileMode { return f.mode }
func (scratchTestFileInfo) ModTime() time.Time  { return time.Time{} }
func (f scratchTestFileInfo) IsDir() bool       { return f.mode.IsDir() }
func (scratchTestFileInfo) Sys() any            { return nil }

func TestResolveScratchSubpath(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "one-file")
	require.NoError(t, os.WriteFile(file, []byte("unchanged"), 0o600))
	for name, tc := range map[string]struct {
		rel, want string
		mkdir     bool
		wantErr   error
	}{
		"dot":                             {".", root, false, nil},
		"dot slash":                       {"./", root, true, nil},
		"clean path":                      {"a//./b/", filepath.Join(root, "a", "b"), true, nil},
		"missing directory without mkdir": {"missing/leaf", filepath.Join(root, "missing", "leaf"), false, nil},
		"regular file with mkdir enabled": {"one-file", file, true, nil},
		"non-directory intermediate":      {"one-file/child", "", true, executor.ErrSandboxInvalidArgument},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := ResolveScratchSubpath(root, tc.rel, tc.mkdir)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
			switch name {
			case "missing directory without mkdir":
				_, err = os.Lstat(filepath.Join(root, "missing"))
				require.ErrorIs(t, err, os.ErrNotExist)
			case "clean path":
				assertPrivateScratchDir(t, got)
				assertPrivateScratchDir(t, filepath.Dir(got))
			case "regular file with mkdir enabled":
				raw, err := os.ReadFile(got)
				require.NoError(t, err)
				require.Equal(t, "unchanged", string(raw))
			}
		})
	}
}

func TestResolveScratchSubpathRejectsInvalidPaths(t *testing.T) {
	root := t.TempDir()
	for name, rel := range map[string]string{
		"empty": "", "whitespace": " ", "absolute": "/absolute", "colon": "target:opts", "drive": "C:/folder",
		"backslash": `a\b`, "NUL": "a\x00b", "CR": "a\rb", "LF": "a\nb", "parent": "../target",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ResolveScratchSubpath(root, rel, true)
			require.ErrorIs(t, err, executor.ErrSandboxInvalidArgument)
		})
	}
	file := filepath.Join(root, "a-file")
	require.NoError(t, os.WriteFile(file, nil, 0o600))
	for name, dir := range map[string]string{"relative": "relative", "missing": filepath.Join(root, "absent"), "file": file} {
		t.Run("scratch root/"+name, func(t *testing.T) {
			_, err := ResolveScratchSubpath(dir, ".", false)
			require.ErrorIs(t, err, executor.ErrSandboxInvalidArgument)
		})
	}
}

func TestResolveScratchSubpathRejectsControlBytesInRoot(t *testing.T) {
	root := t.TempDir()
	for name, control := range map[string]byte{"NUL": '\x00', "CR": '\r', "LF": '\n'} {
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join(root, "a"+string(control)+"b")
			if runtime.GOOS != "windows" && control != 0 {
				// An existing directory ensures Lstat cannot reject the fixture for us.
				require.NoError(t, os.Mkdir(dir, 0o700))
			}
			_, err := ResolveScratchSubpath(dir, ".", false)
			require.ErrorIs(t, err, executor.ErrSandboxInvalidArgument)
		})
	}
}

func TestResolveScratchSubpathRejectsSymlinks(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	inside := filepath.Join(root, "inside")
	require.NoError(t, os.Mkdir(inside, 0o700))
	require.NoError(t, os.Mkdir(filepath.Join(root, "target"), 0o700))
	require.NoError(t, os.Mkdir(filepath.Join(outside, "target"), 0o700))
	marker := filepath.Join(outside, "target", "keep")
	require.NoError(t, os.WriteFile(marker, []byte("unchanged"), 0o600))
	makeScratchDirLink(t, outside, filepath.Join(root, "exterior"))
	makeScratchDirLink(t, inside, filepath.Join(root, "interior"))
	makeScratchDirLink(t, inside, filepath.Join(outside, "linked-root"))
	for name, tc := range map[string]struct {
		dir, rel string
		want     error
	}{
		"scratch root itself for dot":   {filepath.Join(outside, "linked-root"), ".", executor.ErrSandboxPermissionDenied},
		"scratch root itself for child": {filepath.Join(outside, "linked-root"), "new", executor.ErrSandboxPermissionDenied},
		"outside leaf":                  {root, "exterior", executor.ErrSandboxPermissionDenied},
		"inside leaf":                   {root, "interior", executor.ErrSandboxPermissionDenied},
		"ancestor":                      {root, "exterior/target/new", executor.ErrSandboxPermissionDenied},
		"parent before cleaning":        {root, "interior/../target", executor.ErrSandboxInvalidArgument},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ResolveScratchSubpath(tc.dir, tc.rel, true)
			require.ErrorIs(t, err, tc.want)
			for _, dir := range []string{inside, filepath.Join(outside, "target")} {
				_, statErr := os.Lstat(filepath.Join(dir, "new"))
				require.ErrorIs(t, statErr, os.ErrNotExist)
			}
			got, readErr := os.ReadFile(marker)
			require.NoError(t, readErr)
			require.Equal(t, "unchanged", string(got))
		})
	}
}

func TestResolveScratchSubpathUnixSocket(t *testing.T) {
	require.NoError(t, validateScratchSubpathEntry(scratchTestFileInfo{mode: os.ModeSocket}, true))
	err := validateScratchSubpathEntry(scratchTestFileInfo{mode: os.ModeSocket}, false)
	require.ErrorIs(t, err, executor.ErrSandboxInvalidArgument)
	// Keep the path short enough for sockaddr_un even with long Go test names.
	root, err := os.MkdirTemp("", "u")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(root)) })
	socket := filepath.Join(root, "s.sock")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		if runtime.GOOS == "windows" {
			return
		}
		require.NoError(t, err)
	}
	t.Cleanup(func() { require.NoError(t, listener.Close()) })
	info, err := os.Lstat(socket)
	require.NoError(t, err)
	require.NotZero(t, info.Mode()&os.ModeSocket)
	got, err := ResolveScratchSubpath(root, "s.sock", true)
	require.NoError(t, err)
	require.Equal(t, socket, got)
	after, err := os.Lstat(got)
	require.NoError(t, err)
	require.True(t, os.SameFile(info, after))
}

func TestResolveScratchSubpathRejectsFIFO(t *testing.T) {
	for _, mode := range []os.FileMode{os.ModeNamedPipe, os.ModeDevice, os.ModeCharDevice} {
		err := validateScratchSubpathEntry(scratchTestFileInfo{mode: mode}, true)
		require.ErrorIs(t, err, executor.ErrSandboxInvalidArgument)
	}
	err := validateScratchSubpathEntry(scratchTestFileInfo{mode: os.ModeNamedPipe}, false)
	require.ErrorIs(t, err, executor.ErrSandboxInvalidArgument)
	if runtime.GOOS == "windows" {
		return
	}
	mkfifo, err := exec.LookPath("mkfifo")
	if err != nil {
		return
	}
	root := t.TempDir()
	fifo := filepath.Join(root, "pipe")
	out, err := exec.CommandContext(t.Context(), mkfifo, fifo).CombinedOutput()
	require.NoError(t, err, "%s", out)
	before, err := os.Lstat(fifo)
	require.NoError(t, err)
	require.NotZero(t, before.Mode()&os.ModeNamedPipe)
	for _, createMissingDir := range []bool{false, true} {
		t.Run(fmt.Sprintf("createMissingDir=%t", createMissingDir), func(t *testing.T) {
			_, err := ResolveScratchSubpath(root, "pipe", createMissingDir)
			require.ErrorIs(t, err, executor.ErrSandboxInvalidArgument)
			after, err := os.Lstat(fifo)
			require.NoError(t, err)
			require.NotZero(t, after.Mode()&os.ModeNamedPipe)
			require.True(t, os.SameFile(before, after))
		})
	}
}

func TestValidateContainerMounts(t *testing.T) {
	root, cache := t.TempDir(), t.TempDir()
	mounts := []executor.ContainerMount{
		{HostSubpath: "new/leaf", ContainerPath: "/mnt//./scratch/"},
		{NamedMount: "cache", ContainerPath: "/mnt/cache", ReadOnly: true},
		{HostSubpath: ".", ContainerPath: "/.nib/engine-tls/data", ReadOnly: true},
		{HostSubpath: ".", ContainerPath: "/.nib/llm-proxy.sock-extra"},
	}
	ns := ResolvedNamespacePolicy{AllowedNamedHostMounts: []string{"cache"}}
	named := map[string]NamedHostMountSpec{"cache": {HostPath: cache, ReadOnly: true}}
	got, err := ValidateContainerMounts(mounts, root, ns, named, false)
	require.NoError(t, err)
	require.ElementsMatch(t, []sandboxruntime.BindMount{
		{Source: filepath.Join(root, "new", "leaf"), Target: "/mnt/scratch"},
		{Source: cache, Target: "/mnt/cache", ReadOnly: true},
		{Source: root, Target: "/.nib/engine-tls/data", ReadOnly: true},
		{Source: root, Target: "/.nib/llm-proxy.sock-extra"},
	}, got)
	assertPrivateScratchDir(t, filepath.Join(root, "new", "leaf"))
}

func TestValidateContainerMountsRejectsUnauthorizedSources(t *testing.T) {
	root := t.TempDir()
	ns := ResolvedNamespacePolicy{AllowedNamedHostMounts: []string{"cache", "unknown"}}
	named := map[string]NamedHostMountSpec{
		"cache":   {HostPath: t.TempDir(), ReadOnly: true},
		"blocked": {HostPath: t.TempDir(), ReadOnly: true},
	}
	for name, tc := range map[string]struct {
		mount executor.ContainerMount
		want  error
	}{
		"neither source":               {executor.ContainerMount{}, executor.ErrSandboxInvalidArgument},
		"both sources":                 {executor.ContainerMount{HostSubpath: ".", NamedMount: "cache", ReadOnly: true}, executor.ErrSandboxInvalidArgument},
		"named mount writable":         {executor.ContainerMount{NamedMount: "cache"}, executor.ErrSandboxPermissionDenied},
		"named mount not granted":      {executor.ContainerMount{NamedMount: "blocked", ReadOnly: true}, executor.ErrSandboxPermissionDenied},
		"granted mount not configured": {executor.ContainerMount{NamedMount: "unknown", ReadOnly: true}, executor.ErrSandboxPermissionDenied},
		"scratch source colon":         {executor.ContainerMount{HostSubpath: "a:b"}, executor.ErrSandboxInvalidArgument},
	} {
		t.Run(name, func(t *testing.T) {
			tc.mount.ContainerPath = "/mnt/data"
			_, err := ValidateContainerMounts([]executor.ContainerMount{tc.mount}, root, ns, named, false)
			require.ErrorIs(t, err, tc.want)
		})
	}
}

func TestValidateContainerMountsRejectsInvalidScratchEntries(t *testing.T) {
	t.Run("directory symlink", func(t *testing.T) {
		root, target := t.TempDir(), t.TempDir()
		makeScratchDirLink(t, target, filepath.Join(root, "link"))
		mounts := []executor.ContainerMount{{HostSubpath: "link", ContainerPath: "/mnt/data"}}
		binds, err := ValidateContainerMounts(mounts, root, ResolvedNamespacePolicy{}, nil, false)
		require.ErrorIs(t, err, executor.ErrSandboxPermissionDenied)
		require.Empty(t, binds)
	})
	t.Run("regular file as parent", func(t *testing.T) {
		root := t.TempDir()
		file := filepath.Join(root, "file")
		require.NoError(t, os.WriteFile(file, []byte("original"), 0o600))
		mounts := []executor.ContainerMount{{HostSubpath: "file/child", ContainerPath: "/mnt/data"}}
		binds, err := ValidateContainerMounts(mounts, root, ResolvedNamespacePolicy{}, nil, false)
		require.ErrorIs(t, err, executor.ErrSandboxInvalidArgument)
		require.Empty(t, binds)
		got, err := os.ReadFile(file)
		require.NoError(t, err)
		require.Equal(t, "original", string(got))
	})
}

func TestValidateContainerMountsRejectsInvalidTargets(t *testing.T) {
	root := t.TempDir()
	cases := []struct {
		target  string
		nesting bool
	}{
		{"/", false}, {"relative", false}, {"/mnt:opts", false}, {`/mnt\data`, false},
		{"/a\x00b", false}, {"/a\rb", false}, {"/a\nb", false}, {"/mnt/../data", false},
		{"/.nib", false}, {"/.nib/llm-proxy.sock", false}, {"/.nib//./llm-proxy.sock/child", false},
		{"/.nib/engine", true}, {"/.nib/engine/socket", true},
		{"/.nib/engine-tls", true}, {"/.nib/engine-tls/certs/key", true},
	}
	for _, tc := range cases {
		t.Run(fmt.Sprintf("%q nesting=%t", tc.target, tc.nesting), func(t *testing.T) {
			mounts := []executor.ContainerMount{{HostSubpath: ".", ContainerPath: tc.target}}
			_, err := ValidateContainerMounts(mounts, root, ResolvedNamespacePolicy{}, nil, tc.nesting)
			require.Error(t, err)
		})
	}
	t.Run("canonical duplicate", func(t *testing.T) {
		mounts := []executor.ContainerMount{
			{HostSubpath: ".", ContainerPath: "/mnt//./scratch/"},
			{HostSubpath: ".", ContainerPath: "/mnt/scratch"},
		}
		_, err := ValidateContainerMounts(mounts, root, ResolvedNamespacePolicy{}, nil, false)
		require.Error(t, err)
	})
}

func TestCleanupScratchDirEntryFence(t *testing.T) {
	for _, name := range []string{"missing", "regular file", "directory link"} {
		for _, spelling := range []string{"plain", "slash", "dot"} {
			t.Run(name+"/"+spelling, func(t *testing.T) {
				dir, marker := makeScratchEntryFenceFixture(t, name)
				runner := &scratchCleanupRunner{}
				spelled := scratchCleanupSpelling(dir, spelling)
				err := cleanupScratchDirWithRunner(t.Context(), "linux", runner, "podman", "local/sandbox:test", spelled)
				again := cleanupScratchDirWithRunner(t.Context(), "linux", runner, "podman", "local/sandbox:test", spelled)
				require.NoError(t, err)
				require.NoError(t, again)
				require.Empty(t, runner.calls)
				requireMissingScratch(t, dir)
				requireScratchEntryMarkerPreserved(t, marker)
			})
		}
		t.Run(name+"/parent", func(t *testing.T) {
			dir, marker := makeScratchEntryFenceFixture(t, name)
			runner := &scratchCleanupRunner{}
			spelled := scratchCleanupSpelling(dir, "parent")
			err := cleanupScratchDirWithRunner(t.Context(), "linux", runner, "podman", "local/sandbox:test", spelled)
			again := cleanupScratchDirWithRunner(t.Context(), "linux", runner, "podman", "local/sandbox:test", spelled)
			require.ErrorIs(t, err, executor.ErrSandboxInvalidArgument)
			require.ErrorIs(t, again, executor.ErrSandboxInvalidArgument)
			require.Empty(t, runner.calls)
			requireScratchEntryFixturePreserved(t, name, dir)
			requireScratchEntryMarkerPreserved(t, marker)
		})
	}
}

func makeScratchEntryFenceFixture(t *testing.T, name string) (string, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "scratch")
	outside := t.TempDir()
	marker := filepath.Join(outside, "keep")
	require.NoError(t, os.WriteFile(marker, []byte("keep"), 0o600))
	switch name {
	case "regular file":
		require.NoError(t, os.WriteFile(dir, nil, 0o600))
	case "directory link":
		makeScratchDirLink(t, outside, dir)
	default:
		requireMissingScratch(t, dir)
	}
	return dir, marker
}

func requireScratchEntryFixturePreserved(t *testing.T, name, dir string) {
	t.Helper()
	switch name {
	case "regular file":
		info, err := os.Lstat(dir)
		require.NoError(t, err)
		require.True(t, info.Mode().IsRegular())
	case "directory link":
		info, err := os.Lstat(dir)
		require.NoError(t, err)
		require.NotZero(t, info.Mode()&(os.ModeSymlink|os.ModeIrregular))
	default:
		requireMissingScratch(t, dir)
	}
}

func requireScratchEntryMarkerPreserved(t *testing.T, marker string) {
	t.Helper()
	data, err := os.ReadFile(marker)
	require.NoError(t, err)
	require.Equal(t, "keep", string(data))
}

func TestCleanupScratchDirParentComponentDoesNotRetarget(t *testing.T) {
	unresolved := func(dir string) string {
		return dir + string(os.PathSeparator) + "missing" + string(os.PathSeparator) + ".."
	}
	t.Run("recording runner", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "scratch")
		require.NoError(t, os.Mkdir(dir, 0o700))
		keep := filepath.Join(dir, "keep")
		require.NoError(t, os.WriteFile(keep, []byte("keep"), 0o600))
		runner := &scratchCleanupRunner{}
		err := cleanupScratchDirWithRunner(t.Context(), runtime.GOOS, runner, "podman", "local/sandbox:test", unresolved(dir))
		require.ErrorIs(t, err, executor.ErrSandboxInvalidArgument)
		require.Empty(t, runner.calls)
		got, readErr := os.ReadFile(keep)
		require.NoError(t, readErr)
		require.Equal(t, "keep", string(got))
	})
	t.Run("public API", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "scratch")
		require.NoError(t, os.Mkdir(dir, 0o700))
		keep := filepath.Join(dir, "keep")
		require.NoError(t, os.WriteFile(keep, []byte("keep"), 0o600))
		err := CleanupScratchDir(t.Context(), "podman", "local/sandbox:test", unresolved(dir))
		require.ErrorIs(t, err, executor.ErrSandboxInvalidArgument)
		got, readErr := os.ReadFile(keep)
		require.NoError(t, readErr)
		require.Equal(t, "keep", string(got))
	})
}

func scratchCleanupSpelling(dir, kind string) string {
	switch kind {
	case "slash":
		return dir + string(os.PathSeparator)
	case "dot":
		return dir + string(os.PathSeparator) + "."
	case "parent":
		return dir + string(os.PathSeparator) + "nested" + string(os.PathSeparator) + ".."
	default:
		return dir
	}
}

func TestCleanupScratchDirTrailingDot(t *testing.T) {
	t.Run("recording runner", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "scratch")
		require.NoError(t, os.Mkdir(dir, 0o700))
		runner := &scratchCleanupRunner{}
		err := cleanupScratchDirWithRunner(t.Context(), runtime.GOOS, runner, "podman", "local/sandbox:test", dir+string(os.PathSeparator)+".")
		require.NoError(t, err)
		require.Empty(t, runner.calls)
		requireMissingScratch(t, dir)
	})
	t.Run("public API", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "scratch")
		require.NoError(t, os.Mkdir(dir, 0o700))
		err := CleanupScratchDir(t.Context(), "", "", dir+string(os.PathSeparator)+".")
		require.NoError(t, err)
		requireMissingScratch(t, dir)
	})
}

func TestCleanupScratchDirRejectsInvalidEntryPaths(t *testing.T) {
	root := t.TempDir()
	// Even a broken guard must only be able to reach a disposable working directory.
	t.Chdir(root)
	for _, tc := range []struct {
		name, path string
		createDir  bool
	}{
		{"empty", "", false},
		{"relative", "relative", true},
		{"NUL", filepath.Join(root, "a\x00b"), false},
		{"CR", filepath.Join(root, "a\rb"), runtime.GOOS != "windows"},
		{"LF", filepath.Join(root, "a\nb"), runtime.GOOS != "windows"},
		{"colon", filepath.Join(root, "bad:entry"), runtime.GOOS != "windows"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			marker := filepath.Join(tc.path, "keep")
			if tc.createDir {
				require.NoError(t, os.Mkdir(tc.path, 0o700))
				require.NoError(t, os.WriteFile(marker, []byte("keep"), 0o600))
			}
			runner := &scratchCleanupRunner{}
			err := cleanupScratchDirWithRunner(t.Context(), runtime.GOOS, runner, "podman", "local/sandbox:test", tc.path)
			require.Error(t, err)
			require.Empty(t, runner.calls)
			if tc.createDir {
				got, err := os.ReadFile(marker)
				require.NoError(t, err)
				require.Equal(t, "keep", string(got))
			}
		})
	}
}

func TestValidateScratchCleanupPathRejectsFilesystemRoot(t *testing.T) {
	dir := t.TempDir()
	volumeRoot := filepath.VolumeName(dir) + string(os.PathSeparator)
	require.True(t, filepath.IsAbs(volumeRoot))
	// Pass the root only to the pure validator, never to cleanup.
	rootErr := validateScratchCleanupPath(volumeRoot)
	dirErr := validateScratchCleanupPath(dir)
	require.Error(t, rootErr)
	require.NoError(t, dirErr)
}

func TestCleanupScratchDirNilContext(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "scratch")
	require.NoError(t, os.Mkdir(dir, 0o700))
	//nolint:staticcheck // The cleanup contract explicitly supports a nil context.
	err := CleanupScratchDir(nil, "", "", dir)
	require.NoError(t, err)
	requireMissingScratch(t, dir)
}

func requireMissingScratch(t *testing.T, dir string) {
	t.Helper()
	_, err := os.Lstat(dir)
	require.ErrorIs(t, err, os.ErrNotExist)
}

type scratchCleanupCall struct {
	bin  string
	args []string
}

type scratchCleanupRunner struct {
	calls []scratchCleanupCall
	run   func(args []string) (int, error)
}

func (r *scratchCleanupRunner) Run(_ context.Context, bin string, args []string, _ io.Reader) (string, string, int, error) {
	r.calls = append(r.calls, scratchCleanupCall{bin, append([]string(nil), args...)})
	if r.run == nil {
		return "", "", 1, fmt.Errorf("unexpected container runner call to %s", bin)
	}
	code, err := r.run(args)
	return "", "", code, err
}

func TestCleanupScratchDirPermissions(t *testing.T) {
	t.Run("WalkDir repairs permissions without invoking the CLI", testScratchCleanupRepairsPermissions)
	t.Run("Podman unshare short circuits after removing the target", func(t *testing.T) {
		testScratchCleanupFallback(t, "linux", "PoDmAn.ExE", true)
	})
	t.Run("Podman unshare success with residue still uses the container", func(t *testing.T) {
		testScratchCleanupFallback(t, "linux", "podman", false)
	})
	t.Run("Docker uses only the container", func(t *testing.T) {
		testScratchCleanupFallback(t, "linux", "docker", false)
	})
	t.Run("nerdctl uses only the container", func(t *testing.T) {
		testScratchCleanupFallback(t, "linux", "nerdctl", false)
	})
	t.Run("non-Linux Podman uses only the container", func(t *testing.T) {
		testScratchCleanupFallback(t, "darwin", "podman", false)
	})
	t.Run("Windows Docker uses only the container", func(t *testing.T) {
		testScratchCleanupFallback(t, "windows", "docker.exe", false)
	})
	for _, bin := range []string{"podman", "docker", "nerdctl"} {
		t.Run("image cache miss/"+bin, func(t *testing.T) {
			testScratchCleanupFallbackImageMiss(t, bin)
		})
	}
}

func canObserveRealPermissionFailure() bool {
	return runtime.GOOS != "windows" && os.Geteuid() != 0
}

func testScratchCleanupRepairsPermissions(t *testing.T) {
	outside := t.TempDir()
	require.NoError(t, os.Chmod(outside, 0o755))
	marker := filepath.Join(outside, "keep")
	require.NoError(t, os.WriteFile(marker, []byte("keep"), 0o400)) //nolint:tmgocheck // intentional read-only fixture verifying cleanup preserves external file permissions
	before, err := os.Stat(outside)
	require.NoError(t, err)
	dir, locked := makeScratchPermissionFixture(t, outside)
	link, err := os.Lstat(filepath.Join(locked, "nested-link"))
	require.NoError(t, err)
	require.NotZero(t, link.Mode()&(os.ModeSymlink|os.ModeIrregular))
	runner := &scratchCleanupRunner{}
	fsOps := osScratchCleanupFS
	chmodCalls := 0
	realPermission := canObserveRealPermissionFailure()
	if realPermission {
		require.ErrorIs(t, os.RemoveAll(dir), os.ErrPermission)
	} else {
		removeCalls := 0
		fsOps.removeAll = func(path string) error {
			removeCalls++
			if removeCalls == 1 {
				return &os.PathError{Op: "RemoveAll", Path: path, Err: os.ErrPermission}
			}
			return os.RemoveAll(path)
		}
		fsOps.chmod = func(path string, mode fs.FileMode) error {
			chmodCalls++
			return os.Chmod(path, mode)
		}
	}
	err = cleanupScratchDirWithFS(t.Context(), runtime.GOOS, runner, fsOps, "podman", "local/sandbox:test", dir)
	require.NoError(t, err)
	if !realPermission {
		require.Positive(t, chmodCalls, "permission repair must chmod the locked entries")
	}
	require.Empty(t, runner.calls)
	requireMissingScratch(t, dir)
	after, err := os.Stat(outside)
	require.NoError(t, err)
	require.True(t, os.SameFile(before, after))
	require.Equal(t, before.Mode(), after.Mode())
	got, err := os.ReadFile(marker)
	require.NoError(t, err)
	require.Equal(t, "keep", string(got))
	markerInfo, err := os.Stat(marker)
	require.NoError(t, err)
	if runtime.GOOS != "windows" {
		require.Equal(t, os.FileMode(0o400), markerInfo.Mode().Perm())
	} else {
		require.NotZero(t, markerInfo.Mode().Perm()&0o400)
	}
}

func makeScratchPermissionFixture(t *testing.T, linkTarget string) (string, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "scratch with space")
	locked := filepath.Join(dir, "locked")
	require.NoError(t, os.MkdirAll(locked, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(locked, ".entry"), nil, 0o400)) //nolint:tmgocheck // intentional read-only fixture verifying cleanup repairs locked scratch entries
	if linkTarget != "" {
		makeScratchDirLink(t, linkTarget, filepath.Join(locked, "nested-link"))
	}
	t.Cleanup(func() {
		for _, base := range []string{dir, dir + "-reclaimed"} {
			path := filepath.Join(base, "locked")
			info, err := os.Lstat(path)
			if err != nil || !info.IsDir() {
				continue
			}
			require.NoError(t, os.Chmod(path, 0o700))
			entryPath := filepath.Join(path, ".entry")
			if _, entryErr := os.Lstat(entryPath); entryErr == nil {
				require.NoError(t, os.Chmod(entryPath, 0o600))
			}
		}
	})
	require.NoError(t, os.Chmod(locked, 0o555)) //nolint:tmgocheck // intentional read-only directory fixture verifying cleanup repairs locked scratch permissions
	return dir, locked
}

func permissionErrorCleanupFS(locked string) scratchCleanupFS {
	fsOps := osScratchCleanupFS
	fsOps.removeAll = func(path string) error {
		if _, err := os.Lstat(locked); err == nil {
			return &os.PathError{Op: "RemoveAll", Path: path, Err: os.ErrPermission}
		}
		return os.RemoveAll(path)
	}
	return fsOps
}

func testScratchCleanupFallback(t *testing.T, goos, bin string, unshareRemoves bool) {
	t.Helper()
	const image = "local/sandbox:original-task-image"
	dir, locked := makeScratchPermissionFixture(t, "")
	fsOps := permissionErrorCleanupFS(locked)
	require.ErrorIs(t, fsOps.removeAll(dir), os.ErrPermission)
	runner := &scratchCleanupRunner{run: func(args []string) (int, error) {
		if len(args) != 0 {
			switch args[0] {
			case "unshare":
				if !unshareRemoves {
					return 0, nil
				}
				return 0, os.Rename(dir, dir+"-reclaimed")
			case "run":
				if err := os.Rename(dir, dir+"-reclaimed"); err != nil {
					return 1, err
				}
				// Simulate a container removing the contents but leaving the bind root.
				return 0, os.Mkdir(dir, 0o700)
			}
		}
		return 1, fmt.Errorf("unexpected cleanup command %q", args)
	}}
	err := cleanupScratchDirWithFS(t.Context(), goos, runner, fsOps, bin, image, dir)
	require.NoError(t, err)
	requireMissingScratch(t, dir)
	require.Equal(t, wantScratchCleanupCalls(goos, bin, image, dir, unshareRemoves), runner.calls)
}

func testScratchCleanupFallbackImageMiss(t *testing.T, bin string) {
	t.Helper()
	const image = "local/sandbox:original-task-image"
	dir, locked := makeScratchPermissionFixture(t, "")
	fsOps := permissionErrorCleanupFS(locked)
	runner := &scratchCleanupRunner{run: func(_ []string) (int, error) {
		return 1, errors.New("image not available locally")
	}}
	err := cleanupScratchDirWithFS(t.Context(), "linux", runner, fsOps, bin, image, dir)
	require.Error(t, err)
	require.ErrorIs(t, err, os.ErrPermission)
	_, statErr := os.Lstat(dir)
	require.NoError(t, statErr, "locked residue must remain after a failed container cleanup")
	containerCalls := 0
	for _, call := range runner.calls {
		if len(call.args) == 0 || call.args[0] != "run" {
			continue
		}
		containerCalls++
		require.Equal(t, scratchCleanupCall{bin, scratchCleanupContainerArgs(bin, image, dir)}, call)
	}
	require.Equal(t, 1, containerCalls)
}

func TestCleanupScratchDirRuntimeOverrideStaysLocal(t *testing.T) {
	wrapper := filepath.Join(t.TempDir(), "docker-wrapper")
	backend, err := sandboxruntime.ResolveContainerBackend("docker", wrapper)
	require.NoError(t, err)
	require.Equal(t, wrapper, backend.CLIBin)
	const image = "local/sandbox:original-task-image"
	dir, locked := makeScratchPermissionFixture(t, "")
	fsOps := permissionErrorCleanupFS(locked)
	runner := &scratchCleanupRunner{run: func(_ []string) (int, error) {
		return 1, errors.New("image not available locally")
	}}
	err = cleanupScratchDirWithFS(t.Context(), "linux", runner, fsOps, backend.CLIBin, image, dir)
	require.Error(t, err)
	require.ErrorIs(t, err, os.ErrPermission)
	_, statErr := os.Lstat(dir)
	require.NoError(t, statErr, "locked residue must remain after a cache-miss container cleanup")
	require.Len(t, runner.calls, 1)
	call := runner.calls[0]
	require.Equal(t, backend.CLIBin, call.bin)
	require.Equal(t, "run", call.args[0])
	require.Contains(t, call.args, "--pull=never")
	require.Contains(t, call.args, image)
}

func wantScratchCleanupCalls(goos, bin, image, dir string, unshareRemoves bool) []scratchCleanupCall {
	name := strings.TrimSuffix(strings.ToLower(filepath.Base(bin)), ".exe")
	podman := name == "podman"
	var calls []scratchCleanupCall
	if goos == "linux" && podman {
		calls = append(calls, scratchCleanupCall{bin, []string{"unshare", "rm", "-rf", "--", dir}})
	}
	if unshareRemoves {
		return calls
	}
	args := []string{"run", "--rm", "--user", "0:0", "--network", "none", "--pull=never"}
	if podman {
		args = append(args, "--http-proxy=false")
	}
	const script = `for f in /cleanup-target/* /cleanup-target/.[!.]* /cleanup-target/..?*; do [ -e "$f" ] || [ -L "$f" ] || continue; chmod -R u+rwx -- "$f" 2>/dev/null || true; rm -rf -- "$f"; done`
	args = append(args, "--entrypoint", "/bin/sh", "-v", dir+":/cleanup-target:rw", image, "-c", script)
	return append(calls, scratchCleanupCall{bin, args})
}
