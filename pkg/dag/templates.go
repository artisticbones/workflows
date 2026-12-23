package dag

import (
	"fmt"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/artisticbones/workflows/pkg/config"
)

// TemplateInfo describes a built-in blueprint template exposed by `looper blueprint init`.
type TemplateInfo struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

const (
	// TemplateSingleStage generates a minimal single-node, single-gate blueprint.
	TemplateSingleStage = "single-stage"
	// TemplateMultiStage generates a single-node blueprint with ordered unit/mock/smoke/e2e stages.
	TemplateMultiStage = "multi-stage"
	// TemplateParallelModules generates two disjoint parallel module nodes feeding an integration node.
	TemplateParallelModules = "parallel-modules"
	// TemplateRefactorFuzz generates a refactor node followed by a race/fuzz verification node.
	TemplateRefactorFuzz = "refactor-fuzz"
)

var builtinTemplates = []TemplateInfo{
	{Name: TemplateSingleStage, Description: "Minimal single-node blueprint with one gate command"},
	{Name: TemplateMultiStage, Description: "Single-node blueprint with ordered multi-stage verification (unit/mock/smoke/e2e)"},
	{Name: TemplateParallelModules, Description: "Two disjoint parallel module nodes feeding one integration node"},
	{Name: TemplateRefactorFuzz, Description: "Refactor implementation node followed by race and fuzz verification"},
}

// ListTemplates returns metadata for all built-in blueprint templates.
func ListTemplates() []TemplateInfo {
	out := make([]TemplateInfo, len(builtinTemplates))
	copy(out, builtinTemplates)
	return out
}

// RenderTemplate builds a valid YAML blueprint from a built-in template name.
func RenderTemplate(templateName, bpName, lang string) ([]byte, error) {
	tmpl := strings.TrimSpace(templateName)
	if tmpl == "" {
		tmpl = TemplateParallelModules
	}
	name := strings.TrimSpace(bpName)
	if name == "" {
		name = "my-blueprint"
	}
	cfg := config.ConfigForLanguage(lang)
	gateCmd := defaultGateCommand(cfg)
	lintCmd := cfg.Gates.LintCmd

	boolPtr := func(v bool) *bool { return &v }
	var bp Blueprint
	switch tmpl {
	case TemplateSingleStage:
		bp = Blueprint{
			Version:        "1",
			Name:           name,
			MaxConcurrency: 1,
			MergePolicy:    MergePolicyManual,
			LintCmd:        lintCmd,
			Nodes: []NodeSpec{{
				ID:          "N1_TASK",
				Description: "Implement target change and pass the gate command",
				WriteSet:    []string{"pkg/"},
				GateCmd:     gateCmd,
				VerifyFirst: true,
			}},
		}
	case TemplateMultiStage:
		stages := cfg.Gates.EffectiveStages()
		if len(stages) == 0 {
			stages = []config.StageConfig{{Name: "unit", Cmd: gateCmd}}
		}
		bp = Blueprint{
			Version:        "1",
			Name:           name,
			MaxConcurrency: 1,
			MergePolicy:    MergePolicyManual,
			RequiredDocs:   append([]string(nil), cfg.Gates.RequiredDocs...),
			LintCmd:        lintCmd,
			Nodes: []NodeSpec{{
				ID:                   "N1_MULTI_STAGE",
				Description:          "Implement change and advance through ordered verification stages",
				Stages:               stages,
				StopOnSameError:      boolPtr(true),
				RollbackOnRegression: boolPtr(true),
				VerifyFirst:          true,
			}},
		}
	case TemplateParallelModules:
		bp = Blueprint{
			Version:        "1",
			Name:           name,
			MaxConcurrency: 2,
			MergePolicy:    MergePolicyManual,
			LintCmd:        lintCmd,
			Nodes: []NodeSpec{
				{
					ID:          "N1_MODULE_A",
					Description: "Implement module A in isolation",
					WriteSet:    []string{"pkg/modulea/"},
					GateCmd:     gateCmd,
				},
				{
					ID:          "N2_MODULE_B",
					Description: "Implement module B in isolation",
					WriteSet:    []string{"pkg/moduleb/"},
					GateCmd:     gateCmd,
				},
				{
					ID:          "N3_INTEGRATE",
					Description: "Integrate modules A and B once both are merged",
					DependsOn:   []string{"N1_MODULE_A", "N2_MODULE_B"},
					WriteSet:    []string{"pkg/integration/"},
					GateCmd:     gateCmd,
				},
			},
		}
	case TemplateRefactorFuzz:
		fuzzCmd := gateCmd
		if strings.EqualFold(cfg.Language, "go") {
			fuzzCmd = "go test -race -count=1 ./..."
		}
		bp = Blueprint{
			Version:        "1",
			Name:           name,
			MaxConcurrency: 1,
			MergePolicy:    MergePolicyManual,
			LintCmd:        lintCmd,
			Nodes: []NodeSpec{
				{
					ID:          "N1_REFACTOR",
					Description: "Apply scoped refactor while keeping existing contracts intact",
					WriteSet:    []string{"pkg/"},
					GateCmd:     gateCmd,
				},
				{
					ID:          "N2_VERIFY_RACE_FUZZ",
					Description: "Run race detector and fuzz smoke verification",
					DependsOn:   []string{"N1_REFACTOR"},
					WriteSet:    []string{"pkg/"},
					GateCmd:     fuzzCmd,
				},
			},
		}
	default:
		names := make([]string, 0, len(builtinTemplates))
		for _, t := range builtinTemplates {
			names = append(names, t.Name)
		}
		return nil, fmt.Errorf("unknown blueprint template %q (available: %s)", tmpl, strings.Join(names, ", "))
	}

	if err := bp.ValidateRunnable(); err != nil {
		return nil, fmt.Errorf("rendered template %q invalid: %w", tmpl, err)
	}
	raw, err := yaml.Marshal(&bp)
	if err != nil {
		return nil, fmt.Errorf("marshal template %q: %w", tmpl, err)
	}
	return raw, nil
}

func defaultGateCommand(cfg *config.Config) string {
	if cfg == nil {
		return "make test"
	}
	if stages := cfg.Gates.EffectiveStages(); len(stages) > 0 && strings.TrimSpace(stages[0].Cmd) != "" {
		return stages[0].Cmd
	}
	if strings.TrimSpace(cfg.Gates.TestCmd) != "" {
		return cfg.Gates.TestCmd
	}
	return "make test"
}
