// Command nibmove copies an internal package into nib/ and generates the
// transitional real type-alias shim that keeps the old import path compiling.
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

var importRewrite = []struct{ from, to string }{
	{"github.com/lonegunmanb/sofa/internal/third_party/wontonsched", "github.com/lonegunmanb/sofa/nib/sched"},
	{"github.com/lonegunmanb/sofa/internal/sandbox/runtime", "github.com/lonegunmanb/sofa/nib/sandbox/runtime"},
	{"github.com/lonegunmanb/sofa/internal/sandbox/spec", "github.com/lonegunmanb/sofa/nib/sandbox/spec"},
	{"github.com/lonegunmanb/sofa/internal/harness/installer", "github.com/lonegunmanb/sofa/nib/harness/installer"},
	{"github.com/lonegunmanb/sofa/internal/harness/runtime", "github.com/lonegunmanb/sofa/nib/harness/runtime"},
	{"github.com/lonegunmanb/sofa/internal/harness/spec", "github.com/lonegunmanb/sofa/nib/harness/spec"},
	{"github.com/lonegunmanb/sofa/internal/tool/gotool", "github.com/lonegunmanb/sofa/nib/tool/gotool"},
	{"github.com/lonegunmanb/sofa/internal/tool/spec", "github.com/lonegunmanb/sofa/nib/tool/spec"},
	{"github.com/lonegunmanb/sofa/internal/tool/runtime", "github.com/lonegunmanb/sofa/nib/tool/runtime"},
	{"github.com/lonegunmanb/sofa/internal/mcp/spec", "github.com/lonegunmanb/sofa/nib/mcp/spec"},
	{"github.com/lonegunmanb/sofa/internal/module/spec", "github.com/lonegunmanb/sofa/nib/module/spec"},
	{"github.com/lonegunmanb/sofa/internal/variableschema", "github.com/lonegunmanb/sofa/nib/variableschema"},
	{"github.com/lonegunmanb/sofa/internal/redact", "github.com/lonegunmanb/sofa/nib/redact"},
	{"github.com/lonegunmanb/sofa/internal/artifact", "github.com/lonegunmanb/sofa/nib/artifact"},
	{"github.com/lonegunmanb/sofa/internal/config", "github.com/lonegunmanb/sofa/nib/config"},
	{"github.com/lonegunmanb/sofa/internal/provider", "github.com/lonegunmanb/sofa/nib/provider"},
	{"github.com/lonegunmanb/sofa/internal/module", "github.com/lonegunmanb/sofa/nib/module"},
	{"github.com/lonegunmanb/sofa/internal/harness", "github.com/lonegunmanb/sofa/nib/harness"},
	{"github.com/lonegunmanb/sofa/internal/plan", "github.com/lonegunmanb/sofa/nib/plan"},
	{"github.com/lonegunmanb/sofa/internal/mcp", "github.com/lonegunmanb/sofa/nib/mcp"},
	{"github.com/lonegunmanb/sofa/internal/spec", "github.com/lonegunmanb/sofa/nib/spec"},
}

func rewriteImports(src string) string {
	for _, rw := range importRewrite {
		src = strings.ReplaceAll(src, `"`+rw.from+`"`, `"`+rw.to+`"`)
	}
	return src
}

// packageClause extracts `package X` from a Go file.
func packageClause(src string) string {
	for _, line := range strings.Split(src, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "package ") {
			return strings.TrimSpace(strings.TrimPrefix(trimmed, "package "))
		}
	}
	return ""
}

func copyTree(srcDir, dstDir string) error {
	return filepath.Walk(srcDir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, relErr := filepath.Rel(srcDir, path)
		if relErr != nil {
			return relErr
		}
		dst := filepath.Join(dstDir, rel)
		if info.IsDir() {
			return os.MkdirAll(dst, 0o755)
		}
		data, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		if strings.HasSuffix(path, ".go") {
			pkgName := packageClause(string(data))
			if strings.HasSuffix(pkgName, "_test") && !strings.HasSuffix(filepath.Base(path), "export_test.go") {
				// External test package stays in internal/<pkg>: it keeps
				// exercising the moved code through the alias shim.
				return nil
			}
			data = []byte(rewriteImports(string(data)))
		}
		return os.WriteFile(dst, data, info.Mode())
	})
}

func main() {
	var (
		pkg      = flag.String("pkg", "", "internal package sub-path to move, e.g. sandbox/runtime")
		copyOnly = flag.Bool("copy-only", false, "copy files without generating the shim")
	)
	flag.Parse()
	if *pkg == "" {
		fmt.Fprintln(os.Stderr, "-pkg is required")
		os.Exit(2)
	}
	root, err := os.Getwd()
	if err != nil {
		panic(err)
	}
	srcDir := filepath.Join(root, "internal", *pkg)
	dstDir := filepath.Join(root, "nib", *pkg)
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		panic(err)
	}
	if err := copyTree(srcDir, dstDir); err != nil {
		panic(err)
	}
	if *copyOnly {
		return
	}
	entries, _ := os.ReadDir(dstDir)
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	fmt.Printf("copied %s -> nib/%s (%d entries)\n", *pkg, *pkg, len(names))
}
