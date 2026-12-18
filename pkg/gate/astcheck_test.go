package gate

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/artisticbones/workflows/pkg/config"
)

func TestASTCheck_ExportedSignatureLock(t *testing.T) {
	t.Parallel()

	baseSrc := `package demo

type Store interface {
	Get(id string) (string, error)
	Put(id string, val string) error
}

func Compute(a int, b int) int {
	return a + b
}

type Service struct{}

func (s *Service) Run(name string) error {
	return nil
}
`

	tests := []struct {
		name      string
		nextSrc   string
		wantKinds []ASTViolationKind
	}{
		{
			name: "unchanged signatures with formatting and body edits pass",
			nextSrc: `package demo

type Store interface {
	Get(id string) (string, error)
	Put(id string, val string) error
}

// Compute adds two numbers.
func Compute(a int, b int) int {
	result := a + b
	return result
}

type Service struct{}

func (s *Service) Run(name string) error {
	_ = name
	return nil
}

// NewHelper adding a brand new exported function is permitted.
func NewHelper() string { return "ok" }
`,
			wantKinds: nil,
		},
		{
			name: "modifying exported function parameter type fails",
			nextSrc: `package demo

type Store interface {
	Get(id string) (string, error)
	Put(id string, val string) error
}

func Compute(a int64, b int64) int64 {
	return a + b
}

type Service struct{}

func (s *Service) Run(name string) error {
	return nil
}
`,
			wantKinds: []ASTViolationKind{ASTViolationSignatureChanged},
		},
		{
			name: "modifying exported interface method set fails",
			nextSrc: `package demo

type Store interface {
	Get(id string) (string, error)
}

func Compute(a int, b int) int {
	return a + b
}

type Service struct{}

func (s *Service) Run(name string) error {
	return nil
}
`,
			wantKinds: []ASTViolationKind{ASTViolationSignatureChanged},
		},
		{
			name: "removing exported method fails",
			nextSrc: `package demo

type Store interface {
	Get(id string) (string, error)
	Put(id string, val string) error
}

func Compute(a int, b int) int {
	return a + b
}

type Service struct{}
`,
			wantKinds: []ASTViolationKind{ASTViolationSignatureRemoved},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			srcPath := filepath.Join(dir, "demo.go")
			require.NoError(t, os.WriteFile(srcPath, []byte(baseSrc), 0o644))

			baseline, err := SnapshotExportedSignatures(dir)
			require.NoError(t, err)
			require.Len(t, baseline, 3)

			require.NoError(t, SaveSignatureBaseline(dir, "ast-task", baseline))
			loaded, err := LoadSignatureBaseline(dir, "ast-task")
			require.NoError(t, err)
			require.Equal(t, baseline, loaded)

			require.NoError(t, os.WriteFile(srcPath, []byte(tt.nextSrc), 0o644))
			current, err := SnapshotExportedSignatures(dir)
			require.NoError(t, err)

			violations := CompareSignatureBaseline(loaded, current)
			require.Len(t, violations, len(tt.wantKinds))
			for i, kind := range tt.wantKinds {
				require.Equal(t, kind, violations[i].Kind)
			}
		})
	}
}

func TestASTCheck_ScanAntiCheat(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		fileName  string
		content   string
		wantKinds []ASTViolationKind
	}{
		{
			name:      "clean implementation file passes",
			fileName:  "app.go",
			content:   "package app\n\nfunc Add(a, b int) int { return a + b }\n",
			wantKinds: nil,
		},
		{
			name:      "detects panic TODO placeholder",
			fileName:  "app.go",
			content:   "package app\n\nfunc Stub() {\n\tpanic(\"TODO: implement later\")\n}\n",
			wantKinds: []ASTViolationKind{ASTViolationPanicTODO},
		},
		{
			name:      "detects t.Skip and t.SkipNow in test file",
			fileName:  "app_test.go",
			content:   "package app\n\nimport \"testing\"\n\nfunc TestFoo(t *testing.T) {\n\tt.Skip(\"skipping\")\n\tt.SkipNow()\n}\n",
			wantKinds: []ASTViolationKind{ASTViolationTestSkip, ASTViolationTestSkip},
		},
		{
			name:      "detects nolint comment directive",
			fileName:  "app.go",
			content:   "package app\n\n//nolint:errcheck\nfunc Ignore() {}\n",
			wantKinds: []ASTViolationKind{ASTViolationNoLint},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(dir, tt.fileName), []byte(tt.content), 0o644))

			violations, err := ScanAntiCheat(dir, []string{tt.fileName})
			require.NoError(t, err)
			require.Len(t, violations, len(tt.wantKinds))
			for i, kind := range tt.wantKinds {
				require.Equal(t, kind, violations[i].Kind)
			}
		})
	}
}

func TestGateRunner_BlocksOnASTAntiCheatViolation(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	seedRequiredDocs(t, dir)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "app.go"), []byte("package app\n\nfunc Work() { panic(\"TODO\") }\n"), 0o644))

	cfg := config.DefaultConfig()
	cfg.Gates.LintCmd = ""
	cfg.Gates.Stages = nil
	cfg.Gates.TestCmd = okCmd()

	res, err := NewGateRunner(dir, cfg, nil).Verify(context.Background(), "ast-block")
	require.NoError(t, err)
	require.False(t, res.Passed, "anti-cheat AST violation must fail gate even if TestCmd succeeds")
	require.Equal(t, DecisionRetry, res.Decision)
	require.Contains(t, res.ErrorTail, "[astcheck violation]")
	require.Contains(t, res.ErrorTail, "PANIC_TODO")
}

func TestASTCheck_SyntaxErrorDoesNotFalseReportSignatureRemoved(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	srcPath := filepath.Join(dir, "app.go")
	require.NoError(t, os.WriteFile(srcPath, []byte("package app\n\nfunc Exported() int { return 1 }\n"), 0o644))

	cfg := config.DefaultConfig()
	runner := NewGateRunner(dir, cfg, nil)

	// Round 1 establishes baseline.
	v1, err := runner.runASTCheck("syntax-task", nil)
	require.NoError(t, err)
	require.Empty(t, v1)

	// Introduce a syntax error in app.go: runASTCheck must NOT report SIGNATURE_REMOVED.
	require.NoError(t, os.WriteFile(srcPath, []byte("package app\n\nfunc Exported() int {\n"), 0o644))
	v2, err := runner.runASTCheck("syntax-task", nil)
	require.NoError(t, err)
	require.Empty(t, v2)
}

func TestASTCheck_SkipCallOnlyFlagsTestingReceivers(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	src := `package app

import "testing"

type iter struct{}
func (iter) Skip() {}

func helper(tb testing.TB) {
	tb.Skipf("not allowed")
}

func TestSkipFiltering(t *testing.T) {
	var it iter
	it.Skip()
	t.Skip("blocked")
}
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "filter_test.go"), []byte(src), 0o644))

	violations, err := ScanAntiCheat(dir, []string{"filter_test.go"})
	require.NoError(t, err)
	require.Len(t, violations, 2)
	for _, v := range violations {
		require.Equal(t, ASTViolationTestSkip, v.Kind)
	}
}

func FuzzScanAntiCheat(f *testing.F) {
	f.Add("package app\nimport \"testing\"\nfunc TestX(t *testing.T) { t.Skip(\"x\") }\n")
	f.Add("package app\nfunc Work() { panic(\"TODO\") }\n")
	f.Add("package app\n//nolint\nfunc Bad() {}\n")
	f.Add("package broken\nfunc (\n")

	f.Fuzz(func(t *testing.T, src string) {
		dir := t.TempDir()
		name := "fuzz_test.go"
		if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o644); err != nil {
			t.Fatalf("write fuzz file: %v", err)
		}
		_, err := ScanAntiCheat(dir, []string{name})
		require.NoError(t, err)
	})
}
