package bytecode

import (
	"testing"

	"m31labs.dev/arbiter/intern"
)

func TestRuleMatchesTagsDuplicatesEmptyAndNilConstants(t *testing.T) {
	pool := intern.NewPool()
	fraudIdx := pool.String("fraud")
	rs := &CompiledRuleset{
		Constants: pool,
		Tags:      []uint16{fraudIdx},
	}
	rule := RuleHeader{TagOff: 0, TagLen: 1}

	if !rs.RuleMatchesTags(rule, []string{"fraud", "", "fraud"}) {
		t.Fatal("expected RuleMatchesTags to accept duplicate/empty filters when all non-empty tags match")
	}
	if rs.RuleMatchesTags(rule, []string{"fraud", "missing"}) {
		t.Fatal("expected RuleMatchesTags to reject missing tag")
	}

	nilConst := &CompiledRuleset{Tags: []uint16{0}}
	if nilConst.RuleMatchesTags(rule, []string{"fraud"}) {
		t.Fatal("expected false when Constants is nil")
	}
}

func TestWorstCaseCostGuardsWraparoundAndNilConstants(t *testing.T) {
	rs := &CompiledRuleset{
		Instructions: []byte{byte(OpLoadBool), 1, 0, 0},
		Rules: []RuleHeader{
			{NameIdx: 0, ConditionOff: 0xfffffffc, ConditionLen: 8},
		},
	}
	cost, _ := rs.WorstCaseCost(10)
	if cost != 0 {
		t.Fatalf("expected 0 cost on wrapped offset, got %d", cost)
	}
}
