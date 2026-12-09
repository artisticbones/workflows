package audit

import (
	"encoding/json"
	"fmt"
	"strings"
)

type agentVerdict struct {
	HasHighRisk bool      `json:"has_high_risk"`
	Findings    []Finding `json:"findings"`
}

func parseAgentOutput(raw string) (*agentVerdict, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, fmt.Errorf("empty output from audit agent")
	}

	// Prefer fenced code blocks (last valid verdict block wins).
	fencedBlocks := extractFencedBlocks(trimmed)
	for i := len(fencedBlocks) - 1; i >= 0; i-- {
		if v, ok := tryParseVerdictJSON(fencedBlocks[i]); ok {
			return v, nil
		}
	}

	// Fallback: scan JSON objects from right to left so stderr/prose braces do not break parsing.
	for i := len(trimmed) - 1; i >= 0; i-- {
		if trimmed[i] != '{' {
			continue
		}
		if v, ok := tryParseVerdictJSON(trimmed[i:]); ok {
			return v, nil
		}
	}

	return nil, fmt.Errorf("no valid audit verdict JSON object found in agent output: %q", trimmed)
}

func extractFencedBlocks(s string) []string {
	var blocks []string
	rest := s
	for {
		idx := strings.Index(rest, "```")
		if idx < 0 {
			break
		}
		afterOpen := rest[idx+3:]
		nl := strings.IndexByte(afterOpen, '\n')
		if nl < 0 {
			break
		}
		body := afterOpen[nl+1:]
		closeIdx := strings.Index(body, "```")
		if closeIdx < 0 {
			break
		}
		blocks = append(blocks, strings.TrimSpace(body[:closeIdx]))
		rest = body[closeIdx+3:]
	}
	return blocks
}

func tryParseVerdictJSON(s string) (*agentVerdict, bool) {
	var raw json.RawMessage
	dec := json.NewDecoder(strings.NewReader(strings.TrimSpace(s)))
	if err := dec.Decode(&raw); err != nil {
		return nil, false
	}
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(raw, &keys); err != nil {
		return nil, false
	}
	_, hasRisk := keys["has_high_risk"]
	_, hasFindings := keys["findings"]
	if !hasRisk && !hasFindings {
		return nil, false
	}
	var verdict agentVerdict
	if err := json.Unmarshal(raw, &verdict); err != nil {
		return nil, false
	}
	return &verdict, true
}
