package main

import (
	"encoding/json"
	"strings"
	"testing"

	"m31labs.dev/arbiter/audit"
	"m31labs.dev/arbiter/govern"
)

func TestCommandsRejectUnknownFlags(t *testing.T) {
	for command := range commandHandlers {
		t.Run(command, func(t *testing.T) {
			err := run([]string{command, "--unknown-flag"})
			if err == nil || !strings.Contains(err.Error(), "unknown flag") {
				t.Fatalf("unknown flag returned %v", err)
			}
		})
	}
}

func TestEvalJSONIncludesMatchesAndOptionalArbitrace(t *testing.T) {
	policy := writeCLIFile(t, t.TempDir(), "rules.arb", `
rule Empty { when { enabled } then Emit { items: [] } }
`)
	for _, tc := range []struct {
		name    string
		data    string
		explain bool
		matches int
	}{
		{"match", `{"enabled":true}`, true, 1},
		{"no match", "{}", false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := []string{"eval", "--json", policy, "--data=" + tc.data}
			if tc.explain {
				args = append(args, "--explain")
			}
			out := captureStdout(t, func() {
				if err := run(args); err != nil {
					t.Fatal(err)
				}
			})
			var report struct {
				Matched   []audit.RuleMatch
				Arbitrace []govern.ArbitraceStep
			}
			if err := json.Unmarshal([]byte(out), &report); err != nil {
				t.Fatalf("invalid JSON %s: %v", out, err)
			}
			if report.Matched == nil || len(report.Matched) != tc.matches || (report.Arbitrace != nil) != tc.explain {
				t.Fatalf("unexpected JSON result: %s", out)
			}
			if tc.matches > 0 {
				if items, ok := report.Matched[0].Params["items"].([]any); !ok || len(items) != 0 {
					t.Fatalf("expected an empty list parameter: %s", out)
				}
			}
		})
	}
}
