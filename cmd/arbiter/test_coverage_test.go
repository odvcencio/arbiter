package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestTestCoverageThresholdGate(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "r.arb"), []byte("rule Tested { when { score > 10 } then A {} }\nrule Untested { when { score < 0 } then B {} }"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "r.test.arb"), []byte(`test "hit" { given { score: 20 } expect rule Tested matched }`), 0o644); err != nil {
		t.Fatal(err)
	}
	testFile := filepath.Join(dir, "r.test.arb")

	// 50% coverage: a threshold of 80 must fail.
	if err := runTest([]string{testFile, "--coverage", "--threshold", "80"}); err == nil {
		t.Fatal("coverage 50%% should fail a --threshold 80")
	}
	// A threshold of 50 is met.
	if err := runTest([]string{testFile, "--coverage", "--threshold", "50"}); err != nil {
		t.Fatalf("coverage 50%% should satisfy --threshold 50: %v", err)
	}
}

func TestStrategyCoverageThresholdAndEmptyLists(t *testing.T) {
	dir := t.TempDir()
	writeCLIFile(t, dir, "checkout.arb", `
outcome Checkout { route: string }
strategy Route returns Checkout {
	when { none item in items { true } } then Empty { route: "empty" }
	else Default { route: "other" }
}
rule Report { when { none item in items { true } } then Report { items: [] } }
`)
	testPath := writeCLIFile(t, dir, "checkout.test.arb", `
test "empty input" {
	given { items: [ ] }
	expect strategy Route selected Empty { route: "empty" }
	expect action Report { items: [] }
}
`)
	out := captureStdout(t, func() {
		err := run([]string{"test", testPath, "--threshold=75"})
		if err == nil || !strings.Contains(err.Error(), "66.7% is below threshold 75.0%") {
			t.Fatalf("combined threshold returned %v", err)
		}
	})
	if !strings.Contains(out, "1/2 strategy candidates (50.0%)") || !strings.Contains(out, "Route/Default") {
		t.Fatalf("missing strategy coverage: %s", out)
	}
}
