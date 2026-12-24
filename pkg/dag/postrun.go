package dag

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/go-kit/log/level"

	"github.com/artisticbones/workflows/internal/executil"
	"github.com/artisticbones/workflows/pkg/config"
	"github.com/artisticbones/workflows/pkg/state"
)

type postRunMeta struct {
	RepoDir       string
	StateDir      string
	BlueprintName string
	RunJSONPath   string
	Status        string
	SingleTask    bool
}

type scoreEnvelope struct {
	RawScore   *float64 `json:"raw_score"`
	FinalScore *float64 `json:"final_score"`
}

func (s *Scheduler) runPostRunHook(ctx context.Context, bp *Blueprint, status string) error {
	hook := bp.PostRun
	if hook == nil && s.opts.Config != nil {
		hook = s.opts.Config.PostRun
	}
	if hook == nil || strings.TrimSpace(hook.Cmd) == "" {
		return nil
	}

	rootDir := s.opts.RootDir
	stateDir := ResolveStateDir(rootDir, s.opts.StateDir)
	runJSONPath := ""
	if p, err := RunStatePath(rootDir, s.opts.StateDir, bp.Name); err != nil {
		_ = level.Warn(s.opts.Logger).Log("msg", "failed to resolve run.json path for post_run hook", "blueprint", bp.Name, "err", err.Error())
	} else {
		runJSONPath = p
	}
	meta := postRunMeta{
		RepoDir:       rootDir,
		StateDir:      stateDir,
		BlueprintName: bp.Name,
		RunJSONPath:   runJSONPath,
		Status:        status,
		SingleTask:    s.opts.SingleTask,
	}

	res, execErr := executePostRun(ctx, *hook, meta)
	s.setPostRunResult(res)

	if execErr != nil {
		_ = level.Warn(s.opts.Logger).Log(
			"msg", "post_run hook failed",
			"blueprint", bp.Name,
			"exit_code", res.ExitCode,
			"duration_ms", res.DurationMS,
			"fail_on_error", hook.FailOnError,
			"err", execErr.Error(),
		)
		if hook.FailOnError {
			return fmt.Errorf("post_run hook failed: %w", execErr)
		}
		return nil
	}

	logArgs := []any{
		"msg", "post_run hook completed",
		"blueprint", bp.Name,
		"duration_ms", res.DurationMS,
	}
	if res.FinalScore != nil {
		logArgs = append(logArgs, "final_score", *res.FinalScore)
	}
	if res.RawScore != nil {
		logArgs = append(logArgs, "raw_score", *res.RawScore)
	}
	_ = level.Info(s.opts.Logger).Log(logArgs...)

	if hook.MinScore > 0 {
		if res.FinalScore == nil {
			err := fmt.Errorf("post_run min_score %.1f configured, but hook stdout did not provide JSON final_score", hook.MinScore)
			res.Passed = false
			res.Error = err.Error()
			s.setPostRunResult(res)
			_ = level.Warn(s.opts.Logger).Log("msg", "post_run score missing", "blueprint", bp.Name, "min_score", hook.MinScore)
			return err
		}
		if *res.FinalScore < hook.MinScore {
			err := fmt.Errorf("post_run final_score %.1f is below required min_score %.1f", *res.FinalScore, hook.MinScore)
			res.Passed = false
			res.Error = err.Error()
			s.setPostRunResult(res)
			_ = level.Warn(s.opts.Logger).Log("msg", "post_run score below threshold", "blueprint", bp.Name, "final_score", *res.FinalScore, "min_score", hook.MinScore)
			return err
		}
	}
	return nil
}

func executePostRun(parentCtx context.Context, hook config.PostRunConfig, meta postRunMeta) (*PostRunResult, error) {
	replacer := strings.NewReplacer(
		"{{REPO_DIR}}", meta.RepoDir,
		"{{STATE_DIR}}", meta.StateDir,
		"{{BLUEPRINT_NAME}}", meta.BlueprintName,
		"{{RUN_JSON}}", meta.RunJSONPath,
		"{{RUN_STATUS}}", meta.Status,
	)
	expanded := replacer.Replace(strings.TrimSpace(hook.Cmd))

	res := &PostRunResult{
		Cmd: expanded,
	}
	timeout := hook.Timeout()
	// Always detach from canceled run contexts so failed/interrupted runs can still be scored.
	runCtx, cancel := context.WithTimeout(context.WithoutCancel(parentCtx), timeout)
	defer cancel()

	cmd := buildPostRunCommand(runCtx, expanded)
	cmd.Dir = meta.RepoDir
	executil.ConfigureTreeKill(cmd)
	cmd.Env = append(os.Environ(),
		"LOOPER_REPO_DIR="+meta.RepoDir,
		"LOOPER_STATE_DIR="+meta.StateDir,
		"LOOPER_BLUEPRINT_NAME="+meta.BlueprintName,
		"LOOPER_RUN_JSON="+meta.RunJSONPath,
		"LOOPER_RUN_STATUS="+meta.Status,
		"LOOPER_SINGLE_TASK="+strconv.FormatBool(meta.SingleTask),
	)

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	start := time.Now()
	err := cmd.Run()
	res.DurationMS = time.Since(start).Milliseconds()
	if cmd.ProcessState != nil {
		res.ExitCode = cmd.ProcessState.ExitCode()
	}

	if raw, ok := parseScoreEnvelope(stdout.String()); ok {
		res.RawScore = raw.RawScore
		res.FinalScore = raw.FinalScore
	}

	if err != nil {
		res.Passed = false
		if res.ExitCode == 0 {
			res.ExitCode = -1
		}
		tail := strings.TrimSpace(state.TailLines(stderr.String()+"\n"+stdout.String(), 20))
		if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
			res.Error = fmt.Sprintf("timed out after %s: %s", timeout, tail)
			return res, fmt.Errorf("post_run timed out after %s: %w", timeout, runCtx.Err())
		}
		if tail != "" {
			res.Error = fmt.Sprintf("%v: %s", err, tail)
		} else {
			res.Error = err.Error()
		}
		return res, err
	}
	res.Passed = true
	return res, nil
}

func parseScoreEnvelope(stdout string) (scoreEnvelope, bool) {
	trimmed := strings.TrimSpace(stdout)
	if trimmed == "" {
		return scoreEnvelope{}, false
	}
	var env scoreEnvelope
	if err := json.Unmarshal([]byte(trimmed), &env); err == nil && (env.RawScore != nil || env.FinalScore != nil) {
		return env, true
	}
	// Fallback: tolerate preceding non-JSON log lines by checking the last line.
	lines := strings.Split(strings.ReplaceAll(trimmed, "\r\n", "\n"), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if !strings.HasPrefix(line, "{") {
			continue
		}
		if err := json.Unmarshal([]byte(line), &env); err == nil && (env.RawScore != nil || env.FinalScore != nil) {
			return env, true
		}
	}
	return scoreEnvelope{}, false
}
