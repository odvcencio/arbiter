package workflow

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	arbiter "m31labs.dev/arbiter"
	"m31labs.dev/arbiter/expert"
)

func TestRunnerCheckpointKillAndRestartPreservesEmittedTemporalDerivedAndLastKnownGood(t *testing.T) {
	src := []byte(`
arbiter monitor {
	poll 1s
	source https://feed.internal/signals
	on Alert stdout
	on CooldownPing stdout
	on HotDebounce stdout
}

expert rule DeriveFlag priority 20 {
	when {
		any sig in facts.Signal { sig.level == "high" }
	}
	then assert Flag {
		key: "flag-1",
		source_key: sig.key,
	}
}

expert rule EmitAlertOnce priority 15 {
	when {
		any flag in facts.Flag { true }
	}
	then emit Alert {
		key: flag.key,
	}
}

expert rule EmitCooldownPing priority 10 cooldown 30s {
	when {
		any flag in facts.Flag { true }
	}
	then emit CooldownPing {
		key: "ping",
		round: current_round,
	}
}

expert rule EmitHotDebounce priority 5 debounce 10s {
	when {
		any sig in facts.Signal { sig.hot == true }
	}
	then emit HotDebounce {
		key: "hot",
	}
}
`)

	checkpointDir := t.TempDir()
	now := time.Unix(1_700_000_000, 0).UTC()

	var delivered []string
	handler := OutcomeHandlerFunc(func(_ context.Context, d Delivery) error {
		delivered = append(delivered, d.Outcome.Name)
		return nil
	})
	_ = handler

	compileWF := func(clock *time.Time) *Workflow {
		t.Helper()
		w, err := Compile(src, Options{
			SessionOptions: func(arbiter.ArbiterDeclaration) expert.Options {
				return expert.Options{
					Now: func() time.Time { return *clock },
				}
			},
		})
		if err != nil {
			t.Fatalf("Compile: %v", err)
		}
		return w
	}

	// Process 1: upstream succeeds on Tick 1.
	w1 := compileWF(&now)
	var out1 strings.Builder
	r1, err := NewRunner(w1, RunnerOptions{
		CheckpointDir: checkpointDir,
		Now:           func() time.Time { return now },
		Stdout:        &out1,
		Loader: func(_ context.Context, _ string) ([]expert.Fact, error) {
			return []expert.Fact{{
				Type:   "Signal",
				Key:    "sig-1",
				Fields: map[string]any{"level": "high", "hot": true},
			}}, nil
		},
	})
	if err != nil {
		t.Fatalf("NewRunner 1: %v", err)
	}

	res1, err := r1.Tick(context.Background())
	if err != nil {
		t.Fatalf("Tick 1: %v", err)
	}
	outcomes1 := res1.Workflow.Arbiters["monitor"].Delta.Outcomes
	if len(outcomes1) != 2 {
		t.Fatalf("expected Alert and CooldownPing on tick 1, got %+v", outcomes1)
	}
	if err := r1.Close(); err != nil {
		t.Fatalf("Close 1: %v", err)
	}

	// Verify checkpoint file exists with 0600 permissions.
	cpPath := filepath.Join(checkpointDir, checkpointFilename)
	info, err := os.Stat(cpPath)
	if err != nil {
		t.Fatalf("Stat checkpoint: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("checkpoint perm = %o, want 0600", info.Mode().Perm())
	}

	// Simulate crash and restart at t+6s with upstream failing!
	now = now.Add(6 * time.Second)
	w2 := compileWF(&now)
	var out2 strings.Builder
	r2, err := NewRunner(w2, RunnerOptions{
		CheckpointDir:  checkpointDir,
		Now:            func() time.Time { return now },
		Stdout:         &out2,
		InitialBackoff: time.Millisecond,
		MaxBackoff:     2 * time.Millisecond,
		SourceAttempts: 2,
		Loader: func(_ context.Context, _ string) ([]expert.Fact, error) {
			return nil, errors.New("upstream down after restart")
		},
	})
	if err != nil {
		t.Fatalf("NewRunner 2: %v", err)
	}
	defer r2.Close()

	// (c) Derived + last-known-good source facts survived restart before even ticking.
	if got := w2.arbiters["monitor"].session.Facts(); len(got) != 2 {
		t.Fatalf("expected 2 restored facts (Signal + derived Flag), got %+v", got)
	}

	// Tick after restart while upstream is down:
	// (a) Alert does NOT duplicate; (b) CooldownPing is still within 30s cooldown; HotDebounce hasn't hit 10s yet;
	// (c) last-known-good Signal + derived Flag remain intact!
	res2, err := r2.Tick(context.Background())
	if err != nil {
		t.Fatalf("Tick 2 (restart, source failing): %v", err)
	}
	if got := res2.Workflow.Arbiters["monitor"].Delta.Outcomes; len(got) != 0 {
		t.Fatalf("expected no duplicate or premature outcomes at t+6s, got %+v", got)
	}
	if snap := res2.Sources["https://feed.internal/signals"]; snap.Available || snap.FactCount != 1 || snap.ConsecutiveFailures != 1 {
		t.Fatalf("unexpected source snapshot after failed tick: %+v", snap)
	}
	var sawSignal, sawFlag bool
	for _, f := range w2.arbiters["monitor"].session.Facts() {
		switch f.Type {
		case "Signal":
			sawSignal = true
		case "Flag":
			sawFlag = true
		}
	}
	if !sawSignal || !sawFlag {
		t.Fatalf("expected last-known-good Signal and derived Flag to survive failed tick, got %+v", w2.arbiters["monitor"].session.Facts())
	}

	// Advance to t+11s (still upstream failing): debounce started before crash matures -> HotDebounce fires!
	now = now.Add(5 * time.Second)
	res3, err := r2.Tick(context.Background())
	if err != nil {
		t.Fatalf("Tick 3 (t+11s): %v", err)
	}
	outcomes3 := res3.Workflow.Arbiters["monitor"].Delta.Outcomes
	if len(outcomes3) != 1 || outcomes3[0].Name != "HotDebounce" {
		t.Fatalf("expected HotDebounce at t+11s across restart, got %+v", outcomes3)
	}

	// Advance to t+31s: cooldown expires -> CooldownPing fires; Alert STILL does not duplicate!
	now = now.Add(20 * time.Second)
	res4, err := r2.Tick(context.Background())
	if err != nil {
		t.Fatalf("Tick 4 (t+31s): %v", err)
	}
	outcomes4 := res4.Workflow.Arbiters["monitor"].Delta.Outcomes
	if len(outcomes4) != 1 || outcomes4[0].Name != "CooldownPing" {
		t.Fatalf("expected CooldownPing at t+31s after cooldown expiry, got %+v", outcomes4)
	}
}

func TestRunnerCheckpointRejectsCorruptAndUnsupportedFiles(t *testing.T) {
	src := []byte(`
arbiter a {
	poll 1s
}
`)
	w, err := Compile(src, Options{})
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}

	t.Run("corrupt JSON", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, checkpointFilename), []byte(`{"version": 1, "broken`), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := NewRunner(w, RunnerOptions{CheckpointDir: dir}); err == nil || !strings.Contains(err.Error(), "decode checkpoint") {
			t.Fatalf("expected decode checkpoint error, got %v", err)
		}
	})

	t.Run("unsupported version", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, checkpointFilename), []byte(`{"version": 99}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := NewRunner(w, RunnerOptions{CheckpointDir: dir}); err == nil || !strings.Contains(err.Error(), "unsupported checkpoint version") {
			t.Fatalf("expected unsupported version error, got %v", err)
		}
	})
}

func TestRunnerCheckpointSkipsRemovedArbitersAndSavesOnReload(t *testing.T) {
	srcV1 := []byte(`
arbiter keep {
	poll 1s
}
arbiter drop {
	poll 1s
}
expert rule KeepEmit {
	when { true }
	then emit Kept { key: "k1" }
}
`)
	srcV2 := []byte(`
arbiter keep {
	poll 1s
}
expert rule KeepEmit {
	when { true }
	then emit Kept { key: "k1" }
}
`)

	dir := t.TempDir()
	w1, err := Compile(srcV1, Options{})
	if err != nil {
		t.Fatalf("Compile v1: %v", err)
	}
	r1, err := NewRunner(w1, RunnerOptions{CheckpointDir: dir})
	if err != nil {
		t.Fatalf("NewRunner v1: %v", err)
	}
	if _, err := r1.Tick(context.Background()); err != nil {
		t.Fatalf("Tick v1: %v", err)
	}
	w2Reload, err := Compile(srcV2, Options{})
	if err != nil {
		t.Fatalf("Compile v2 reload: %v", err)
	}
	if err := r1.Reload(w2Reload); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	_ = r1.Close()

	// Also verify restoring a checkpoint that still has a removed arbiter succeeds without error.
	w1Again, err := Compile(srcV1, Options{})
	if err != nil {
		t.Fatalf("Compile v1 again: %v", err)
	}
	dirRemoved := t.TempDir()
	rRemoved, err := NewRunner(w1Again, RunnerOptions{CheckpointDir: dirRemoved})
	if err != nil {
		t.Fatalf("NewRunner v1 removed: %v", err)
	}
	if _, err := rRemoved.Tick(context.Background()); err != nil {
		t.Fatalf("Tick v1 removed: %v", err)
	}
	_ = rRemoved.Close()

	w2Restart, err := Compile(srcV2, Options{})
	if err != nil {
		t.Fatalf("Compile v2 restart: %v", err)
	}
	r2, err := NewRunner(w2Restart, RunnerOptions{CheckpointDir: dirRemoved})
	if err != nil {
		t.Fatalf("NewRunner v2 restart: %v", err)
	}
	defer r2.Close()

	res, err := r2.Tick(context.Background())
	if err != nil {
		t.Fatalf("Tick v2 restart: %v", err)
	}
	if got := res.Workflow.Arbiters["keep"].Delta.Outcomes; len(got) != 0 {
		t.Fatalf("expected Kept not to duplicate after restore, got %+v", got)
	}
}
