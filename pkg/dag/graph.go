package dag

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/artisticbones/workflows/pkg/state"
)

// Graph output format constants accepted by blueprint graph.
const (
	GraphFormatASCII   = "ascii"
	GraphFormatMermaid = "mermaid"
	GraphFormatJSON    = "json"
)

// GraphEdge represents a directed depends_on edge between two Blueprint nodes.
type GraphEdge struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// GraphNode combines static topology metadata with persisted runtime and evidence details.
type GraphNode struct {
	ID             string   `json:"id"`
	Wave           int      `json:"wave"`
	Status         string   `json:"status"`
	Attempts       int      `json:"attempts,omitempty"`
	CurrentStage   string   `json:"current_stage,omitempty"`
	Round          int      `json:"round,omitempty"`
	BreakerStatus  string   `json:"breaker_status,omitempty"`
	BreakerTripped bool     `json:"breaker_tripped,omitempty"`
	PendingResume  bool     `json:"pending_resume,omitempty"`
	DependsOn      []string `json:"depends_on,omitempty"`
	WriteSet       []string `json:"write_set,omitempty"`
	LastError      string   `json:"last_error,omitempty"`
}

// GraphWave groups nodes dispatched in the same concurrent wave.
type GraphWave struct {
	Wave  int         `json:"wave"`
	Nodes []GraphNode `json:"nodes"`
}

// GraphView is the format-neutral snapshot rendered as ASCII, Mermaid, or JSON.
type GraphView struct {
	Name              string           `json:"name"`
	Status            string           `json:"status"`
	MergePolicy       string           `json:"merge_policy"`
	IntegrationBranch string           `json:"integration_branch,omitempty"`
	MaxConcurrency    int              `json:"max_concurrency,omitempty"`
	TotalNodes        int              `json:"total_nodes"`
	PassedNodes       int              `json:"passed_nodes"`
	RunningNodes      int              `json:"running_nodes"`
	PausedNodes       int              `json:"paused_nodes"`
	FailedNodes       int              `json:"failed_nodes"`
	SkippedNodes      int              `json:"skipped_nodes"`
	PendingNodes      int              `json:"pending_nodes"`
	Waves             []GraphWave      `json:"waves"`
	Edges             []GraphEdge      `json:"edges,omitempty"`
	SerialConflicts   []SerialConflict `json:"serial_conflicts,omitempty"`
	PostRun           *PostRunResult   `json:"post_run,omitempty"`
}

// IsTerminalBlueprintStatus reports whether status represents a finished or paused state
// where --watch should stop polling.
func IsTerminalBlueprintStatus(status string) bool {
	switch status {
	case BlueprintStatusPassed, BlueprintStatusFailed, BlueprintStatusPaused, BlueprintStatusMerged, BlueprintStatusCleaned:
		return true
	default:
		return false
	}
}

// BuildGraphView merges static Blueprint topology (when available) with persisted
// BlueprintRunState and per-node live or archived evidence.json snapshots.
func BuildGraphView(bp *Blueprint, st *BlueprintRunState, maxConcurrency int) (*GraphView, error) {
	if bp == nil && st == nil {
		return nil, fmt.Errorf("blueprint or run state is required to build graph")
	}

	view := &GraphView{Status: NodeStatusPending}
	if st != nil {
		view.Name = st.Name
		view.Status = st.Status
		view.MergePolicy = st.MergePolicy
		view.IntegrationBranch = st.IntegrationBranch
		view.MaxConcurrency = st.MaxConcurrency
		view.PostRun = st.PostRun
	}
	if bp != nil {
		if view.Name == "" {
			view.Name = bp.Name
		}
		if view.MergePolicy == "" {
			view.MergePolicy = bp.EffectiveMergePolicy()
		}
		if maxConcurrency <= 0 && st != nil && st.MaxConcurrency > 0 {
			maxConcurrency = st.MaxConcurrency
		}
		plan, err := Plan(bp, maxConcurrency)
		if err != nil {
			return nil, fmt.Errorf("plan blueprint graph: %w", err)
		}
		view.MaxConcurrency = plan.MaxConcurrency
		view.SerialConflicts = plan.SerialConflicts

		nodesByID := make(map[string]NodeSpec, len(bp.Nodes))
		for _, n := range bp.Nodes {
			nodesByID[n.ID] = n
			for _, dep := range n.DependsOn {
				view.Edges = append(view.Edges, GraphEdge{From: dep, To: n.ID})
			}
		}

		for _, w := range plan.Waves {
			gw := GraphWave{Wave: w.Wave, Nodes: make([]GraphNode, 0, len(w.Nodes))}
			for _, id := range w.Nodes {
				spec := nodesByID[id]
				var ns *NodeRunState
				if st != nil {
					ns = st.Nodes[id]
				}
				gn := buildGraphNode(id, w.Wave, &spec, ns)
				view.tally(gn.Status)
				gw.Nodes = append(gw.Nodes, gn)
			}
			view.Waves = append(view.Waves, gw)
		}
		return view, nil
	}

	// Fallback when only run.json is available (e.g. blueprint YAML was moved or deleted).
	ids := make([]string, 0, len(st.Nodes))
	for id := range st.Nodes {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	gw := GraphWave{Wave: 1, Nodes: make([]GraphNode, 0, len(ids))}
	for _, id := range ids {
		gn := buildGraphNode(id, 1, nil, st.Nodes[id])
		view.tally(gn.Status)
		gw.Nodes = append(gw.Nodes, gn)
	}
	view.Waves = []GraphWave{gw}
	return view, nil
}

func (v *GraphView) tally(status string) {
	v.TotalNodes++
	switch status {
	case NodeStatusPassed:
		v.PassedNodes++
	case NodeStatusRunning:
		v.RunningNodes++
	case NodeStatusPaused:
		v.PausedNodes++
	case NodeStatusFailed:
		v.FailedNodes++
	case NodeStatusSkipped:
		v.SkippedNodes++
	default:
		v.PendingNodes++
	}
}

func buildGraphNode(id string, wave int, spec *NodeSpec, ns *NodeRunState) GraphNode {
	gn := GraphNode{
		ID:     id,
		Wave:   wave,
		Status: NodeStatusPending,
	}
	if spec != nil {
		gn.DependsOn = slices.Clone(spec.DependsOn)
		gn.WriteSet = slices.Clone(spec.WriteSet)
	}
	if ns != nil {
		if ns.Status != "" {
			gn.Status = ns.Status
		}
		gn.Attempts = ns.Attempts
		gn.LastError = ns.LastError
		if ev := loadNodeEvidenceBestEffort(ns); ev != nil {
			gn.Round = ev.CurrentRound
			gn.CurrentStage = resolveActiveStage(ev, spec)
			gn.PendingResume = ev.PendingResume != nil
			if ev.BreakerState != nil {
				gn.BreakerStatus = ev.BreakerState.Status
				gn.BreakerTripped = ev.BreakerState.Tripped
			}
		}
	}
	return gn
}

func loadNodeEvidenceBestEffort(ns *NodeRunState) *state.Evidence {
	if ns == nil || ns.TaskName == "" {
		return nil
	}
	var candidates []string
	if ns.Worktree != "" {
		candidates = append(candidates, state.EvidencePath(ns.Worktree, ns.TaskName))
	}
	if ns.ArchivedDir != "" {
		candidates = append(candidates, filepath.Join(ns.ArchivedDir, "evidence.json"))
	}
	for _, p := range candidates {
		raw, err := os.ReadFile(p)
		if err != nil {
			// Best-effort read: live worktree may already be cleaned or archive missing.
			continue
		}
		var ev state.Evidence
		if err := json.Unmarshal(raw, &ev); err != nil {
			// Ignore malformed/in-flight evidence so graph rendering remains read-only and resilient.
			continue
		}
		return &ev
	}
	return nil
}

func resolveActiveStage(ev *state.Evidence, spec *NodeSpec) string {
	if ev == nil {
		return ""
	}
	if ev.PendingResume != nil && strings.TrimSpace(ev.PendingResume.Stage) != "" {
		return ev.PendingResume.Stage
	}
	if strings.TrimSpace(ev.CurrentPhase) != "" {
		return ev.CurrentPhase
	}
	if spec != nil {
		stages := spec.EffectiveStages()
		if len(stages) > 0 && ev.CurrentStageIndex >= 0 && ev.CurrentStageIndex < len(stages) {
			return stages[ev.CurrentStageIndex].Name
		}
	}
	return ""
}

// RenderGraphASCII renders view as a compact, dependency-annotated ASCII wave topology.
func RenderGraphASCII(view *GraphView) string {
	if view == nil {
		return ""
	}
	var b strings.Builder
	pct := 0
	if view.TotalNodes > 0 {
		pct = view.PassedNodes * 100 / view.TotalNodes
	}
	fmt.Fprintf(&b, "Blueprint: %s  status=%s  progress=%d/%d (%d%%)  policy=%s",
		view.Name, view.Status, view.PassedNodes, view.TotalNodes, pct, view.MergePolicy)
	if view.IntegrationBranch != "" {
		fmt.Fprintf(&b, "  branch=%s", view.IntegrationBranch)
	}
	b.WriteByte('\n')
	fmt.Fprintf(&b, "%s  [pass=%d run=%d pause=%d fail=%d skip=%d wait=%d]\n",
		renderProgressBar(view.PassedNodes, view.TotalNodes, 20),
		view.PassedNodes, view.RunningNodes, view.PausedNodes, view.FailedNodes, view.SkippedNodes, view.PendingNodes)

	for i, w := range view.Waves {
		fmt.Fprintf(&b, "\nWave %d\n", w.Wave)
		for _, n := range w.Nodes {
			fmt.Fprintf(&b, "  %s %s", statusBadge(n.Status), n.ID)
			var meta []string
			if stageInfo := formatStageRound(n); stageInfo != "" {
				meta = append(meta, stageInfo)
			}
			if n.Attempts > 0 {
				meta = append(meta, fmt.Sprintf("attempts=%d", n.Attempts))
			}
			if n.BreakerTripped {
				meta = append(meta, state.BreakerStatusTripped)
			}
			if n.PendingResume {
				meta = append(meta, "pending_resume")
			}
			if len(meta) > 0 {
				fmt.Fprintf(&b, "  (%s)", strings.Join(meta, ", "))
			}
			b.WriteByte('\n')
			if len(n.DependsOn) > 0 {
				fmt.Fprintf(&b, "         <- depends_on: %s\n", strings.Join(n.DependsOn, ", "))
			}
			if n.LastError != "" && (n.Status == NodeStatusFailed || n.Status == NodeStatusPaused || n.Status == NodeStatusSkipped) {
				fmt.Fprintf(&b, "         ! %s\n", singleLinePreview(n.LastError, 100))
			}
		}
		if i < len(view.Waves)-1 {
			b.WriteString("    |\n    v\n")
		}
	}

	if len(view.SerialConflicts) > 0 {
		b.WriteString("\nSerialized by write_set overlap:\n")
		for _, c := range view.SerialConflicts {
			fmt.Fprintf(&b, "  - %s <-> %s\n", c.NodeA, c.NodeB)
		}
	}
	if view.PostRun != nil {
		scoreText := ""
		if view.PostRun.FinalScore != nil {
			scoreText = fmt.Sprintf(" final_score=%.1f", *view.PostRun.FinalScore)
		}
		fmt.Fprintf(&b, "\nPost-run: passed=%v exit=%d duration=%dms%s\n",
			view.PostRun.Passed, view.PostRun.ExitCode, view.PostRun.DurationMS, scoreText)
	}
	return b.String()
}

// RenderGraphMermaid renders view as a Mermaid flowchart LR diagram with status classes.
func RenderGraphMermaid(view *GraphView) string {
	if view == nil {
		return ""
	}
	var b strings.Builder
	b.WriteString("flowchart LR\n")

	idMap := make(map[string]string)
	idx := 0
	for _, w := range view.Waves {
		fmt.Fprintf(&b, "    subgraph W%d[\"Wave %d\"]\n", w.Wave, w.Wave)
		for _, n := range w.Nodes {
			idx++
			mid := fmt.Sprintf("N%d", idx)
			idMap[n.ID] = mid
			label := mermaidNodeLabel(n)
			fmt.Fprintf(&b, "        %s[\"%s\"]:::%s\n", mid, label, mermaidClass(n.Status))
		}
		b.WriteString("    end\n")
	}

	for _, e := range view.Edges {
		from, okF := idMap[e.From]
		to, okT := idMap[e.To]
		if okF && okT {
			fmt.Fprintf(&b, "    %s --> %s\n", from, to)
		}
	}
	for _, c := range view.SerialConflicts {
		a, okA := idMap[c.NodeA]
		bID, okB := idMap[c.NodeB]
		if okA && okB {
			fmt.Fprintf(&b, "    %s -. \"write_set\" .- %s\n", a, bID)
		}
	}

	b.WriteString("    classDef passed fill:#d1fae5,stroke:#059669,color:#065f46\n")
	b.WriteString("    classDef running fill:#dbeafe,stroke:#2563eb,color:#1e40af\n")
	b.WriteString("    classDef paused fill:#fef3c7,stroke:#d97706,color:#92400e\n")
	b.WriteString("    classDef failed fill:#fee2e2,stroke:#dc2626,color:#991b1b\n")
	b.WriteString("    classDef skipped fill:#f3f4f6,stroke:#6b7280,color:#374151\n")
	b.WriteString("    classDef pending fill:#f8fafc,stroke:#94a3b8,color:#334155\n")
	return b.String()
}

func formatStageRound(n GraphNode) string {
	if n.CurrentStage != "" {
		if n.Round > 0 {
			return fmt.Sprintf("%s r%d", n.CurrentStage, n.Round)
		}
		return n.CurrentStage
	}
	if n.Round > 0 {
		return fmt.Sprintf("r%d", n.Round)
	}
	return ""
}

func sanitizeMermaidText(raw string) string {
	r := strings.NewReplacer(
		"\r\n", " ",
		"\r", " ",
		"\n", " ",
		`"`, "'",
		"[", "(",
		"]", ")",
		"<", "&lt;",
		">", "&gt;",
		"#", " ",
		";", ",",
	)
	return strings.TrimSpace(r.Replace(raw))
}

func mermaidNodeLabel(n GraphNode) string {
	detail := strings.ToUpper(n.Status)
	if stageInfo := formatStageRound(n); stageInfo != "" {
		detail += " · " + stageInfo
	}
	if n.BreakerTripped {
		detail += " · " + state.BreakerStatusTripped
	}
	if n.PendingResume {
		detail += " · pending_resume"
	}
	return sanitizeMermaidText(n.ID + " / " + detail)
}

func mermaidClass(status string) string {
	switch status {
	case NodeStatusPassed, NodeStatusRunning, NodeStatusPaused, NodeStatusFailed, NodeStatusSkipped:
		return status
	default:
		return NodeStatusPending
	}
}

func statusBadge(status string) string {
	switch status {
	case NodeStatusPassed:
		return "[PASS]"
	case NodeStatusRunning:
		return "[RUN ]"
	case NodeStatusPaused:
		return "[PAUS]"
	case NodeStatusFailed:
		return "[FAIL]"
	case NodeStatusSkipped:
		return "[SKIP]"
	default:
		return "[WAIT]"
	}
}

func renderProgressBar(done, total, width int) string {
	if width <= 0 {
		return ""
	}
	filled := 0
	if total > 0 {
		filled = done * width / total
		if filled > width {
			filled = width
		}
	}
	return "[" + strings.Repeat("#", filled) + strings.Repeat("-", width-filled) + "]"
}

func singleLinePreview(s string, maxLen int) string {
	line := strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", " "), "\n", " "))
	if maxLen <= 0 {
		return ""
	}
	runes := []rune(line)
	if len(runes) <= maxLen {
		return line
	}
	if maxLen <= 3 {
		return string(runes[:maxLen])
	}
	return string(runes[:maxLen-3]) + "..."
}
