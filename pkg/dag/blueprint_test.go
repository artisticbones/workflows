package dag

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/artisticbones/workflows/pkg/config"
)

func TestBlueprint_ValidationAndEffectiveFields(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		yaml      string
		runnable  bool
		wantErr   string
		checkFunc func(t *testing.T, bp *Blueprint)
	}{
		{
			name: "defaults merge_policy to auto",
			yaml: `
version: "1"
name: "auto-default"
nodes:
  - id: "N1_OK"
    gate_cmd: "echo ok"
`,
			runnable: true,
			checkFunc: func(t *testing.T, bp *Blueprint) {
				require.Equal(t, MergePolicyAuto, bp.EffectiveMergePolicy())
				stages := bp.Nodes[0].EffectiveStages()
				require.Len(t, stages, 1)
				require.Equal(t, "dag", stages[0].Name)
				require.Equal(t, "echo ok", stages[0].Cmd)
			},
		},
		{
			name: "accepts explicit manual merge_policy and node stages",
			yaml: `
version: "1"
name: "manual-stages"
merge_policy: "manual"
required_docs:
  - ".loop/SPEC.md"
lint_cmd: "go vet ./..."
nodes:
  - id: "N1_MULTI"
    verify_first: true
    stages:
      - name: "unit"
        cmd: "go test ./..."
      - name: "smoke"
        cmd: "go test -tags=smoke ./..."
        continue_on_fail: true
`,
			runnable: true,
			checkFunc: func(t *testing.T, bp *Blueprint) {
				require.Equal(t, MergePolicyManual, bp.EffectiveMergePolicy())
				require.Equal(t, []string{".loop/SPEC.md"}, bp.RequiredDocs)
				require.Equal(t, "go vet ./...", bp.LintCmd)
				require.True(t, bp.Nodes[0].VerifyFirst)
				require.Len(t, bp.Nodes[0].EffectiveStages(), 2)
			},
		},
		{
			name: "rejects invalid merge_policy",
			yaml: `
version: "1"
name: "bad-policy"
merge_policy: "rebase"
nodes:
  - id: "N1"
    gate_cmd: "echo ok"
`,
			wantErr: "invalid merge_policy",
		},
		{
			name: "rejects node setting both gate_cmd and stages",
			yaml: `
version: "1"
name: "both-gate-and-stages"
nodes:
  - id: "N1"
    gate_cmd: "echo ok"
    stages:
      - name: "unit"
        cmd: "echo unit"
`,
			wantErr: "specify either gate_cmd or stages, not both",
		},
		{
			name: "rejects duplicate stage names",
			yaml: `
version: "1"
name: "dup-stage"
nodes:
  - id: "N1"
    stages:
      - name: "unit"
        cmd: "echo 1"
      - name: "unit"
        cmd: "echo 2"
`,
			wantErr: "unique name and non-empty cmd required",
		},
		{
			name: "runnable rejects missing gate_cmd and stages",
			yaml: `
version: "1"
name: "missing-cmd"
nodes:
  - id: "N1"
`,
			runnable: true,
			wantErr:  "gate_cmd or stages is required",
		},
		{
			name: "runnable rejects manual single-node blueprint without name",
			yaml: `
version: "1"
merge_policy: "manual"
nodes:
  - id: "N1"
    gate_cmd: "echo 1"
`,
			runnable: true,
			wantErr:  "blueprint name is required",
		},
		{
			name: "rejects required_docs escaping repository root",
			yaml: `
version: "1"
name: "bad-doc"
required_docs:
  - "../secret.md"
nodes:
  - id: "N1"
    gate_cmd: "echo 1"
`,
			wantErr: "path escapes repository root",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			bp, err := ParseBlueprint([]byte(tt.yaml))
			if tt.wantErr != "" && !tt.runnable {
				require.Error(t, err)
				require.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			if tt.runnable {
				err = bp.ValidateRunnable()
				if tt.wantErr != "" {
					require.Error(t, err)
					require.Contains(t, err.Error(), tt.wantErr)
					return
				}
				require.NoError(t, err)
			}
			if tt.checkFunc != nil {
				tt.checkFunc(t, bp)
			}
		})
	}
}

func TestFromTaskConfig(t *testing.T) {
	t.Parallel()

	cfg := config.DefaultConfig()
	cfg.Gates.LintCmd = "go vet ./..."
	cfg.Gates.RequiredDocs = []string{".loop/SPEC.md"}
	cfg.CircuitBreaker.StopOnSameError = true
	cfg.CircuitBreaker.RollbackOnRegression = false

	bp, err := FromTaskConfig("feat-login", cfg)
	require.NoError(t, err)
	require.Equal(t, "feat-login", bp.Name)
	require.Equal(t, MergePolicyManual, bp.EffectiveMergePolicy())
	require.Equal(t, []string{".loop/SPEC.md"}, bp.RequiredDocs)
	require.Equal(t, "go vet ./...", bp.LintCmd)
	require.Len(t, bp.Nodes, 1)
	node := bp.Nodes[0]
	require.Equal(t, "feat-login", node.ID)
	require.True(t, node.VerifyFirst)
	require.NotNil(t, node.StopOnSameError)
	require.True(t, *node.StopOnSameError)
	require.NotNil(t, node.RollbackOnRegression)
	require.False(t, *node.RollbackOnRegression)
	require.NotEmpty(t, node.Stages)
}

func TestTemplates_AllValidRunnable(t *testing.T) {
	t.Parallel()

	templates := ListTemplates()
	require.GreaterOrEqual(t, len(templates), 4)

	for _, tmpl := range templates {
		t.Run(tmpl.Name, func(t *testing.T) {
			t.Parallel()
			raw, err := RenderTemplate(tmpl.Name, "demo-bp", "go")
			require.NoError(t, err)
			bp, err := ParseBlueprint(raw)
			require.NoError(t, err)
			require.NoError(t, bp.ValidateRunnable())
			_, err = TopoSort(bp)
			require.NoError(t, err)
		})
	}

	_, err := RenderTemplate("nonexistent", "demo", "go")
	require.Error(t, err)
}

func TestBlueprintRunState_CustomStateDir(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	customDir := filepath.Join(t.TempDir(), "bp-state")

	st := &BlueprintRunState{
		Name:              "demo-bp",
		BlueprintPath:     filepath.Join(root, "BLUEPRINT.yaml"),
		IntegrationBranch: "loop/demo-bp",
		MergePolicy:       MergePolicyManual,
		Status:            BlueprintStatusRunning,
		Nodes: map[string]*NodeRunState{
			"N1": {ID: "N1", TaskName: "dag-N1", Status: NodeStatusPassed},
		},
	}
	require.NoError(t, SaveRunState(root, customDir, st))

	loaded, err := LoadRunState(root, customDir, "demo-bp")
	require.NoError(t, err)
	require.Equal(t, "demo-bp", loaded.Name)
	require.Equal(t, "loop/demo-bp", loaded.IntegrationBranch)
	require.Equal(t, NodeStatusPassed, loaded.Nodes["N1"].Status)

	all, err := ListRunStates(root, customDir)
	require.NoError(t, err)
	require.Len(t, all, 1)
	require.Equal(t, "demo-bp", all[0].Name)

	// Default state directory should remain untouched.
	defaultPath, err := RunStatePath(root, "", "demo-bp")
	require.NoError(t, err)
	_, statErr := os.Stat(defaultPath)
	require.True(t, os.IsNotExist(statErr))
}

func TestPlan_ComputesWavesAndSerialConflicts(t *testing.T) {
	t.Parallel()

	bp, err := LoadBlueprint(filepath.Join("..", "..", "examples", "BLUEPRINT.yaml"))
	require.NoError(t, err)

	plan, err := Plan(bp, 3)
	require.NoError(t, err)
	require.Equal(t, bp.Name, plan.Name)
	require.Len(t, plan.Order, 4)
	require.GreaterOrEqual(t, len(plan.Waves), 2)
	// N1 and N2 should share wave 1 while N3 waits due to write_set overlap with N2.
	require.ElementsMatch(t, []string{"N1_REDIS_STORE", "N2_RULE_PARSER"}, plan.Waves[0].Nodes)
	require.Len(t, plan.SerialConflicts, 1)
	require.Equal(t, "N2_RULE_PARSER", plan.SerialConflicts[0].NodeA)
	require.Equal(t, "N3_RULE_VALIDATOR", plan.SerialConflicts[0].NodeB)
}

func TestCheckProtectedNewTestDeadlock_DetectsStages(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "pkg", "empty"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "pkg", "empty", "a.go"), []byte("package empty\n"), 0o644))

	cfg := config.DefaultConfig()
	cfg.Gates.ProtectNewFiles = true
	node := NodeSpec{
		ID:       "N_STAGES",
		WriteSet: []string{"pkg/empty/"},
		Stages:   []config.StageConfig{{Name: "unit", Cmd: "go test ./pkg/empty/..."}},
	}
	err := CheckProtectedNewTestDeadlock(root, node, cfg)
	require.ErrorContains(t, err, "config conflict")
}
