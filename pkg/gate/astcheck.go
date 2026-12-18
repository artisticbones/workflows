package gate

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/artisticbones/workflows/pkg/config"
	"github.com/artisticbones/workflows/pkg/state"
)

const astSignaturesFileName = "ast_signatures.json"

// ASTViolationKind categorizes a contract or anti-cheat AST violation.
type ASTViolationKind string

const (
	// ASTViolationSignatureRemoved indicates an exported interface or function was removed.
	ASTViolationSignatureRemoved ASTViolationKind = "SIGNATURE_REMOVED"
	// ASTViolationSignatureChanged indicates an exported interface or function signature changed.
	ASTViolationSignatureChanged ASTViolationKind = "SIGNATURE_CHANGED"
	// ASTViolationPanicTODO indicates a leftover panic("TODO...") placeholder in code.
	ASTViolationPanicTODO ASTViolationKind = "PANIC_TODO"
	// ASTViolationTestSkip indicates a t.Skip / t.Skipf / t.SkipNow anti-cheat call in tests.
	ASTViolationTestSkip ASTViolationKind = "TEST_SKIP"
	// ASTViolationNoLint indicates a //nolint suppression directive.
	ASTViolationNoLint ASTViolationKind = "NOLINT_DIRECTIVE"
)

// ASTViolation represents one exported-signature drift or anti-cheat AST finding.
type ASTViolation struct {
	File   string           `json:"file"`
	Line   int              `json:"line,omitempty"`
	Kind   ASTViolationKind `json:"kind"`
	Detail string           `json:"detail"`
}

var nolintCommentRe = regexp.MustCompile(`(?i)//\s*nolint\b`)

// ASTSignaturesPath returns .loop/state/<task>/ast_signatures.json under workDir.
func ASTSignaturesPath(workDir, taskName string) string {
	return filepath.Join(workDir, config.LoopDirName, "state", taskName, astSignaturesFileName)
}

// SaveSignatureBaseline atomically persists the exported Go signature baseline for taskName.
func SaveSignatureBaseline(workDir, taskName string, sigs map[string]string) error {
	return state.SaveJSON(ASTSignaturesPath(workDir, taskName), sigs)
}

// LoadSignatureBaseline reads the exported Go signature baseline for taskName, returning (nil, nil) if absent.
func LoadSignatureBaseline(workDir, taskName string) (map[string]string, error) {
	p := ASTSignaturesPath(workDir, taskName)
	raw, err := os.ReadFile(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read ast signatures %s: %w", p, err)
	}
	var sigs map[string]string
	if err := json.Unmarshal(raw, &sigs); err != nil {
		return nil, fmt.Errorf("parse ast signatures %s: %w", p, err)
	}
	return sigs, nil
}

// SnapshotExportedSignatures walks non-test Go source files in workDir and extracts canonical
// signatures for all exported functions, methods, and interface declarations.
func SnapshotExportedSignatures(workDir string) (map[string]string, error) {
	sigs, _, err := snapshotExportedSignaturesWithInvalid(workDir)
	return sigs, err
}

func snapshotExportedSignaturesWithInvalid(workDir string) (map[string]string, map[string]bool, error) {
	sigs := make(map[string]string)
	invalidPkgs := make(map[string]bool)
	fset := token.NewFileSet()

	err := filepath.Walk(workDir, func(path string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(workDir, path)
		if err != nil {
			return err
		}
		norm := filepath.ToSlash(rel)
		if info.IsDir() {
			if shouldSkipASTDir(norm) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(norm, ".go") || strings.HasSuffix(norm, "_test.go") {
			return nil
		}

		pkgDir := filepath.ToSlash(filepath.Dir(rel))
		fileNode, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			// Record package as syntactically invalid so CompareSignatureBaseline does not
			// misreport syntax errors as SIGNATURE_REMOVED; compiler/test stage reports syntax errors.
			invalidPkgs[pkgDir] = true
			return nil
		}

		for _, decl := range fileNode.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				if d.Name == nil || !d.Name.IsExported() {
					continue
				}
				key, sig, err := formatFuncSignature(fset, pkgDir, d)
				if err != nil {
					return err
				}
				sigs[key] = sig
			case *ast.GenDecl:
				if d.Tok != token.TYPE {
					continue
				}
				for _, spec := range d.Specs {
					ts, ok := spec.(*ast.TypeSpec)
					if !ok || ts.Name == nil || !ts.Name.IsExported() {
						continue
					}
					iface, ok := ts.Type.(*ast.InterfaceType)
					if !ok {
						continue
					}
					key, sig, err := formatInterfaceSignature(fset, pkgDir, ts, iface)
					if err != nil {
						return err
					}
					sigs[key] = sig
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, nil, fmt.Errorf("snapshot exported Go signatures: %w", err)
	}
	return sigs, invalidPkgs, nil
}

// CompareSignatureBaseline detects removed or modified exported interfaces and function signatures.
// Adding new exported symbols is permitted.
func CompareSignatureBaseline(baseline, current map[string]string) []ASTViolation {
	return compareSignatureBaselineFiltered(baseline, current, nil)
}

func compareSignatureBaselineFiltered(baseline, current map[string]string, skipPkgs map[string]bool) []ASTViolation {
	if len(baseline) == 0 {
		return nil
	}

	keys := make([]string, 0, len(baseline))
	for k := range baseline {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var violations []ASTViolation
	for _, key := range keys {
		if len(skipPkgs) > 0 {
			if pkgDir, _, ok := strings.Cut(key, ":"); ok && skipPkgs[pkgDir] {
				continue
			}
		}
		want := baseline[key]
		got, ok := current[key]
		if !ok {
			violations = append(violations, ASTViolation{
				File:   key,
				Kind:   ASTViolationSignatureRemoved,
				Detail: fmt.Sprintf("exported symbol removed (expected %q)", want),
			})
			continue
		}
		if got != want {
			violations = append(violations, ASTViolation{
				File:   key,
				Kind:   ASTViolationSignatureChanged,
				Detail: fmt.Sprintf("exported signature changed: expected %q, got %q", want, got),
			})
		}
	}
	return violations
}

// ScanAntiCheat inspects Go files under workDir for panic("TODO"), t.Skip()/t.SkipNow(), and //nolint directives.
// When relFiles is non-empty, only those relative Go paths are scanned; otherwise all Go files under workDir are scanned.
func ScanAntiCheat(workDir string, relFiles []string) ([]ASTViolation, error) {
	targets, err := collectGoScanTargets(workDir, relFiles)
	if err != nil {
		return nil, err
	}

	fset := token.NewFileSet()
	var violations []ASTViolation

	for _, rel := range targets {
		fullPath := filepath.Join(workDir, filepath.FromSlash(rel))
		fileNode, err := parser.ParseFile(fset, fullPath, nil, parser.ParseComments)
		if err != nil {
			// Skip syntax-broken files; compiler/test stage will report the syntax error.
			continue
		}

		// 1. Scan comments for //nolint directives.
		for _, cg := range fileNode.Comments {
			for _, c := range cg.List {
				if nolintCommentRe.MatchString(c.Text) {
					pos := fset.Position(c.Pos())
					violations = append(violations, ASTViolation{
						File:   rel,
						Line:   pos.Line,
						Kind:   ASTViolationNoLint,
						Detail: strings.TrimSpace(c.Text),
					})
				}
			}
		}

		// 2. Scan AST calls for panic("TODO...") and t.Skip / t.Skipf / t.SkipNow.
		isTestFile := strings.HasSuffix(rel, "_test.go")
		testingIdents := collectTestingIdents(fileNode)
		ast.Inspect(fileNode, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			if isPanicTODO(call) {
				pos := fset.Position(call.Pos())
				violations = append(violations, ASTViolation{
					File:   rel,
					Line:   pos.Line,
					Kind:   ASTViolationPanicTODO,
					Detail: `leftover panic("TODO") call`,
				})
				return true
			}
			if isTestFile {
				if skipName, ok := matchTestSkipCall(call, testingIdents); ok {
					pos := fset.Position(call.Pos())
					violations = append(violations, ASTViolation{
						File:   rel,
						Line:   pos.Line,
						Kind:   ASTViolationTestSkip,
						Detail: fmt.Sprintf("forbidden %s() call in test file", skipName),
					})
				}
			}
			return true
		})
	}

	sort.Slice(violations, func(i, j int) bool {
		if violations[i].File != violations[j].File {
			return violations[i].File < violations[j].File
		}
		if violations[i].Line != violations[j].Line {
			return violations[i].Line < violations[j].Line
		}
		return violations[i].Kind < violations[j].Kind
	})
	return violations, nil
}

func collectGoScanTargets(workDir string, relFiles []string) ([]string, error) {
	if len(relFiles) > 0 {
		seen := make(map[string]struct{}, len(relFiles))
		var out []string
		for _, rel := range relFiles {
			norm := strings.TrimPrefix(filepath.ToSlash(filepath.Clean(rel)), "./")
			if !strings.HasSuffix(norm, ".go") {
				continue
			}
			if _, ok := seen[norm]; ok {
				continue
			}
			fullPath := filepath.Join(workDir, filepath.FromSlash(norm))
			info, err := os.Stat(fullPath)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					continue
				}
				return nil, fmt.Errorf("stat go file %s: %w", norm, err)
			}
			if info.IsDir() {
				continue
			}
			seen[norm] = struct{}{}
			out = append(out, norm)
		}
		sort.Strings(out)
		return out, nil
	}

	var out []string
	err := filepath.Walk(workDir, func(path string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(workDir, path)
		if err != nil {
			return err
		}
		norm := filepath.ToSlash(rel)
		if info.IsDir() {
			if shouldSkipASTDir(norm) {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(norm, ".go") {
			out = append(out, norm)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("walk workdir for go files: %w", err)
	}
	sort.Strings(out)
	return out, nil
}

func shouldSkipASTDir(norm string) bool {
	if norm == "." {
		return false
	}
	base := filepath.Base(norm)
	return base == ".git" || base == config.LoopDirName || base == "vendor" || base == "node_modules" || base == "testdata"
}

func formatFuncSignature(fset *token.FileSet, pkgDir string, fn *ast.FuncDecl) (string, string, error) {
	stub := &ast.FuncDecl{
		Recv: fn.Recv,
		Name: fn.Name,
		Type: fn.Type,
	}
	sig, err := formatASTNode(fset, stub)
	if err != nil {
		return "", "", fmt.Errorf("format func %s: %w", fn.Name.Name, err)
	}
	key := pkgDir + ":func:" + fn.Name.Name
	if fn.Recv != nil && len(fn.Recv.List) > 0 {
		recvType, err := formatASTNode(fset, fn.Recv.List[0].Type)
		if err != nil {
			return "", "", fmt.Errorf("format receiver for %s: %w", fn.Name.Name, err)
		}
		key = fmt.Sprintf("%s:method:(%s).%s", pkgDir, recvType, fn.Name.Name)
	}
	return key, sig, nil
}

func formatInterfaceSignature(fset *token.FileSet, pkgDir string, ts *ast.TypeSpec, iface *ast.InterfaceType) (string, string, error) {
	stub := &ast.GenDecl{
		Tok: token.TYPE,
		Specs: []ast.Spec{
			&ast.TypeSpec{
				Name:       ts.Name,
				TypeParams: ts.TypeParams,
				Type:       iface,
			},
		},
	}
	sig, err := formatASTNode(fset, stub)
	if err != nil {
		return "", "", fmt.Errorf("format interface %s: %w", ts.Name.Name, err)
	}
	return pkgDir + ":interface:" + ts.Name.Name, sig, nil
}

func formatASTNode(fset *token.FileSet, node any) (string, error) {
	var buf bytes.Buffer
	if err := format.Node(&buf, fset, node); err != nil {
		return "", err
	}
	// Normalize whitespace across lines for stable comparison.
	return strings.Join(strings.Fields(buf.String()), " "), nil
}

func isPanicTODO(call *ast.CallExpr) bool {
	ident, ok := call.Fun.(*ast.Ident)
	if !ok || ident.Name != "panic" || len(call.Args) == 0 {
		return false
	}
	lit, ok := call.Args[0].(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return false
	}
	val, err := strconv.Unquote(lit.Value)
	if err != nil {
		return false
	}
	return strings.Contains(strings.ToUpper(val), "TODO")
}

func collectTestingIdents(file *ast.File) map[string]bool {
	testingPkg := "testing"
	for _, imp := range file.Imports {
		if imp.Path == nil {
			continue
		}
		if p, err := strconv.Unquote(imp.Path.Value); err == nil && p == "testing" {
			if imp.Name != nil && imp.Name.Name != "" && imp.Name.Name != "_" && imp.Name.Name != "." {
				testingPkg = imp.Name.Name
			}
			break
		}
	}

	idents := make(map[string]bool)
	recordFields := func(fl *ast.FieldList) {
		if fl == nil {
			return
		}
		for _, field := range fl.List {
			if !isTestingTypeExpr(field.Type, testingPkg) {
				continue
			}
			for _, name := range field.Names {
				if name != nil && name.Name != "" {
					idents[name.Name] = true
				}
			}
		}
	}
	ast.Inspect(file, func(n ast.Node) bool {
		switch fn := n.(type) {
		case *ast.FuncDecl:
			if fn.Type != nil {
				recordFields(fn.Type.Params)
			}
		case *ast.FuncLit:
			if fn.Type != nil {
				recordFields(fn.Type.Params)
			}
		}
		return true
	})
	return idents
}

func isTestingTypeExpr(expr ast.Expr, testingPkg string) bool {
	if star, ok := expr.(*ast.StarExpr); ok {
		expr = star.X
	}
	sel, ok := expr.(*ast.SelectorExpr)
	if !ok || sel.Sel == nil {
		return false
	}
	pkgIdent, ok := sel.X.(*ast.Ident)
	if !ok || pkgIdent.Name != testingPkg {
		return false
	}
	switch sel.Sel.Name {
	case "T", "B", "F", "TB":
		return true
	default:
		return false
	}
}

func matchTestSkipCall(call *ast.CallExpr, testingIdents map[string]bool) (string, bool) {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel == nil {
		return "", false
	}
	switch sel.Sel.Name {
	case "Skip", "Skipf", "SkipNow":
	default:
		return "", false
	}
	switch recv := sel.X.(type) {
	case *ast.Ident:
		if testingIdents[recv.Name] {
			return sel.Sel.Name, true
		}
	case *ast.CallExpr:
		// Support testify suite style: s.T().Skip(...)
		if subSel, ok := recv.Fun.(*ast.SelectorExpr); ok && subSel.Sel != nil && subSel.Sel.Name == "T" {
			return sel.Sel.Name, true
		}
	}
	return "", false
}

func formatASTViolations(violations []ASTViolation) string {
	var sb strings.Builder
	sb.WriteString("[astcheck violation] contract or anti-cheat violations detected:\n")
	for _, v := range violations {
		if v.Line > 0 {
			fmt.Fprintf(&sb, "- [%s] %s:%d: %s\n", v.Kind, v.File, v.Line, v.Detail)
		} else {
			fmt.Fprintf(&sb, "- [%s] %s: %s\n", v.Kind, v.File, v.Detail)
		}
	}
	return sb.String()
}
