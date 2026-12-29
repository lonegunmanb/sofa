package runtime

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"

	sandboxspec "github.com/lonegunmanb/sofa/nib/sandbox/spec"
)

func TestQCR1DualRootAliasAdjacentToMountsByDefault(t *testing.T) {
	for _, tc := range []struct {
		name          string
		containerRoot string
		roTarget      string
		rwTarget      string
		aliasRoot     string
	}{
		{name: "default container root omitted", roTarget: "/.nib/ro", rwTarget: "/.nib/rw", aliasRoot: "generic"},
		{name: "explicit sofa container root", containerRoot: "/.sofa", roTarget: ContainerSofaRORoot, rwTarget: ContainerSofaRWRoot, aliasRoot: "mounted"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			spec := ManagedContainerSpec{
				Sandbox:          sandboxspec.SandboxConfig{Runtime: "docker", Image: "alpine:3.20", Network: "bridge"},
				HostOS:           "linux",
				ContainerName:    "alias-" + strings.ReplaceAll(tc.name, " ", "-"),
				HostWorkspaceDir: root,
				ContainerRoot:    tc.containerRoot,
				DualRootLayout:   true,
				SystemMounts: []BindMount{
					{Source: filepath.Join(root, "ro"), Target: tc.roTarget, ReadOnly: true},
					{Source: filepath.Join(root, "rw"), Target: tc.rwTarget},
				},
				ExtraSymlinks: map[string]string{
					"reports":        "rw/reports",
					"review reports": "rw/review reports",
				},
			}
			layout, err := ManagedContainerLayout(spec)
			if err != nil {
				t.Fatal(err)
			}
			if len(layout.Args) != 2 {
				t.Fatalf("unexpected startup args: %q", layout.Args)
			}
			parent := filepath.Join(root, tc.aliasRoot)
			for _, rel := range []string{"rw/reports", "rw/review reports"} {
				if err := os.MkdirAll(filepath.Join(parent, rel), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			setup, _, ok := strings.Cut(layout.Args[1], "while :;")
			if !ok {
				t.Fatal("script has no keepalive loop")
			}
			setup = strings.NewReplacer("/.sofa", parent, "/.nib", filepath.Join(root, "generic")).Replace(setup)
			if output, err := exec.Command("sh", "-c", setup).CombinedOutput(); err != nil {
				t.Fatalf("startup setup: %v: %s", err, output)
			}
			for alias, wantTarget := range map[string]string{
				"reports":        "rw/reports",
				"review reports": "rw/review reports",
			} {
				got, err := os.Readlink(filepath.Join(parent, alias))
				if err != nil || got != wantTarget {
					t.Fatalf("readlink(%q) = %q, %v; want %q", alias, got, err, wantTarget)
				}
				resolved, err := filepath.EvalSymlinks(filepath.Join(parent, alias))
				if err != nil || resolved != filepath.Join(parent, wantTarget) {
					t.Fatalf("alias %q resolves to %q, %v; want %q", alias, resolved, err, filepath.Join(parent, wantTarget))
				}
			}
			entries, err := os.ReadDir(parent)
			if err != nil {
				t.Fatal(err)
			}
			names := make([]string, 0, len(entries))
			for _, entry := range entries {
				names = append(names, entry.Name())
			}
			sort.Strings(names)
			wantNames := []string{"reports", "review reports", "rw"}
			if !slices.Equal(names, wantNames) {
				t.Fatalf("alias root entries = %q; want %q", names, wantNames)
			}
		})
	}
}
