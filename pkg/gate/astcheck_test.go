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
