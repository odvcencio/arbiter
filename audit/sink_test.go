package audit

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestJSONLSinkWritesAndRejectsAfterClose(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	sink, err := NewJSONLSink(path)
	if err != nil {
		t.Fatalf("NewJSONLSink: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("audit mode = %o, want 600", info.Mode().Perm())
	}

	err = sink.WriteDecision(context.Background(), DecisionEvent{
		Timestamp: time.Now().UTC(),
		BundleID:  "b1",
		Kind:      "rules",
	})
	if err != nil {
		t.Fatalf("WriteDecision: %v", err)
	}
	if err := sink.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := sink.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if err := sink.WriteDecision(context.Background(), DecisionEvent{BundleID: "b1"}); err == nil {
		t.Fatal("expected WriteDecision after Close to return error")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"bundle_id":"b1"`) {
		t.Fatalf("unexpected audit log contents: %q", string(raw))
	}
}
