package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/artisticbones/workflows/pkg/audit"
	"github.com/artisticbones/workflows/pkg/config"
	"github.com/artisticbones/workflows/pkg/gate"
	"github.com/artisticbones/workflows/pkg/state"
)

func TestNewServer_RegistersToolsAndPrompts(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		wantTools   []string
		wantPrompts []string
	}{
		{
			name:        "AC-08 registers core looper tools and workflow prompt",
			wantTools:   []string{"loop_doctor", "loop_verify", "loop_report", "loop_start", "loop_cleanup"},
			wantPrompts: []string{"loop_workflow"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			info := NewServer(t.TempDir())
			registeredTools := info.Server.ListTools()

			for _, want := range tt.wantTools {
				_, ok := registeredTools[want]
				require.True(t, ok, "missing registered MCP tool %q", want)
				require.Contains(t, info.Tools, want)
			}
			rawResp := info.Server.HandleMessage(context.Background(), json.RawMessage(`{"jsonrpc":"2.0","id":1,"method":"prompts/list"}`))
			respBytes, err := json.Marshal(rawResp)
			require.NoError(t, err)
			for _, want := range tt.wantPrompts {
				require.Contains(t, info.Prompts, want)
				require.Contains(t, string(respBytes), want)
			}
		})
	}
}

func TestBuildWorkflowPrompt_LoadsUserAgentsMD(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	custom := filepath.Join(dir, "custom-agent.md")
	require.NoError(t, os.WriteFile(custom, []byte("Always keep commits atomic.\n"), 0o644))

	got, err := buildWorkflowPrompt(dir, custom)
	require.NoError(t, err)
	require.Contains(t, got, "不要向用户提问")
	require.Contains(t, got, "Always keep commits atomic.")

	_, err = buildWorkflowPrompt(dir, filepath.Join(dir, "missing.md"))
	require.Error(t, err)
}

type testRoots struct{ roots []mcplib.Root }

func (r *testRoots) ListRoots(context.Context, mcplib.ListRootsRequest) (*mcplib.ListRootsResult, error) {
	return &mcplib.ListRootsResult{Roots: r.roots}, nil
}

func TestProjectSelection(t *testing.T) {
	t.Parallel()
	a := filepath.Join(t.TempDir(), "repo 中文")
	require.NoError(t, os.Mkdir(a, 0755))
	b := t.TempDir()
	path := filepath.ToSlash(a)
	if runtime.GOOS == "windows" {
		path = "/" + path
	}
	root := mcplib.Root{URI: (&url.URL{Scheme: "file", Path: path}).String()}
	client := &testRoots{}
	session := server.NewInProcessSessionWithHandlers("roots", nil, nil, client)
	var caps mcplib.ClientCapabilities
	require.NoError(t, json.Unmarshal([]byte(`{"roots":{}}`), &caps))
	session.SetClientCapabilities(caps)
	info := NewServer("")
	ctx := info.Server.WithContext(t.Context(), session)
	for _, tc := range []struct {
		name     string
		roots    []mcplib.Root
		explicit string
		want     string
	}{
		{"none", nil, "", ""},
		{"unique", []mcplib.Root{root}, "", a},
		{"multiple", []mcplib.Root{root, root}, "", ""},
		{"remote", []mcplib.Root{{URI: "https://example.com/"}}, "", ""},
		{"relative", []mcplib.Root{root}, ".", ""},
		{"explicit", []mcplib.Root{root}, b, b},
		{"fresh", []mcplib.Root{root}, "", a},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client.roots = tc.roots
			req := mcplib.CallToolRequest{}
			if tc.explicit != "" {
				req.Params.Arguments = map[string]any{"project_dir": tc.explicit}
			}
			result, err := info.Server.ListTools()["loop_doctor"].Handler(ctx, req)
			require.NoError(t, err)
			content := result.Content[0].(mcplib.TextContent).Text
			require.Equal(t, tc.want == "", result.IsError, content)
			if tc.want != "" {
				var report struct {
					Root string `json:"root_dir"`
				}
				require.NoError(t, json.Unmarshal([]byte(content), &report))
				require.Equal(t, tc.want, report.Root)
			}
		})
	}
	for _, tool := range info.Server.ListTools() {
		require.Contains(t, tool.Tool.InputSchema.Properties, "project_dir")
		result, err := tool.Handler(t.Context(), mcplib.CallToolRequest{})
		require.NoError(t, err)
		require.True(t, result.IsError)
	}
	fixed := NewServer(a)
	req := mcplib.CallToolRequest{}
	req.Params.Arguments = map[string]any{"project_dir": b}
	result, err := fixed.Server.ListTools()["loop_doctor"].Handler(ctx, req)
	require.NoError(t, err)
	require.True(t, result.IsError)
}

func TestLoopVerify_ExposesBreakerStateAndKeepsStdoutClean(t *testing.T) {
	dir := t.TempDir()
	_, err := config.InitWithOptions(dir, config.InitOptions{Lang: "go"})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".loop", "DESIGN.md"), []byte("# Design\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".loop", "TEST_PLAN.md"), []byte("# Test Plan\n"), 0o644))

	cfg := config.DefaultConfig()
	cfg.Gates.LintCmd = ""
	cfg.Gates.Stages = nil
	cfg.CircuitBreaker.MaxRounds = 5
	cfg.CircuitBreaker.StopOnSameError = false
	if runtime.GOOS == "windows" {
		cfg.Gates.TestCmd = "echo 2026-12-17T10:00:00Z FAIL TestDemo (0.01s) & exit /b 1"
	} else {
		cfg.Gates.TestCmd = "echo '2026-12-17T10:00:00Z FAIL TestDemo (0.01s)' && exit 1"
	}
	raw, err := yaml.Marshal(cfg)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(config.ConfigPath(dir), raw, 0o644))

	// Capture os.Stdout to assert pkg/mcp never writes non-JSON-RPC logs to stdout.
	origStdout := os.Stdout
	r, w, err := os.Pipe()
	require.NoError(t, err)
	os.Stdout = w
	t.Cleanup(func() {
		os.Stdout = origStdout
		_ = r.Close()
		_ = w.Close()
	})

	info := NewServer(dir)
	verifyHandler := info.Server.ListTools()["loop_verify"].Handler

	var lastResp struct {
		Decision        string `json:"decision"`
		Advice          string `json:"actionable_advice"`
		CurrentPhase    string `json:"current_phase"`
		PhaseTransition string `json:"phase_transition"`
		CircuitStatus   string `json:"circuit_status"`
		BreakerState    *struct {
			Tripped              bool   `json:"tripped"`
			ConsecutiveSameError int    `json:"consecutive_same_error"`
			LastErrorFingerprint string `json:"last_error_fingerprint"`
		} `json:"breaker_state"`
	}

	for round := 1; round <= 3; round++ {
		req := mcplib.CallToolRequest{}
		req.Params.Arguments = map[string]any{"task_name": "mcp-breaker-task"}
		res, callErr := verifyHandler(context.Background(), req)
		require.NoError(t, callErr)
		text := res.Content[0].(mcplib.TextContent).Text
		require.False(t, res.IsError, text)
		require.NoError(t, json.Unmarshal([]byte(text), &lastResp))
		require.Equal(t, "unit", lastResp.CurrentPhase)
		require.NotEmpty(t, lastResp.PhaseTransition)
		require.NotNil(t, lastResp.BreakerState)
		require.Len(t, lastResp.BreakerState.LastErrorFingerprint, 16)

		if round < 3 {
			require.Equal(t, gate.BreakerStatusOK, lastResp.CircuitStatus)
			require.False(t, lastResp.BreakerState.Tripped)
		} else {
			require.Equal(t, gate.BreakerStatusTripped, lastResp.CircuitStatus)
			require.True(t, lastResp.BreakerState.Tripped)
			require.Equal(t, 3, lastResp.BreakerState.ConsecutiveSameError)
			require.Equal(t, "STOP_CIRCUIT_BREAKER", lastResp.Decision)
			require.Contains(t, lastResp.PhaseTransition, gate.BreakerStatusTripped)
			require.NotContains(t, lastResp.Advice, "verify again")
			ev, err := state.Load(dir, "mcp-breaker-task")
			require.NoError(t, err)
			require.Len(t, ev.History, 3)
			require.Equal(t, lastResp.Decision, ev.History[2].Decision)
			require.Equal(t, ev.BreakerState, ev.History[2].BreakerState)
			entries, err := audit.LoadTrajectory(dir, "mcp-breaker-task")
			require.NoError(t, err)
			require.Len(t, entries, 3)
			require.Equal(t, audit.RewardPenalty, entries[2].Reward)
			require.FileExists(t, state.ReportPath(dir, "mcp-breaker-task"))
		}
	}

	require.NoError(t, w.Close())
	os.Stdout = origStdout
	var stdoutBuf bytes.Buffer
	_, err = io.Copy(&stdoutBuf, r)
	require.NoError(t, err)
	require.Empty(t, stdoutBuf.String(), "pkg/mcp must never emit logs to os.Stdout")
}
