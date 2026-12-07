package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"reflect"
	"strings"
	"time"
)

type DiffSuite struct {
	IgnoreFields []string   `json:"ignore_fields"`
	Cases        []DiffCase `json:"cases"`
}

type DiffCase struct {
	ID      string            `json:"id"`
	Method  string            `json:"method"`
	Path    string            `json:"path"`
	Headers map[string]string `json:"headers"`
	Body    json.RawMessage   `json:"body"`
}

func main() {
	envA := flag.String("envA", "", "Baseline environment base URL (e.g. http://localhost:8080)")
	envB := flag.String("envB", "", "Candidate environment base URL (e.g. http://localhost:8081)")
	casesFile := flag.String("cases", "test/diff/cases.json", "Path to AB diff cases JSON")
	flag.Parse()

	if *envA == "" || *envB == "" {
		fmt.Fprintln(os.Stderr, "Usage: go run ./test/diff/main.go -envA=<url> -envB=<url> [-cases=test/diff/cases.json]")
		os.Exit(2)
	}

	raw, err := os.ReadFile(*casesFile)
	if err != nil {
		fmt.Fprintf(os.Stderr, "read cases file failed: %v\n", err)
		os.Exit(2)
	}

	var suite DiffSuite
	if err := json.Unmarshal(raw, &suite); err != nil {
		fmt.Fprintf(os.Stderr, "parse cases file failed: %v\n", err)
		os.Exit(2)
	}

	ignoreSet := make(map[string]struct{}, len(suite.IgnoreFields))
	for _, f := range suite.IgnoreFields {
		ignoreSet[f] = struct{}{}
	}

	client := &http.Client{Timeout: 10 * time.Second}
	failed := 0

	for _, tc := range suite.Cases {
		statusA, bodyA, errA := doRequest(client, strings.TrimRight(*envA, "/")+tc.Path, tc)
		statusB, bodyB, errB := doRequest(client, strings.TrimRight(*envB, "/")+tc.Path, tc)
		if errA != nil || errB != nil {
			fmt.Printf("[FAIL] %s: request error envA=%v envB=%v\n", tc.ID, errA, errB)
			failed++
			continue
		}

		if statusA != statusB {
			fmt.Printf("[FAIL] %s: status mismatch envA=%d envB=%d\n", tc.ID, statusA, statusB)
			failed++
			continue
		}

		diffs, err := compareJSON(bodyA, bodyB, ignoreSet)
		if err != nil {
			fmt.Printf("[FAIL] %s: compare error: %v\n", tc.ID, err)
			failed++
			continue
		}
		if len(diffs) > 0 {
			fmt.Printf("[FAIL] %s: response diff found:\n", tc.ID)
			for _, d := range diffs {
				fmt.Printf("  - %s\n", d)
			}
			failed++
			continue
		}
		fmt.Printf("[PASS] %s (%s %s)\n", tc.ID, tc.Method, tc.Path)
	}

	if failed > 0 {
		fmt.Fprintf(os.Stderr, "\nAB Diff finished: %d/%d cases failed\n", failed, len(suite.Cases))
		os.Exit(1)
	}
	fmt.Printf("\nAB Diff finished: all %d cases passed\n", len(suite.Cases))
}

func doRequest(client *http.Client, url string, tc DiffCase) (int, []byte, error) {
	var bodyReader io.Reader
	if len(tc.Body) > 0 && string(tc.Body) != "null" {
		bodyReader = bytes.NewReader(tc.Body)
	}
	req, err := http.NewRequest(tc.Method, url, bodyReader)
	if err != nil {
		return 0, nil, err
	}
	if bodyReader != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range tc.Headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	return resp.StatusCode, b, err
}

func compareJSON(rawA, rawB []byte, ignore map[string]struct{}) ([]string, error) {
	var valA, valB any
	if err := json.Unmarshal(rawA, &valA); err != nil {
		return nil, fmt.Errorf("envA invalid JSON: %w", err)
	}
	if err := json.Unmarshal(rawB, &valB); err != nil {
		return nil, fmt.Errorf("envB invalid JSON: %w", err)
	}
	var diffs []string
	diffValue("$", valA, valB, ignore, &diffs)
	return diffs, nil
}

func diffValue(path string, a, b any, ignore map[string]struct{}, diffs *[]string) {
	if _, skip := ignore[path]; skip {
		return
	}
	if reflect.TypeOf(a) != reflect.TypeOf(b) {
		*diffs = append(*diffs, fmt.Sprintf("%s: type mismatch (%T vs %T)", path, a, b))
		return
	}

	switch va := a.(type) {
	case map[string]any:
		vb := b.(map[string]any)
		for k, subA := range va {
			subPath := path + "." + k
			if _, skip := ignore[subPath]; skip {
				continue
			}
			subB, ok := vb[k]
			if !ok {
				*diffs = append(*diffs, fmt.Sprintf("%s: missing in envB", subPath))
				continue
			}
			diffValue(subPath, subA, subB, ignore, diffs)
		}
		for k := range vb {
			subPath := path + "." + k
			if _, skip := ignore[subPath]; skip {
				continue
			}
			if _, ok := va[k]; !ok {
				*diffs = append(*diffs, fmt.Sprintf("%s: extra key in envB", subPath))
			}
		}
	case []any:
		vb := b.([]any)
		if len(va) != len(vb) {
			*diffs = append(*diffs, fmt.Sprintf("%s: array len mismatch (%d vs %d)", path, len(va), len(vb)))
			return
		}
		for i := range va {
			diffValue(fmt.Sprintf("%s[%d]", path, i), va[i], vb[i], ignore, diffs)
		}
	default:
		if !reflect.DeepEqual(a, b) {
			*diffs = append(*diffs, fmt.Sprintf("%s: value mismatch (%v vs %v)", path, a, b))
		}
	}
}
