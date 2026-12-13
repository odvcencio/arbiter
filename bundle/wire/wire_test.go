package wire

import (
	"encoding/binary"
	"strings"
	"testing"

	"m31labs.dev/arbiter/bytecode"
	"m31labs.dev/arbiter/intern"
)

func TestUnmarshalRejectsZeroColumnNonEmptyTable(t *testing.T) {
	// Build a minimal valid bundle with 1 empty-column table and 0 rows,
	// then patch rowCount to 1000 so a 100-byte blob would attempt huge allocs.
	pool := intern.NewPool()
	rs := &bytecode.CompiledRuleset{
		Constants: pool,
		Tables: []bytecode.CompiledTable{
			{Name: "empty_cols", Columns: nil, Rows: nil},
		},
	}
	raw, err := Marshal(rs)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	// Replace the trailing empty_cols rowCount (u32 0) before LookupMetas u32 0.
	if len(raw) < 8 {
		t.Fatalf("unexpected short wire bundle: %d", len(raw))
	}
	patched := append([]byte(nil), raw...)
	// Replace trailing table rowCount (4 <= remaining bytes) before LookupMetas u32 0.
	binary.LittleEndian.PutUint32(patched[len(patched)-8:len(patched)-4], 4)
	if _, err := Unmarshal(patched); err == nil || !strings.Contains(err.Error(), "0 columns") {
		t.Fatalf("expected 0-column table rejection, got %v", err)
	}
}

func TestMarshalObfuscatedStripPrereqsZerosRuleSpans(t *testing.T) {
	pool := intern.NewPool()
	ruleName := pool.String("R1")
	actName := pool.String("Allow")
	req := pool.String("Other")
	rs := &bytecode.CompiledRuleset{
		Constants: pool,
		Prereqs:   []uint16{req},
		Excludes:  []uint16{req},
		Actions:   []bytecode.ActionEntry{{NameIdx: actName}},
		Rules: []bytecode.RuleHeader{{
			NameIdx:    ruleName,
			PrereqOff:  0,
			PrereqLen:  1,
			ExcludeOff: 0,
			ExcludeLen: 1,
		}},
	}
	data, err := MarshalObfuscated(rs, ObfuscateOptions{StripPrereqs: true})
	if err != nil {
		t.Fatalf("MarshalObfuscated: %v", err)
	}
	got, err := Unmarshal(data)
	if err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if len(got.Rules) != 1 {
		t.Fatalf("expected 1 rule, got %d", len(got.Rules))
	}
	rh := got.Rules[0]
	if rh.PrereqOff != 0 || rh.PrereqLen != 0 || rh.ExcludeOff != 0 || rh.ExcludeLen != 0 {
		t.Fatalf("expected stripped prereq/exclude spans to be zero, got %+v", rh)
	}
}

func TestUnmarshalRejectsWrappedBytecodeSpan(t *testing.T) {
	pool := intern.NewPool()
	rs := &bytecode.CompiledRuleset{
		Constants:    pool,
		Instructions: []byte{byte(bytecode.OpLoadBool), 1, 0, 0},
		Actions:      []bytecode.ActionEntry{{NameIdx: pool.String("Allow")}},
		Rules: []bytecode.RuleHeader{{
			NameIdx:      pool.String("Bad"),
			ConditionOff: 0xfffffffc,
			ConditionLen: 8,
		}},
	}
	data, err := Marshal(rs)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if _, err := Unmarshal(data); err == nil || !strings.Contains(err.Error(), "exceeds instructions length") {
		t.Fatalf("expected wrapped bytecode span error, got %v", err)
	}
}
