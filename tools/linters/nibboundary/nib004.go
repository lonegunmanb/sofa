package nibboundary

import (
	_ "embed"
	"go/ast"
	"go/token"
	"go/types"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"unicode"

	"golang.org/x/tools/go/analysis"
)

//go:embed nib004_allowlist.txt
var embeddedNIB004Allowlist string

var defaultNIB004Allowlist = sync.OnceValue(func() map[string]struct{} {
	return parseNIB004Allowlist(embeddedNIB004Allowlist)
})

const (
	msgNIB004String = "[NIB004] nib package must remain sofa-domain agnostic: forbidden sofa-specific string literal %q (%s) | FIX: use nib-neutral naming or inject domain prefixes/branding via configuration."
	msgNIB004Ident  = "[NIB004] nib package must remain sofa-domain agnostic: forbidden sofa-branded exported %s %q | FIX: rename it to a nib-neutral name or inject domain prefixes via configuration."
)

type nib004StringRule struct {
	name       string
	re         *regexp.Regexp
	allowMatch func(value string, start, end int) bool
}

var nib004StringRules = []nib004StringRule{
	{
		name: "SOFA_ environment variable prefix",
		re:   regexp.MustCompile(`SOFA_[A-Za-z0-9_]*`),
		allowMatch: func(value string, start, _ int) bool {
			return start == 0 || !isNIB004IdentByte(value[start-1])
		},
	},
	{
		name: "sofa. PubSub/event/topic prefix",
		re:   regexp.MustCompile(`sofa\.[A-Za-z0-9_.-]*`),
		allowMatch: func(value string, start, _ int) bool {
			return start == 0 || !isNIB004SofaDotBoundary(value[start-1])
		},
	},
	{
		name: "sofa/ Git ref prefix",
		re:   regexp.MustCompile(`sofa/[A-Za-z0-9_./-]*`),
		allowMatch: func(value string, start, end int) bool {
			if start > 0 {
				prev := value[start-1]
				if prev == '.' || isNIB004IdentByte(prev) || prev == '-' {
					return false
				}
			}
			return !isImportLikeSofaPath(nib004SofaPathToken(value, start, end))
		},
	},
	{
		name: "/.sofa/ container mount/IPC path prefix",
		re:   regexp.MustCompile(`/\.sofa/[A-Za-z0-9_./-]*`),
	},
}

var (
	sofaImportURLRe   = regexp.MustCompile(`[A-Za-z0-9-]+(?:\.[A-Za-z0-9-]+)+(?:/|:)[^\s]*sofa/`)
	sofaPackageRootRe = regexp.MustCompile(`(?:^|/)sofa/(?:nib|pkg|internal|cmd|tools)(?:/|$)`)
)

// WithAllowlist returns a copy of Analyzer that suppresses NIB004 violations
// whose allowlist keys appear in entries (newline-separated). Blank lines and
// lines starting with '#' are ignored. Stale entries are permitted and never
// cause errors.
func WithAllowlist(entries string) *analysis.Analyzer {
	allowlist := parseNIB004Allowlist(entries)
	clone := *Analyzer
	clone.Run = func(pass *analysis.Pass) (any, error) {
		return runWithAllowlist(pass, allowlist)
	}
	return &clone
}

func parseNIB004Allowlist(raw string) map[string]struct{} {
	entries := make(map[string]struct{})
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		entries[line] = struct{}{}
	}
	return entries
}

func reportNIB004DomainLeakage(pass *analysis.Pass, allowlist map[string]struct{}) {
	if !isTargetNibPkg(pass.Pkg) || isNibTestPackage(pass.Pkg) {
		return
	}
	for _, file := range pass.Files {
		if isTestGoFile(pass, file) {
			continue
		}
		scanNIB004File(pass, file, allowlist)
	}
}

func isNibTestPackage(pkg *types.Package) bool {
	if pkg == nil {
		return false
	}
	return strings.HasSuffix(filepath.ToSlash(pkg.Path()), "_test") || strings.HasSuffix(pkg.Name(), "_test")
}

func isTestGoFile(pass *analysis.Pass, file *ast.File) bool {
	return strings.HasSuffix(filepath.ToSlash(pass.Fset.Position(file.Pos()).Filename), "_test.go")
}

func scanNIB004File(pass *analysis.Pass, file *ast.File, allowlist map[string]struct{}) {
	importPaths := make(map[*ast.BasicLit]struct{}, len(file.Imports))
	for _, spec := range file.Imports {
		if spec.Path != nil {
			importPaths[spec.Path] = struct{}{}
		}
	}
	for _, decl := range file.Decls {
		switch typed := decl.(type) {
		case *ast.GenDecl:
			scanNIB004GenDecl(pass, file, typed, allowlist)
		case *ast.FuncDecl:
			reportNIB004FuncDecl(pass, file, typed, allowlist)
		}
	}
	ast.Inspect(file, func(node ast.Node) bool {
		switch typed := node.(type) {
		case *ast.BasicLit:
			if typed.Kind == token.STRING {
				if _, isImport := importPaths[typed]; !isImport {
					reportNIB004StringLiteral(pass, file, typed, allowlist)
				}
			}
		case *ast.StructType:
			scanNIB004StructFields(pass, file, typed, allowlist)
		case *ast.InterfaceType:
			scanNIB004InterfaceMethods(pass, file, typed, allowlist)
		}
		return true
	})
}

func scanNIB004GenDecl(pass *analysis.Pass, file *ast.File, decl *ast.GenDecl, allowlist map[string]struct{}) {
	switch decl.Tok {
	case token.TYPE:
		for _, spec := range decl.Specs {
			typeSpec, ok := spec.(*ast.TypeSpec)
			if !ok {
				continue
			}
			reportNIB004ExportedIdent(pass, file, typeSpec.Name, "type", allowlist)
		}
	case token.CONST, token.VAR:
		kind := "const"
		if decl.Tok == token.VAR {
			kind = "var"
		}
		for _, spec := range decl.Specs {
			valueSpec, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for _, name := range valueSpec.Names {
				reportNIB004ExportedIdent(pass, file, name, kind, allowlist)
			}
		}
	}
}

func reportNIB004FuncDecl(pass *analysis.Pass, file *ast.File, decl *ast.FuncDecl, allowlist map[string]struct{}) {
	if decl.Name == nil {
		return
	}
	kind := "func"
	if decl.Recv != nil {
		kind = "method"
	}
	reportNIB004ExportedIdent(pass, file, decl.Name, kind, allowlist)
}

func scanNIB004StructFields(pass *analysis.Pass, file *ast.File, st *ast.StructType, allowlist map[string]struct{}) {
	if st.Fields == nil {
		return
	}
	for _, field := range st.Fields.List {
		if len(field.Names) == 0 {
			reportNIB004EmbeddedField(pass, file, field.Type, allowlist)
			continue
		}
		for _, name := range field.Names {
			reportNIB004ExportedIdent(pass, file, name, "field", allowlist)
		}
	}
}

func reportNIB004EmbeddedField(pass *analysis.Pass, file *ast.File, expr ast.Expr, allowlist map[string]struct{}) {
	for {
		switch typed := expr.(type) {
		case *ast.StarExpr:
			expr = typed.X
		case *ast.IndexExpr:
			expr = typed.X
		case *ast.IndexListExpr:
			expr = typed.X
		case *ast.Ident:
			reportNIB004ExportedIdent(pass, file, typed, "field", allowlist)
			return
		case *ast.SelectorExpr:
			reportNIB004ExportedIdent(pass, file, typed.Sel, "field", allowlist)
			return
		default:
			return
		}
	}
}

func scanNIB004InterfaceMethods(pass *analysis.Pass, file *ast.File, it *ast.InterfaceType, allowlist map[string]struct{}) {
	if it.Methods == nil {
		return
	}
	for _, method := range it.Methods.List {
		for _, name := range method.Names {
			reportNIB004ExportedIdent(pass, file, name, "method", allowlist)
		}
	}
}

func reportNIB004ExportedIdent(pass *analysis.Pass, file *ast.File, ident *ast.Ident, kind string, allowlist map[string]struct{}) {
	if ident == nil || !ast.IsExported(ident.Name) || !containsSofaToken(ident.Name) {
		return
	}
	if nib004Allowlisted(pass, file, kind, ident.Name, allowlist) {
		return
	}
	pass.Reportf(ident.NamePos, msgNIB004Ident, kind, ident.Name)
}

func reportNIB004StringLiteral(pass *analysis.Pass, file *ast.File, lit *ast.BasicLit, allowlist map[string]struct{}) {
	value := lit.Value
	if unquoted, err := strconv.Unquote(lit.Value); err == nil {
		value = unquoted
	}
	seen := make(map[string]struct{})
	for _, rule := range nib004StringRules {
		for _, token := range rule.tokens(value) {
			if _, dup := seen[token]; dup {
				continue
			}
			seen[token] = struct{}{}
			if nib004Allowlisted(pass, file, "string", token, allowlist) {
				continue
			}
			pass.Reportf(lit.ValuePos, msgNIB004String, token, rule.name)
		}
	}
}

func (r nib004StringRule) tokens(value string) []string {
	matches := r.re.FindAllStringIndex(value, -1)
	if len(matches) == 0 {
		return nil
	}
	tokens := make([]string, 0, len(matches))
	for _, match := range matches {
		start, end := match[0], match[1]
		if r.allowMatch != nil && !r.allowMatch(value, start, end) {
			continue
		}
		tokens = append(tokens, value[start:end])
	}
	return tokens
}

func nib004Allowlisted(pass *analysis.Pass, file *ast.File, kind, token string, allowlist map[string]struct{}) bool {
	if len(allowlist) == 0 {
		return false
	}
	_, ok := allowlist[nib004AllowlistKey(pass, file, kind, token)]
	return ok
}

func nib004AllowlistKey(pass *analysis.Pass, file *ast.File, kind, token string) string {
	relPkg := nibRelativePath(pass.Pkg)
	base := filepath.Base(pass.Fset.Position(file.Pos()).Filename)
	if base == "." || base == string(filepath.Separator) || base == "" {
		base = "<unknown>"
	}
	return relPkg + "/" + filepath.ToSlash(base) + "|" + kind + "|" + token
}

func containsSofaToken(name string) bool {
	for _, tok := range splitIdentifierTokens(name) {
		if strings.EqualFold(tok, "sofa") {
			return true
		}
	}
	return false
}

func splitIdentifierTokens(name string) []string {
	runes := []rune(name)
	tokens := make([]string, 0, 4)
	start := -1
	flush := func(end int) {
		if start >= 0 && end > start {
			tokens = append(tokens, string(runes[start:end]))
		}
		start = -1
	}
	for i, r := range runes {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			flush(i)
			continue
		}
		if start < 0 {
			start = i
			continue
		}
		prev := runes[i-1]
		if !unicode.IsLetter(prev) && !unicode.IsDigit(prev) {
			flush(i)
			start = i
			continue
		}
		if unicode.IsDigit(prev) != unicode.IsDigit(r) {
			flush(i)
			start = i
			continue
		}
		if unicode.IsLower(prev) && unicode.IsUpper(r) {
			flush(i)
			start = i
			continue
		}
		if unicode.IsUpper(prev) && unicode.IsUpper(r) && i+1 < len(runes) && unicode.IsLower(runes[i+1]) {
			flush(i)
			start = i
		}
	}
	flush(len(runes))
	return tokens
}

func isNIB004IdentByte(c byte) bool {
	return c == '_' || (c >= '0' && c <= '9') || (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')
}

func isNIB004SofaDotBoundary(c byte) bool {
	return isNIB004IdentByte(c) || c == '.' || c == '/' || c == '-'
}

func nib004SofaPathToken(value string, start, end int) string {
	for start > 0 && isNIB004PathByte(value[start-1]) {
		start--
	}
	return value[start:end]
}

func isNIB004PathByte(c byte) bool {
	return isNIB004IdentByte(c) || c == '.' || c == '/' || c == '-' || c == ':' || c == '@' || c == '+' || c == '%' || c == '~'
}

func isImportLikeSofaPath(value string) bool {
	return sofaImportURLRe.MatchString(value) || sofaPackageRootRe.MatchString(value)
}
