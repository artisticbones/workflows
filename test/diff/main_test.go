package main

import (
	"testing"
)

func TestCompareJSON_IgnoreFields(t *testing.T) {
	ignore := map[string]struct{}{
		"$.trace_id":  {},
		"$.timestamp": {},
	}
	a := []byte(`{"trace_id":"aaa","timestamp":100,"data":{"id":1,"status":"ok"}}`)
	b := []byte(`{"trace_id":"bbb","timestamp":200,"data":{"id":1,"status":"ok"}}`)

	diffs, err := compareJSON(a, b, ignore)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(diffs) != 0 {
		t.Fatalf("expected 0 diffs, got: %v", diffs)
	}
}

func TestCompareJSON_DetectsMismatch(t *testing.T) {
	ignore := map[string]struct{}{"$.trace_id": {}}
	a := []byte(`{"trace_id":"aaa","data":{"amount":100}}`)
	b := []byte(`{"trace_id":"bbb","data":{"amount":200}}`)

	diffs, err := compareJSON(a, b, ignore)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(diffs) != 1 {
		t.Fatalf("expected 1 diff, got %d: %v", len(diffs), diffs)
	}
}
