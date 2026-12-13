package engine

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestSessionStateRoundTripPreservesEmittedAndTruthMaintenance(t *testing.T) {
	program, err := Compile([]byte(`
expert rule DeriveFlag priority 20 {
	when {
		any txn in facts.Transaction { txn.amount > 100 }
	}
	then assert Flag {
		key: "acct-1",
		severity: "high",
	}
}

expert rule AnnotateAccount priority 15 {
	when {
		any flag in facts.Flag { flag.severity == "high" }
	}
	then modify Account {
		key: "acct-1",
		set {
			status: "frozen",
		}
	}
}

expert rule SuppressNoise priority 10 {
	when {
		any flag in facts.Flag { flag.severity == "high" }
	}
	then retract Noise {
		key: "noise-1",
	}
}

expert rule EmitAlert priority 5 {
	when {
		any flag in facts.Flag { flag.severity == "high" }
	}
	then emit Alert {
		key: "acct-1",
		reason: "high_flag",
	}
}
`))
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}

	now := time.Unix(1_700_000_000, 0).UTC()
	initialFacts := []Fact{
		{
			Type:   "Transaction",
			Key:    "tx-1",
			Fields: map[string]any{"amount": 250.0},
		},
		{
			Type:   "Account",
			Key:    "acct-1",
			Fields: map[string]any{"status": "active"},
		},
		{
			Type:   "Noise",
			Key:    "noise-1",
			Fields: map[string]any{"msg": "ping"},
		},
	}

	s1 := NewSession(program, nil, initialFacts, Options{
		Now: func() time.Time { return now },
	})
	res1, err := s1.Run(context.Background())
	if err != nil {
		t.Fatalf("Run 1: %v", err)
	}
	if len(res1.Outcomes) != 1 || res1.Outcomes[0].Name != "Alert" {
		t.Fatalf("expected 1 Alert outcome, got %+v", res1.Outcomes)
	}

	exported := s1.ExportState()
	raw, err := json.Marshal(exported)
	if err != nil {
		t.Fatalf("Marshal state: %v", err)
	}
	var decoded SessionState
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("Unmarshal state: %v", err)
	}

	// Restore into a fresh session at a slightly later clock.
	now2 := now.Add(5 * time.Second)
	s2 := NewSession(program, nil, nil, Options{
		Now: func() time.Time { return now2 },
	})
	if err := s2.ImportState(decoded); err != nil {
		t.Fatalf("ImportState: %v", err)
	}

	// Facts (including derived Flag and modified Account, excluding retracted Noise) must be intact immediately.
	restoredFacts := s2.Facts()
	var sawFlag, sawFrozenAccount, sawNoise bool
	for _, f := range restoredFacts {
		switch f.Type {
		case "Flag":
			sawFlag = true
		case "Account":
			if f.Fields["status"] == "frozen" {
				sawFrozenAccount = true
			}
		case "Noise":
			sawNoise = true
		}
	}
	if !sawFlag || !sawFrozenAccount || sawNoise {
		t.Fatalf("unexpected restored facts: %+v", restoredFacts)
	}

	// Syncing the same external facts and running must NOT re-emit Alert.
	if _, err := s2.SyncFacts(initialFacts); err != nil {
		t.Fatalf("SyncFacts same: %v", err)
	}
	mark := s2.Checkpoint()
	if _, err := s2.Run(context.Background()); err != nil {
		t.Fatalf("Run after restore: %v", err)
	}
	delta := s2.DeltaSince(mark)
	if len(delta.Outcomes) != 0 {
		t.Fatalf("expected no duplicate Alert after restore, got %+v", delta.Outcomes)
	}

	// Now retract Transaction while keeping Account and Noise: truth maintenance must retract Flag,
	// restore Account status to active, and un-retract Noise.
	if _, err := s2.SyncFacts(initialFacts[1:]); err != nil {
		t.Fatalf("SyncFacts without tx: %v", err)
	}
	if _, err := s2.Run(context.Background()); err != nil {
		t.Fatalf("Run after retract: %v", err)
	}
	afterRetract := s2.Facts()
	var flagAfter, activeAfter, noiseAfter bool
	for _, f := range afterRetract {
		switch f.Type {
		case "Flag":
			flagAfter = true
		case "Account":
			if f.Fields["status"] == "active" {
				activeAfter = true
			}
		case "Noise":
			noiseAfter = true
		}
	}
	if flagAfter || !activeAfter || !noiseAfter {
		t.Fatalf("truth maintenance failed after restore+retract: facts=%+v", afterRetract)
	}
}

func TestSessionStateRoundTripPreservesTemporalCooldownAndDebounce(t *testing.T) {
	program, err := Compile([]byte(`
expert rule CooldownPing priority 10 cooldown 30s {
	when {
		any sig in facts.Signal { sig.active == true }
	}
	then emit Ping {
		at: current_round,
	}
}

expert rule DebounceAlert priority 5 debounce 10s {
	when {
		any sig in facts.Signal { sig.hot == true }
	}
	then emit HotAlert {
		key: "hot-1",
	}
}
`))
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}

	now := time.Unix(1_700_000_000, 0).UTC()
	s1 := NewSession(program, nil, []Fact{{
		Type:   "Signal",
		Key:    "s1",
		Fields: map[string]any{"active": true, "hot": true},
	}}, Options{
		Now: func() time.Time { return now },
	})

	// t=0: CooldownPing fires once; DebounceAlert begins its 10s debounce window.
	res1, err := s1.Run(context.Background())
	if err != nil {
		t.Fatalf("Run 1: %v", err)
	}
	if len(res1.Outcomes) != 1 || res1.Outcomes[0].Name != "Ping" {
		t.Fatalf("expected only CooldownPing at t=0, got %+v", res1.Outcomes)
	}

	// Simulate crash at t=5s and restore at t=6s (cooldown still active, debounce not yet elapsed).
	raw, err := json.Marshal(s1.ExportState())
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	var decoded SessionState
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}

	now = now.Add(6 * time.Second)
	s2 := NewSession(program, nil, nil, Options{
		Now: func() time.Time { return now },
	})
	if err := s2.ImportState(decoded); err != nil {
		t.Fatalf("ImportState: %v", err)
	}

	mark := s2.Checkpoint()
	if _, err := s2.Run(context.Background()); err != nil {
		t.Fatalf("Run at t=6s: %v", err)
	}
	if got := s2.DeltaSince(mark).Outcomes; len(got) != 0 {
		t.Fatalf("expected neither rule to fire at t=6s, got %+v", got)
	}

	// Advance to t=11s: debounce (started at t=0 across crash!) matures and fires HotAlert once; cooldown still blocks CooldownPing.
	now = now.Add(5 * time.Second)
	mark = s2.Checkpoint()
	if _, err := s2.Run(context.Background()); err != nil {
		t.Fatalf("Run at t=11s: %v", err)
	}
	got11 := s2.DeltaSince(mark).Outcomes
	if len(got11) != 1 || got11[0].Name != "HotAlert" {
		t.Fatalf("expected HotAlert at t=11s, got %+v", got11)
	}

	// Advance to t=31s: cooldown expires and CooldownPing fires; DebounceAlert remains latched.
	now = now.Add(20 * time.Second)
	mark = s2.Checkpoint()
	if _, err := s2.Run(context.Background()); err != nil {
		t.Fatalf("Run at t=31s: %v", err)
	}
	got31 := s2.DeltaSince(mark).Outcomes
	if len(got31) != 1 || got31[0].Name != "Ping" {
		t.Fatalf("expected CooldownPing at t=31s, got %+v", got31)
	}
}

func TestSessionImportStateValidatesVersionAndSnapshots(t *testing.T) {
	program, err := Compile([]byte(`
expert rule Noop {
	when { false }
	then emit Never {}
}
`))
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}

	s := NewSession(program, nil, nil, Options{})
	if err := s.ImportState(SessionState{Version: 99}); err == nil || !strings.Contains(err.Error(), "unsupported session state version") {
		t.Fatalf("expected version error, got %v", err)
	}
	if err := s.ImportState(SessionState{Version: 0}); err == nil || !strings.Contains(err.Error(), "unsupported session state version") {
		t.Fatalf("expected version 0 error, got %v", err)
	}
	if err := s.ImportState(SessionState{
		Version: SessionStateVersion,
		Facts:   []Fact{{Type: "", Key: "k"}},
	}); err == nil {
		t.Fatal("expected error for fact without type")
	}

	var nilSession *Session
	if err := nilSession.ImportState(SessionState{Version: SessionStateVersion}); err == nil {
		t.Fatal("expected error on nil session")
	}
}
